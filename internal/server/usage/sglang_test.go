package usage

import (
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsage_SGLang_StreamUsage(t *testing.T) {
	u := parseUsageFixture(t, hint.SGLang, "/v1/chat/completions", "sglang/chat_completion_stream.sse")
	require.True(t, u.Found)
	assert.Equal(t, 91823, u.Tokens.InputTokens)
	assert.Equal(t, 49, u.Tokens.OutputTokens)
	assert.Equal(t, 0, u.Tokens.CachedTokens)
	assert.Equal(t, 1, u.Tokens.ReasoningTokens)
	assert.Equal(t, -1.0, u.Tokens.PromptPerSecond)
	assert.Equal(t, -1.0, u.Tokens.TokensPerSecond)
	assert.Equal(t, -1, u.Tokens.PromptMs)
	assert.Equal(t, -1, u.Tokens.DecodeMs)
	assert.Equal(t, -1, u.Tokens.DraftTokens)
}

func TestUsage_SGLang_StreamSGLExt(t *testing.T) {
	u := parseUsageFixture(t, hint.SGLang, "/v1/chat/completions", "sglang/chat_completion_stream_sglext.sse")
	require.True(t, u.Found)
	assert.Equal(t, 100, u.Tokens.InputTokens)
	assert.Equal(t, 20, u.Tokens.OutputTokens)
	assert.Equal(t, 28, u.Tokens.CachedTokens, "fallback from sglext.cached_tokens_details")
	assert.Equal(t, 8, u.Tokens.DraftTokens)
	assert.Equal(t, 4, u.Tokens.DraftAccTokens)
	assert.Equal(t, 3, u.Tokens.DraftRounds)
}

func TestUsage_SGLang_MetaInfoJSON(t *testing.T) {
	u := parseUsageFixture(t, hint.SGLang, "/v1/chat/completions", "sglang/chat_completion.json")
	require.True(t, u.Found)
	assert.Equal(t, 1000, u.Tokens.InputTokens)
	assert.Equal(t, 81, u.Tokens.OutputTokens)
	assert.Equal(t, 400, u.Tokens.CachedTokens)
	assert.Equal(t, 10, u.Tokens.ReasoningTokens)
	assert.InDelta(t, 2400.0, u.Tokens.PromptPerSecond, 1e-9)
	assert.InDelta(t, 40.0, u.Tokens.TokensPerSecond, 1e-9)
	assert.Equal(t, -1, u.Tokens.PromptMs)
	assert.Equal(t, -1, u.Tokens.DecodeMs)
}

func TestUsage_SGLang_ReasoningTokensTopLevelFallback(t *testing.T) {
	u := parseUsageJSON(t, hint.SGLang, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":5,"completion_tokens":2,"reasoning_tokens":2}}`)
	assert.Equal(t, 2, u.Tokens.ReasoningTokens)
}

func TestUsage_SGLang_CachedDetailsDoNotOverrideUsage(t *testing.T) {
	u := parseUsageJSON(t, hint.SGLang, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":20}},"sglext":{"cached_tokens_details":{"device":16,"host":8,"storage":4}}}`)
	assert.Equal(t, 20, u.Tokens.CachedTokens)
}

func TestUsage_SGLang_SpecDetailsArraySumsChoices(t *testing.T) {
	u := parseUsageJSON(t, hint.SGLang, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":10,"completion_tokens":20},"sglext":{"spec_tokens_details":[{"spec_num_correct_drafts":2,"spec_num_proposed_drafts":4,"spec_verify_ct":2},{"spec_num_correct_drafts":3,"spec_num_proposed_drafts":6,"spec_verify_ct":4}]}}`)
	assert.Equal(t, 10, u.Tokens.DraftTokens)
	assert.Equal(t, 5, u.Tokens.DraftAccTokens)
	assert.Equal(t, 6, u.Tokens.DraftRounds)
}

func TestUsage_SGLang_ObservedStreamTiming(t *testing.T) {
	start := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	events := []string{
		`{"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"think"},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":51,"prompt_tokens_details":{"cached_tokens":400}}}`,
	}
	body := sseBody(events...)
	marks := []WriteMark{
		{Offset: sseDataOffset(t, body, 0), At: start},
		{Offset: sseDataOffset(t, body, 1), At: start.Add(2 * time.Second)},
		{Offset: sseDataOffset(t, body, 2), At: start.Add(3 * time.Second)},
		{Offset: sseDataOffset(t, body, 3), At: start.Add(4 * time.Second)},
		{Offset: sseDataOffset(t, body, 4), At: start.Add(4100 * time.Millisecond)},
	}
	u, err := ExtractWithMarks(hint.SGLang, "/v1/chat/completions", "text/event-stream", []byte(body), start, marks)
	require.NoError(t, err)
	require.True(t, u.Found)
	assert.InDelta(t, 300.0, u.Tokens.PromptPerSecond, 1e-9, "600 uncached tokens over 2s TTFT")
	assert.InDelta(t, 25.0, u.Tokens.TokensPerSecond, 1e-9, "50 intervals over 2s decode")
}

func TestUsage_SGLang_ServerTimingBeatsObserved(t *testing.T) {
	start := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	events := []string{
		`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}`,
		`{"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":51,"prompt_tokens_details":{"cached_tokens":400}},"metrics":{"time_to_first_token_ms":100,"mean_itl_ms":5}}`,
	}
	body := sseBody(events...)
	marks := []WriteMark{
		{Offset: sseDataOffset(t, body, 0), At: start.Add(2 * time.Second)},
		{Offset: sseDataOffset(t, body, 1), At: start.Add(4 * time.Second)},
	}
	u, err := ExtractWithMarks(hint.SGLang, "/v1/chat/completions", "text/event-stream", []byte(body), start, marks)
	require.NoError(t, err)
	assert.InDelta(t, 6000.0, u.Tokens.PromptPerSecond, 1e-9)
	assert.InDelta(t, 200.0, u.Tokens.TokensPerSecond, 1e-9)
}

func TestUsage_SGLang_ObservedCompletionsTiming(t *testing.T) {
	start := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	events := []string{
		`{"choices":[{"index":0,"text":""}]}`,
		`{"choices":[{"index":0,"text":" hello"}]}`,
		`{"choices":[{"index":0,"text":"","finish_reason":"length"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":11,"prompt_tokens_details":{"cached_tokens":20}}}`,
	}
	body := sseBody(events...)
	marks := []WriteMark{
		{Offset: sseDataOffset(t, body, 0), At: start},
		{Offset: sseDataOffset(t, body, 1), At: start.Add(time.Second)},
		{Offset: sseDataOffset(t, body, 2), At: start.Add(2 * time.Second)},
		{Offset: sseDataOffset(t, body, 3), At: start.Add(2100 * time.Millisecond)},
	}
	u, err := ExtractWithMarks(hint.SGLang, "/v1/completions", "text/event-stream", []byte(body), start, marks)
	require.NoError(t, err)
	require.True(t, u.Found)
	assert.InDelta(t, 80.0, u.Tokens.PromptPerSecond, 1e-9)
	assert.InDelta(t, 10.0, u.Tokens.TokensPerSecond, 1e-9)
}

func TestUsage_SGLang_LlamaTimings(t *testing.T) {
	u := parseUsageJSON(t, hint.SGLang, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":100,"completion_tokens":10},"timings":{"prompt_n":40,"cache_n":60,"predicted_n":10,"prompt_per_second":200,"predicted_per_second":30,"prompt_ms":200,"predicted_ms":333}}`)
	assert.Equal(t, 100, u.Tokens.InputTokens)
	assert.Equal(t, 10, u.Tokens.OutputTokens)
	assert.Equal(t, 60, u.Tokens.CachedTokens)
	assert.Equal(t, 200.0, u.Tokens.PromptPerSecond)
	assert.Equal(t, 30.0, u.Tokens.TokensPerSecond)
	assert.Equal(t, 200, u.Tokens.PromptMs)
	assert.Equal(t, 333, u.Tokens.DecodeMs)
}

func TestUsage_SGLang_NoMarksLeavesRatesUnknown(t *testing.T) {
	u := parseUsageStream(t, hint.SGLang, "/v1/chat/completions",
		`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":10}}`)
	assert.Equal(t, -1.0, u.Tokens.PromptPerSecond)
	assert.Equal(t, -1.0, u.Tokens.TokensPerSecond)
}

func sseDataOffset(t *testing.T, body string, n int) int {
	t.Helper()
	off := 0
	for i := 0; i <= n; i++ {
		idx := strings.Index(body[off:], "data: ")
		require.NotEqual(t, -1, idx, "missing SSE event %d", i)
		pos := off + idx
		if i == n {
			return pos
		}
		off = pos + len("data: ")
	}
	return -1
}
