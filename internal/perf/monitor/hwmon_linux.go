//go:build linux

package monitor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

// Hwmon reads Linux host hardware sensors without vendor tools or root:
//
//   - CPU clock speeds from /sys/devices/system/cpu/cpu*/cpufreq, aggregated
//     per physical CPU socket (mean and peak MHz)
//   - CPU package and CCD temperatures from /sys/class/hwmon (k10temp,
//     zenpower, coretemp, and generic CPU thermal fallbacks)
//   - Linux hwmon DDR DIMM temperature sensors (jc42, spd5118)
//   - Non-GPU chassis/motherboard hwmon fans (fan*_input in RPM)
//
// GPU hwmon devices are always skipped so idle GPUs are never woken.
type Hwmon struct {
	schedule
	sysRoot string
}

var _ perf.Collector = (*Hwmon)(nil)

func NewHwmon() *Hwmon { return &Hwmon{sysRoot: "/sys"} }

func (h *Hwmon) Name() string { return config.MonitorHwmon }

// scheduleFor ignores performance.disableIdlePause and never pauses by
// default: hwmon skips GPU devices and only reads CPU/board sysfs files, so
// pausing while no model is loaded saves nothing and loses thermal history.
// Its own disableIdlePause: false still pauses it.
func (h *Hwmon) scheduleFor(perfConf config.PerformanceConfig, cfg config.MonitorConfig) schedule {
	sched := schedule{every: perfConf.MonitorEvery(cfg)}
	if d := cfg.Settings.Common().DisableIdlePause; d != nil {
		sched.requireActive = !*d
	}
	return sched
}

func (h *Hwmon) Collect(ctx context.Context) ([]perf.Metric, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var out []perf.Metric
	out = append(out, h.collectCPUFreqs()...)
	out = append(out, h.collectHwmonSensors()...)
	if len(out) == 0 {
		return nil, errors.New("hwmon: no CPU, DIMM or fan sensors found")
	}
	return out, nil
}

func (h *Hwmon) collectCPUFreqs() []perf.Metric {
	matches, _ := filepath.Glob(filepath.Join(h.sysRoot, "devices", "system", "cpu", "cpu[0-9]*"))
	type agg struct {
		sum   float64
		max   float64
		count int
	}
	bySocket := make(map[int]*agg)
	for _, cpuDir := range matches {
		if !isDigits(strings.TrimPrefix(filepath.Base(cpuDir), "cpu")) {
			continue
		}
		khz, ok := readInt(filepath.Join(cpuDir, "cpufreq", "scaling_cur_freq"))
		if !ok || khz <= 0 {
			khz, ok = readInt(filepath.Join(cpuDir, "cpufreq", "cpuinfo_cur_freq"))
		}
		if !ok || khz <= 0 {
			continue
		}
		sock := 0
		if pkg, ok := readInt(filepath.Join(cpuDir, "topology", "physical_package_id")); ok && pkg >= 0 {
			sock = int(pkg)
		}
		mhz := float64(khz) / 1000.0
		a := bySocket[sock]
		if a == nil {
			a = &agg{}
			bySocket[sock] = a
		}
		a.sum += mhz
		if mhz > a.max {
			a.max = mhz
		}
		a.count++
	}
	if len(bySocket) == 0 {
		return nil
	}

	sockets := make([]int, 0, len(bySocket))
	for s := range bySocket {
		sockets = append(sockets, s)
	}
	sort.Ints(sockets)

	out := make([]perf.Metric, 0, len(sockets)*2)
	for _, sock := range sockets {
		a := bySocket[sock]
		dev := cpuPkgDevice(sock)
		out = append(out,
			perf.NewMetric(perf.MetricCPUFreq, dev, a.sum/float64(a.count), perf.UnitMHz),
			perf.NewMetric(perf.MetricCPUFreqMax, dev, a.max, perf.UnitMHz),
		)
	}
	return out
}

type hwmonEntry struct {
	dir     string
	chip    string
	sortKey string
}

func (h *Hwmon) collectHwmonSensors() []perf.Metric {
	matches, _ := filepath.Glob(filepath.Join(h.sysRoot, "class", "hwmon", "hwmon*"))
	if len(matches) == 0 {
		return nil
	}

	var amdCPU, intelCPU, fallbackCPU, dimms, fanChips []hwmonEntry
	for _, dir := range matches {
		chip := strings.ToLower(readString(filepath.Join(dir, "name")))
		if chip == "" || isGPUHwmon(dir, chip) {
			continue
		}
		entry := hwmonEntry{
			dir:     dir,
			chip:    chip,
			sortKey: hwmonSortKey(dir),
		}
		switch chip {
		case "k10temp", "zenpower", "zenpower3", "zenpower5":
			amdCPU = append(amdCPU, entry)
		case "coretemp":
			intelCPU = append(intelCPU, entry)
		case "cpu_thermal", "x86_pkg_temp", "k8temp":
			fallbackCPU = append(fallbackCPU, entry)
		case "jc42", "spd5118":
			dimms = append(dimms, entry)
		}
		if hasFanInputs(dir) {
			fanChips = append(fanChips, entry)
		}
	}

	var out []perf.Metric
	switch {
	case len(amdCPU) > 0:
		out = append(out, collectAMDCPUTemps(amdCPU)...)
	case len(intelCPU) > 0:
		out = append(out, collectIntelCPUTemps(intelCPU)...)
	case len(fallbackCPU) > 0:
		out = append(out, collectFallbackCPUTemps(fallbackCPU)...)
	}
	out = append(out, collectHwmonDIMMs(dimms)...)
	out = append(out, collectHwmonFans(fanChips)...)
	return out
}

func cpuPkgDevice(socket int) perf.Device {
	return perf.Device{
		Kind:  perf.DeviceCPUPkg,
		ID:    fmt.Sprintf("cpu_pkg:%d", socket),
		Index: socket,
		Name:  fmt.Sprintf("CPU %d", socket),
	}
}

func hwmonSortKey(dir string) string {
	if dev, err := filepath.EvalSymlinks(filepath.Join(dir, "device")); err == nil {
		return dev
	}
	if realDir, err := filepath.EvalSymlinks(dir); err == nil {
		return realDir
	}
	return dir
}

func isGPUHwmon(dir, chip string) bool {
	switch chip {
	case "amdgpu", "radeon", "nouveau", "i915", "xe", "nvidia":
		return true
	}
	if fi, err := os.Stat(filepath.Join(dir, "device", "drm")); err == nil && fi.IsDir() {
		return true
	}
	return false
}

func hasFanInputs(dir string) bool {
	fans, _ := filepath.Glob(filepath.Join(dir, "fan*_input"))
	return len(fans) > 0
}

type hwmonTemp struct {
	label string
	c     float64
}

func readHwmonTemps(dir string) []hwmonTemp {
	var temps []hwmonTemp
	for i := 1; i <= 32; i++ {
		raw, ok := readInt(filepath.Join(dir, "temp"+strconv.Itoa(i)+"_input"))
		if !ok {
			continue
		}
		c := float64(raw) / 1000.0
		if c <= 0 || c > 150 {
			continue
		}
		lbl := readString(filepath.Join(dir, "temp"+strconv.Itoa(i)+"_label"))
		temps = append(temps, hwmonTemp{label: lbl, c: c})
	}
	return temps
}

// collectAMDCPUTemps reads k10temp/zenpower hwmon entries sorted by device
// path (so PCI 0000:00:18.3 maps to CPU 0 and 0000:00:19.3 to CPU 1).
func collectAMDCPUTemps(entries []hwmonEntry) []perf.Metric {
	sort.Slice(entries, func(i, j int) bool { return entries[i].sortKey < entries[j].sortKey })
	var out []perf.Metric
	for sock, e := range entries {
		temps := readHwmonTemps(e.dir)
		var tdie, tctl, first, maxCCD float64
		hasDie, hasCtl, hasFirst, hasCCD := false, false, false, false
		for _, t := range temps {
			if !hasFirst {
				first, hasFirst = t.c, true
			}
			l := strings.ToLower(t.label)
			switch {
			case l == "tdie":
				tdie, hasDie = t.c, true
			case l == "tctl":
				tctl, hasCtl = t.c, true
			case strings.HasPrefix(l, "tccd"):
				if !hasCCD || t.c > maxCCD {
					maxCCD, hasCCD = t.c, true
				}
			}
		}
		dev := cpuPkgDevice(sock)
		switch {
		case hasDie:
			out = append(out, perf.NewMetric(perf.MetricCPUTemp, dev, tdie, perf.UnitCelsius))
		case hasCtl:
			out = append(out, perf.NewMetric(perf.MetricCPUTemp, dev, tctl, perf.UnitCelsius))
		case hasFirst:
			out = append(out, perf.NewMetric(perf.MetricCPUTemp, dev, first, perf.UnitCelsius))
		}
		if hasCCD {
			out = append(out, perf.NewMetric(perf.MetricCPUCCDTemp, dev, maxCCD, perf.UnitCelsius))
		}
	}
	return out
}

// collectIntelCPUTemps reads coretemp hwmon entries, preferring the explicit
// "Package id N" sensor for each socket.
func collectIntelCPUTemps(entries []hwmonEntry) []perf.Metric {
	sort.Slice(entries, func(i, j int) bool { return entries[i].sortKey < entries[j].sortKey })
	seen := make(map[int]bool)
	var out []perf.Metric
	for idx, e := range entries {
		temps := readHwmonTemps(e.dir)
		pkgFound := false
		var maxCore float64
		hasCore := false
		for _, t := range temps {
			l := strings.ToLower(t.label)
			if strings.HasPrefix(l, "package id ") {
				sock, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(l, "package id ")))
				if err != nil || sock < 0 || seen[sock] {
					continue
				}
				seen[sock] = true
				pkgFound = true
				out = append(out, perf.NewMetric(perf.MetricCPUTemp, cpuPkgDevice(sock), t.c, perf.UnitCelsius))
			} else if strings.HasPrefix(l, "core ") {
				if !hasCore || t.c > maxCore {
					maxCore, hasCore = t.c, true
				}
			}
		}
		if !pkgFound && hasCore && !seen[idx] {
			seen[idx] = true
			out = append(out, perf.NewMetric(perf.MetricCPUTemp, cpuPkgDevice(idx), maxCore, perf.UnitCelsius))
		}
	}
	return out
}

func collectFallbackCPUTemps(entries []hwmonEntry) []perf.Metric {
	sort.Slice(entries, func(i, j int) bool { return entries[i].sortKey < entries[j].sortKey })
	var out []perf.Metric
	for sock, e := range entries {
		temps := readHwmonTemps(e.dir)
		if len(temps) == 0 {
			continue
		}
		out = append(out, perf.NewMetric(perf.MetricCPUTemp, cpuPkgDevice(sock), temps[0].c, perf.UnitCelsius))
	}
	return out
}

func collectHwmonDIMMs(entries []hwmonEntry) []perf.Metric {
	if len(entries) == 0 {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].sortKey < entries[j].sortKey })
	var out []perf.Metric
	for i, e := range entries {
		temps := readHwmonTemps(e.dir)
		if len(temps) == 0 {
			continue
		}
		name := temps[0].label
		if name == "" {
			name = fmt.Sprintf("DIMM %d", i+1)
		}
		idSuffix := filepath.Base(e.sortKey)
		if idSuffix == "" || idSuffix == "." {
			idSuffix = strconv.Itoa(i)
		}
		dev := perf.Device{
			Kind:  perf.DeviceDIMM,
			ID:    "dimm:" + idSuffix,
			Index: i,
			Name:  name,
		}
		out = append(out, perf.NewMetric(perf.MetricDIMMTemp, dev, temps[0].c, perf.UnitCelsius))
	}
	return out
}

func collectHwmonFans(entries []hwmonEntry) []perf.Metric {
	if len(entries) == 0 {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].sortKey < entries[j].sortKey })
	var out []perf.Metric
	fanIdx := 0
	for _, e := range entries {
		for n := 1; n <= 32; n++ {
			rpm, ok := readInt(filepath.Join(e.dir, "fan"+strconv.Itoa(n)+"_input"))
			if !ok || rpm <= 0 {
				continue
			}
			label := readString(filepath.Join(e.dir, "fan"+strconv.Itoa(n)+"_label"))
			if label == "" {
				label = fmt.Sprintf("%s fan %d", e.chip, n)
			}
			dev := perf.Device{
				Kind:  perf.DeviceFan,
				ID:    fmt.Sprintf("fan:%s_%s_%d", e.chip, filepath.Base(e.dir), n),
				Index: fanIdx,
				Name:  label,
			}
			fanIdx++
			out = append(out, perf.NewMetric(perf.MetricFanRPM, dev, float64(rpm), perf.UnitRPM))
		}
	}
	return out
}
