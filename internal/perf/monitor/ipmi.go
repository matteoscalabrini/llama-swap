package monitor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

const (
	ipmiTimeout     = 15 * time.Second
	ipmiDumpTimeout = 25 * time.Second
)

// Ipmi reads BMC hardware sensors (DIMM temperatures, chassis fans and
// fallback CPU temperatures) by running ipmitool with an SDR cache (`-S`).
// Caching the static SDR repository avoids a full 6-8s KCS walk on every poll
// and drops a Temperature + Fan read to under a second.
type Ipmi struct {
	schedule
	path      string
	cacheFile string // user-configured path, or empty for a managed temp file

	mu         sync.Mutex
	tempCache  string // managed temp cache file removed on Close
	cacheReady bool
}

var (
	_ perf.Collector = (*Ipmi)(nil)
	_ io.Closer      = (*Ipmi)(nil)
)

func NewIpmi(s config.IpmiSettings) *Ipmi {
	path := s.Path
	if path == "" {
		path = "ipmitool"
	}
	return &Ipmi{
		path:      path,
		cacheFile: s.CacheFile,
	}
}

func (m *Ipmi) Name() string { return config.MonitorIpmi }

// scheduleFor ignores performance.disableIdlePause and never pauses by
// default: IPMI reads the BMC over KCS and never wakes a GPU, so keeping it
// active preserves DIMM thermal cooldown curves after a model unloads.
func (m *Ipmi) scheduleFor(perfConf config.PerformanceConfig, cfg config.MonitorConfig) schedule {
	sched := schedule{every: perfConf.MonitorEvery(cfg)}
	if d := cfg.Settings.Common().DisableIdlePause; d != nil {
		sched.requireActive = !*d
	}
	return sched
}

func (m *Ipmi) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cacheReady = false
	if m.tempCache != "" {
		err := os.Remove(m.tempCache)
		m.tempCache = ""
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (m *Ipmi) Collect(ctx context.Context) ([]perf.Metric, error) {
	bin, err := exec.LookPath(m.path)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	cachePath, err := m.ensureCacheLocked(ctx, bin)
	if err != nil {
		return nil, err
	}

	tempOut, tempErr := runIpmi(ctx, ipmiTimeout, bin, "-S", cachePath, "sdr", "type", "Temperature")
	fanOut, fanErr := runIpmi(ctx, ipmiTimeout, bin, "-S", cachePath, "sdr", "type", "Fan")

	// If both failed, invalidate the SDR cache so the next poll refreshes it
	// (e.g., after a BMC warm reset).
	if tempErr != nil && fanErr != nil {
		m.cacheReady = false
		return nil, fmt.Errorf("ipmitool sdr failed: temperature: %v; fan: %v", tempErr, fanErr)
	}

	metrics := ParseIpmiSDROutput(tempOut + "\n" + fanOut)
	if len(metrics) == 0 {
		m.cacheReady = false
		if tempErr != nil {
			return nil, tempErr
		}
		if fanErr != nil {
			return nil, fanErr
		}
		return nil, errors.New("ipmitool: no DIMM, fan or CPU sensor readings found")
	}
	return metrics, nil
}

func (m *Ipmi) ensureCacheLocked(ctx context.Context, bin string) (string, error) {
	target := m.cacheFile
	if target == "" {
		if m.tempCache == "" {
			f, err := os.CreateTemp("", "llama-swap-ipmi-*.sdr")
			if err != nil {
				return "", fmt.Errorf("ipmi: creating cache file: %w", err)
			}
			m.tempCache = f.Name()
			_ = f.Close()
			_ = os.Remove(m.tempCache)
		}
		target = m.tempCache
	}

	if m.cacheReady {
		if fi, err := os.Stat(target); err == nil && fi.Size() > 0 {
			return target, nil
		}
		m.cacheReady = false
	}

	tmp := filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+".tmp")
	_ = os.Remove(tmp)
	if _, err := runIpmi(ctx, ipmiDumpTimeout, bin, "sdr", "dump", tmp); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("ipmitool sdr dump: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("ipmi: saving cache file: %w", err)
	}
	m.cacheReady = true
	return target, nil
}

func runIpmi(ctx context.Context, timeout time.Duration, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if msg := strings.TrimSpace(string(ee.Stderr)); msg != "" {
				return string(out), fmt.Errorf("%w: %s", err, msg)
			}
		}
		return string(out), err
	}
	return string(out), nil
}

type ipmiRow struct {
	name    string
	status  string
	reading string
}

// ParseIpmiSDROutput parses output from `ipmitool sdr type Temperature`,
// `ipmitool sdr type Fan`, `ipmitool sdr elist` or `ipmitool sdr list`.
// It extracts DIMM temperatures, chassis/system fan RPMs, and fallback CPU
// socket temperatures. Sensors with `ns` status or "No Reading" are omitted.
func ParseIpmiSDROutput(out string) []perf.Metric {
	var rows []ipmiRow
	hasCPU0 := false
	for _, line := range strings.Split(out, "\n") {
		row, ok := parseIpmiSDRLine(line)
		if !ok {
			continue
		}
		if num, ok := cpuSensorNumber(row.name); ok && num == 0 {
			hasCPU0 = true
		}
		rows = append(rows, row)
	}

	type dimmReading struct {
		id   string
		name string
		val  float64
	}
	type fanReading struct {
		id   string
		name string
		val  float64
	}
	type cpuReading struct {
		sock int
		val  float64
	}

	var dimms []dimmReading
	var fans []fanReading
	var cpus []cpuReading
	seenDIMM := make(map[string]bool)
	seenFan := make(map[string]bool)
	seenCPU := make(map[int]bool)

	for _, r := range rows {
		st := strings.ToLower(r.status)
		if st == "ns" || st == "na" || st == "disabled" {
			continue
		}
		if c, ok := parseIpmiTempC(r.reading); ok {
			if c <= 0 || c > 150 {
				continue
			}
			if id, name, ok := classifyDIMMSensor(r.name); ok {
				if !seenDIMM[id] {
					seenDIMM[id] = true
					dimms = append(dimms, dimmReading{id: id, name: name, val: c})
				}
				continue
			}
			if num, ok := cpuSensorNumber(r.name); ok {
				sock := num
				if !hasCPU0 && num >= 1 {
					sock = num - 1
				}
				if sock >= 0 && !seenCPU[sock] {
					seenCPU[sock] = true
					cpus = append(cpus, cpuReading{sock: sock, val: c})
				}
			}
			continue
		}
		if rpm, ok := parseIpmiRPM(r.reading); ok {
			if rpm < 0 {
				continue
			}
			id := "fan:" + sanitizeSensorID(r.name)
			if !seenFan[id] {
				seenFan[id] = true
				fans = append(fans, fanReading{id: id, name: r.name, val: rpm})
			}
		}
	}

	sort.Slice(cpus, func(i, j int) bool { return cpus[i].sock < cpus[j].sock })
	sort.Slice(dimms, func(i, j int) bool { return naturalLess(dimms[i].name, dimms[j].name) })
	sort.Slice(fans, func(i, j int) bool { return naturalLess(fans[i].name, fans[j].name) })

	metrics := make([]perf.Metric, 0, len(cpus)+len(dimms)+len(fans))
	for _, c := range cpus {
		dev := perf.Device{
			Kind:  perf.DeviceCPUPkg,
			ID:    fmt.Sprintf("cpu_pkg:%d", c.sock),
			Index: c.sock,
			Name:  fmt.Sprintf("CPU %d", c.sock),
		}
		metrics = append(metrics, perf.NewMetric(perf.MetricCPUTemp, dev, c.val, perf.UnitCelsius))
	}
	for i, d := range dimms {
		dev := perf.Device{
			Kind:  perf.DeviceDIMM,
			ID:    d.id,
			Index: i,
			Name:  d.name,
		}
		metrics = append(metrics, perf.NewMetric(perf.MetricDIMMTemp, dev, d.val, perf.UnitCelsius))
	}
	for i, f := range fans {
		dev := perf.Device{
			Kind:  perf.DeviceFan,
			ID:    f.id,
			Index: i,
			Name:  f.name,
		}
		metrics = append(metrics, perf.NewMetric(perf.MetricFanRPM, dev, f.val, perf.UnitRPM))
	}
	return metrics
}

func parseIpmiSDRLine(line string) (ipmiRow, bool) {
	if !strings.Contains(line, "|") {
		return ipmiRow{}, false
	}
	parts := strings.Split(line, "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	switch {
	case len(parts) >= 5:
		// `sdr type` / `sdr elist`: NAME | ID | STATUS | ENTITY | READING
		if parts[0] == "" {
			return ipmiRow{}, false
		}
		return ipmiRow{name: parts[0], status: parts[2], reading: parts[4]}, true
	case len(parts) == 3:
		// `sdr list`: NAME | READING | STATUS
		if parts[0] == "" {
			return ipmiRow{}, false
		}
		return ipmiRow{name: parts[0], status: parts[2], reading: parts[1]}, true
	default:
		return ipmiRow{}, false
	}
}

func parseIpmiTempC(reading string) (float64, bool) {
	low := strings.ToLower(strings.TrimSpace(reading))
	if low == "" || strings.Contains(low, "no reading") || strings.Contains(low, "not readable") || low == "disabled" {
		return 0, false
	}
	switch {
	case strings.HasSuffix(low, "degrees c"):
		v, ok := perf.ParseFloat(strings.TrimSpace(reading[:len(reading)-len("degrees C")]))
		return v, ok
	case strings.HasSuffix(low, "degrees f"):
		v, ok := perf.ParseFloat(strings.TrimSpace(reading[:len(reading)-len("degrees F")]))
		if !ok {
			return 0, false
		}
		return (v - 32) * 5 / 9, true
	default:
		return 0, false
	}
}

func parseIpmiRPM(reading string) (float64, bool) {
	low := strings.ToLower(strings.TrimSpace(reading))
	if !strings.HasSuffix(low, "rpm") {
		return 0, false
	}
	return perf.ParseFloat(strings.TrimSpace(reading[:len(reading)-len("RPM")]))
}

// classifyDIMMSensor returns a stable device ID and clean display name if the
// sensor name identifies a system memory DIMM temperature sensor.
func classifyDIMMSensor(raw string) (id, name string, ok bool) {
	up := strings.ToUpper(strings.TrimSpace(raw))
	// Exclude non-DIMM components whose names can contain MEM/DDR/VR substrings.
	for _, reject := range []string{"GPU", "VRAM", "VRM", "VR_", "VCCM", "PSU", "NVME", "SSD", "HDD", "NIC", "LAN", "MB", "PCH", "SOC"} {
		if strings.Contains(up, reject) {
			return "", "", false
		}
	}

	// ASRock Rack style: TEMP_DDR4_A .. TEMP_DDR4_P, TEMP_DDR5_A1, DDR4_A
	for _, prefix := range []string{"TEMP_DDR5_", "TEMP_DDR4_", "TEMP_DDR3_", "TEMP_DIMM_", "DDR5_", "DDR4_", "DDR3_", "DIMM_"} {
		if strings.HasPrefix(up, prefix) {
			slot := strings.TrimSpace(raw[len(prefix):])
			slot = trimTempSuffix(slot)
			if slot != "" {
				return "dimm:" + sanitizeSensorID(slot), "DIMM " + slot, true
			}
		}
	}

	if strings.Contains(up, "DIMM") || strings.Contains(up, "DDR4") || strings.Contains(up, "DDR5") ||
		strings.HasPrefix(up, "MEM_") || strings.HasPrefix(up, "TEMP_MEM") {
		clean := trimTempSuffix(strings.TrimSpace(raw))
		if clean == "" {
			clean = strings.TrimSpace(raw)
		}
		return "dimm:" + sanitizeSensorID(clean), clean, true
	}
	return "", "", false
}

func trimTempSuffix(s string) string {
	for _, suf := range []string{" Temperature", " Temp", "_TEMP", "_Temp", " temp"} {
		if strings.HasSuffix(s, suf) {
			return strings.TrimSpace(strings.TrimSuffix(s, suf))
		}
	}
	return strings.TrimSpace(s)
}

// cpuSensorNumber extracts the CPU socket index from common BMC CPU
// temperature names (e.g. TEMP_CPU1, CPU1 Temp, CPU0_TEMP), ignoring VRM,
// voltage and SoC sensors.
func cpuSensorNumber(raw string) (int, bool) {
	up := strings.ToUpper(strings.TrimSpace(raw))
	for _, reject := range []string{"VR", "VRM", "VCORE", "SOC", "FAN", "DIMM", "DDR", "MEM", "AMB", "INLET", "OUTLET", "DTS", "MARGIN", "HOT", "TRIP"} {
		if strings.Contains(up, reject) {
			return 0, false
		}
	}
	idx := strings.Index(up, "CPU")
	if idx < 0 {
		return 0, false
	}
	rest := up[idx+3:]
	rest = strings.TrimLeft(rest, "_- ")
	if rest == "" || rest[0] < '0' || rest[0] > '9' {
		return 0, false
	}
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	tail := strings.TrimSpace(rest[end:])
	if tail != "" && tail != "TEMP" && tail != "TEMPERATURE" && tail != "_TEMP" && tail != "TCTL" && tail != "TDIE" {
		return 0, false
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, false
	}
	return n, true
}

func sanitizeSensorID(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// naturalLess compares strings with embedded integers numerically so
// "FAN2_1" sorts before "FAN10_1" and "DIMM A" before "DIMM P".
func naturalLess(a, b string) bool {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		da := a[ia] >= '0' && a[ia] <= '9'
		db := b[ib] >= '0' && b[ib] <= '9'
		if da && db {
			ea, eb := ia, ib
			for ea < len(a) && a[ea] >= '0' && a[ea] <= '9' {
				ea++
			}
			for eb < len(b) && b[eb] >= '0' && b[eb] <= '9' {
				eb++
			}
			na, _ := strconv.Atoi(a[ia:ea])
			nb, _ := strconv.Atoi(b[ib:eb])
			if na != nb {
				return na < nb
			}
			ia, ib = ea, eb
			continue
		}
		if a[ia] != b[ib] {
			return a[ia] < b[ib]
		}
		ia++
		ib++
	}
	return len(a) < len(b)
}
