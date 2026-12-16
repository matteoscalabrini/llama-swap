package usage

import (
	"time"

	"github.com/tidwall/gjson"
)

// sglangExtractor reads SGLang/Lsglang responses. SGLang uses the OpenAI
// usage block and SGLang's response-level sglext extension:
//
//   - usage.prompt_tokens_details.cached_tokens is the cached prompt count;
//     sglext.cached_tokens_details is a fallback (device + host + storage)
//     when the usage block omits it.
//   - usage.reasoning_tokens is a top-level alias for
//     completion_tokens_details.reasoning_tokens.
//   - sglext.spec_tokens_details carries speculative-decoding counters
//     (proposed drafts, correct drafts, verify rounds); an array appears for
//     multiple choices and the counts are summed.
//   - Optional llama.cpp-style timings or vLLM-style metrics are read when
//     present.
//   - Non-streaming responses with return_meta_info + --enable-metrics carry
//     choices[].meta_info.first_token_latency (seconds) and decode_throughput.
//   - When none of the above reports rates, the parser derives them from the
//     streaming event arrival times passed to eventAt (TTFT for prefill and
//     the first-token to last-choice span for decode). Server-reported values
//     always win.
type sglangExtractor struct{}

func (sglangExtractor) newParser(path string, start time.Time) usageParser {
	return &sglangParser{start: start, read: apiReaderFor(path), api: newAPIUsage()}
}

type sglangParser struct {
	start time.Time
	read  apiReader
	api   apiUsage

	sglext  gjson.Result
	timings gjson.Result
	metrics gjson.Result
	meta    gjson.Result

	firstTokenAt time.Time
	lastChoiceAt time.Time
}

func (p *sglangParser) event(ev gjson.Result) {
	ev = lastArrayElement(ev)
	p.read(ev, &p.api)

	// SGLang reports reasoning_tokens at the top level and under
	// completion_tokens_details. Prefer the standard nested field, fall back
	// to the top-level alias when it is absent.
	if u := ev.Get("usage"); u.IsObject() && p.api.reasoning < 0 {
		if v := u.Get("reasoning_tokens"); v.Type == gjson.Number {
			p.api.reasoning = int(v.Int())
		}
	}

	if sx := ev.Get("sglext"); sx.IsObject() {
		p.sglext = sx
	}
	if t := ev.Get("timings"); t.IsObject() {
		p.timings = t
	}
	if m := ev.Get("metrics"); m.IsObject() {
		p.metrics = m
	}
	if mi := captureMetaInfo(ev); mi.IsObject() {
		p.meta = mi
	}
}

func (p *sglangParser) eventAt(ev gjson.Result, at time.Time) {
	p.event(ev)
	if at.IsZero() {
		return
	}

	choices := ev.Get("choices")
	if !choices.IsArray() {
		return
	}
	arr := choices.Array()
	if len(arr) == 0 {
		return
	}

	hasToken := false
	for _, choice := range arr {
		if choiceHasToken(choice) {
			hasToken = true
			break
		}
	}
	if hasToken && p.firstTokenAt.IsZero() {
		p.firstTokenAt = at
	}
	if p.firstTokenAt.IsZero() {
		return
	}
	// Any choice frame after the first token advances the end of generation;
	// this includes the finish_reason frame when it has an empty delta.
	p.lastChoiceAt = at
}

func (p *sglangParser) usage() Usage {
	u := p.api.toUsage(p.start)
	applySGLangExtras(&u, p.sglext)
	applyTimings(&u, p.timings)
	applyVLLMMetrics(&u, p.metrics)
	applySGLangMetaInfo(&u, p.meta)
	p.applyObservedTiming(&u)
	return u
}

func (p *sglangParser) applyObservedTiming(u *Usage) {
	if p.start.IsZero() || p.firstTokenAt.IsZero() {
		return
	}

	ttft := p.firstTokenAt.Sub(p.start).Seconds()
	if u.Tokens.PromptPerSecond < 0 && ttft > 0 && u.Tokens.InputTokens > 0 {
		uncached := u.Tokens.InputTokens - max(u.Tokens.CachedTokens, 0)
		u.Tokens.PromptPerSecond = float64(uncached) / ttft
	}

	if u.Tokens.TokensPerSecond < 0 && u.Tokens.OutputTokens > 1 && !p.lastChoiceAt.IsZero() {
		decode := p.lastChoiceAt.Sub(p.firstTokenAt).Seconds()
		if decode > 0 {
			u.Tokens.TokensPerSecond = float64(u.Tokens.OutputTokens-1) / decode
		}
	}
}

// captureMetaInfo returns the SGLang meta_info object from a response event:
// top-level meta_info or choices[].meta_info (non-streaming return_meta_info).
func captureMetaInfo(ev gjson.Result) gjson.Result {
	if mi := ev.Get("meta_info"); mi.IsObject() {
		return mi
	}
	var last gjson.Result
	if choices := ev.Get("choices"); choices.IsArray() {
		for _, choice := range choices.Array() {
			if mi := choice.Get("meta_info"); mi.IsObject() {
				last = mi
			}
		}
	}
	return last
}

func applySGLangExtras(u *Usage, sx gjson.Result) {
	if !sx.IsObject() {
		return
	}

	if u.Tokens.CachedTokens < 0 {
		if cd := sx.Get("cached_tokens_details"); cd.IsObject() {
			total, found := 0, false
			for _, key := range []string{"device", "host", "storage"} {
				if v := cd.Get(key); v.Type == gjson.Number {
					total += int(v.Int())
					found = true
				}
			}
			if found {
				u.Tokens.CachedTokens = total
			}
		}
	}

	spec := sx.Get("spec_tokens_details")
	if !spec.Exists() {
		return
	}
	if spec.IsArray() {
		for _, item := range spec.Array() {
			if item.IsObject() {
				addSGLangSpecDetails(u, item)
			}
		}
		return
	}
	if spec.IsObject() {
		addSGLangSpecDetails(u, spec)
	}
}

func addSGLangSpecDetails(u *Usage, spec gjson.Result) {
	proposed := spec.Get("spec_num_proposed_drafts")
	correct := spec.Get("spec_num_correct_drafts")
	verify := spec.Get("spec_verify_ct")

	if proposed.Type == gjson.Number && correct.Type == gjson.Number {
		if u.Tokens.DraftTokens < 0 {
			u.Tokens.DraftTokens = 0
		}
		if u.Tokens.DraftAccTokens < 0 {
			u.Tokens.DraftAccTokens = 0
		}
		u.Tokens.DraftTokens += int(proposed.Int())
		u.Tokens.DraftAccTokens += int(correct.Int())
		u.Found = true
	}
	if verify.Type == gjson.Number {
		if u.Tokens.DraftRounds < 0 {
			u.Tokens.DraftRounds = 0
		}
		u.Tokens.DraftRounds += int(verify.Int())
		u.Found = true
	}
}

func applySGLangMetaInfo(u *Usage, mi gjson.Result) {
	if !mi.IsObject() {
		return
	}
	if ttft := mi.Get("first_token_latency"); ttft.Type == gjson.Number && ttft.Float() > 0 {
		if u.Tokens.PromptPerSecond < 0 && u.Tokens.InputTokens > 0 {
			uncached := u.Tokens.InputTokens - max(u.Tokens.CachedTokens, 0)
			u.Tokens.PromptPerSecond = float64(uncached) / ttft.Float()
		}
		u.Found = true
	}
	if throughput := mi.Get("decode_throughput"); throughput.Type == gjson.Number && throughput.Float() > 0 {
		if u.Tokens.TokensPerSecond < 0 {
			u.Tokens.TokensPerSecond = throughput.Float()
		}
		u.Found = true
	}
}

func choiceHasToken(choice gjson.Result) bool {
	if deltaHasToken(choice.Get("delta")) {
		return true
	}
	// /v1/completions streams carry token deltas as choices[].text.
	text := choice.Get("text")
	return text.Type == gjson.String && text.String() != ""
}

func deltaHasToken(delta gjson.Result) bool {
	if !delta.IsObject() {
		return false
	}
	for _, key := range []string{"content", "reasoning_content", "reasoning", "refusal"} {
		v := delta.Get(key)
		if v.Type == gjson.String && v.String() != "" {
			return true
		}
		if v.IsArray() && len(v.Array()) > 0 {
			return true
		}
	}
	if toolCalls := delta.Get("tool_calls"); toolCalls.IsArray() && len(toolCalls.Array()) > 0 {
		return true
	}
	if functionCall := delta.Get("function_call"); functionCall.IsObject() && len(functionCall.Map()) > 0 {
		return true
	}
	return false
}
