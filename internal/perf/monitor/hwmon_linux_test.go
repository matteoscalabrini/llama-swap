//go:build linux

package monitor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeSysFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func TestHwmon_DualEPYCFreqsAndK10Temp(t *testing.T) {
	root := t.TempDir()

	// Socket 0: cpu0 (2400 MHz), cpu1 (3300 MHz) -> avg 2850, max 3300
	writeSysFile(t, filepath.Join(root, "devices/system/cpu/cpu0/cpufreq/scaling_cur_freq"), "2400000\n")
	writeSysFile(t, filepath.Join(root, "devices/system/cpu/cpu0/topology/physical_package_id"), "0\n")
	writeSysFile(t, filepath.Join(root, "devices/system/cpu/cpu1/cpufreq/scaling_cur_freq"), "3300000\n")
	writeSysFile(t, filepath.Join(root, "devices/system/cpu/cpu1/topology/physical_package_id"), "0\n")
	// Socket 1: cpu32 (2400 MHz), cpu33 (2400 MHz) -> avg 2400, max 2400
	writeSysFile(t, filepath.Join(root, "devices/system/cpu/cpu32/cpufreq/scaling_cur_freq"), "2400000\n")
	writeSysFile(t, filepath.Join(root, "devices/system/cpu/cpu32/topology/physical_package_id"), "1\n")
	writeSysFile(t, filepath.Join(root, "devices/system/cpu/cpu33/cpufreq/scaling_cur_freq"), "2400000\n")
	writeSysFile(t, filepath.Join(root, "devices/system/cpu/cpu33/topology/physical_package_id"), "1\n")

	// Two k10temp devices mirroring dual EPYC PCI 0000:00:18.3 and 0000:00:19.3.
	pci0 := filepath.Join(root, "devices/pci0000:00/0000:00:18.3")
	pci1 := filepath.Join(root, "devices/pci0000:00/0000:00:19.3")
	hw4 := filepath.Join(pci0, "hwmon/hwmon4")
	hw5 := filepath.Join(pci1, "hwmon/hwmon5")
	writeSysFile(t, filepath.Join(hw4, "name"), "k10temp\n")
	writeSysFile(t, filepath.Join(hw4, "temp1_label"), "Tctl\n")
	writeSysFile(t, filepath.Join(hw4, "temp1_input"), "37625\n")
	writeSysFile(t, filepath.Join(hw4, "temp3_label"), "Tccd1\n")
	writeSysFile(t, filepath.Join(hw4, "temp3_input"), "35000\n")
	writeSysFile(t, filepath.Join(hw4, "temp4_label"), "Tccd2\n")
	writeSysFile(t, filepath.Join(hw4, "temp4_input"), "33500\n")
	require.NoError(t, os.Symlink(pci0, filepath.Join(hw4, "device")))

	writeSysFile(t, filepath.Join(hw5, "name"), "k10temp\n")
	writeSysFile(t, filepath.Join(hw5, "temp1_label"), "Tctl\n")
	writeSysFile(t, filepath.Join(hw5, "temp1_input"), "38750\n")
	writeSysFile(t, filepath.Join(hw5, "temp3_label"), "Tccd1\n")
	writeSysFile(t, filepath.Join(hw5, "temp3_input"), "36500\n")
	writeSysFile(t, filepath.Join(hw5, "temp4_label"), "Tccd4\n")
	writeSysFile(t, filepath.Join(hw5, "temp4_input"), "37500\n")
	require.NoError(t, os.Symlink(pci1, filepath.Join(hw5, "device")))

	// A GPU hwmon must be skipped so we never touch or wake GPUs.
	gpuDev := filepath.Join(root, "devices/pci0000:01/0000:01:00.0")
	require.NoError(t, os.MkdirAll(filepath.Join(gpuDev, "drm"), 0o755))
	gpuHw := filepath.Join(gpuDev, "hwmon/hwmon9")
	writeSysFile(t, filepath.Join(gpuHw, "name"), "amdgpu\n")
	writeSysFile(t, filepath.Join(gpuHw, "fan1_input"), "2500\n")
	require.NoError(t, os.Symlink(gpuDev, filepath.Join(gpuHw, "device")))

	classDir := filepath.Join(root, "class/hwmon")
	require.NoError(t, os.MkdirAll(classDir, 0o755))
	require.NoError(t, os.Symlink(hw4, filepath.Join(classDir, "hwmon4")))
	require.NoError(t, os.Symlink(hw5, filepath.Join(classDir, "hwmon5")))
	require.NoError(t, os.Symlink(gpuHw, filepath.Join(classDir, "hwmon9")))

	h := &Hwmon{sysRoot: root}
	metrics, err := h.Collect(context.Background())
	require.NoError(t, err)

	devs := byDevice(metrics)
	require.Contains(t, devs, "cpu_pkg:0")
	require.Contains(t, devs, "cpu_pkg:1")
	assert.Len(t, devs, 2, "GPU hwmon fan must not be collected")

	assert.Equal(t, map[string]float64{
		perf.MetricCPUFreq:    2850,
		perf.MetricCPUFreqMax: 3300,
		perf.MetricCPUTemp:    37.625,
		perf.MetricCPUCCDTemp: 35.0,
	}, byName(t, devs["cpu_pkg:0"]))
	assert.Equal(t, map[string]float64{
		perf.MetricCPUFreq:    2400,
		perf.MetricCPUFreqMax: 2400,
		perf.MetricCPUTemp:    38.75,
		perf.MetricCPUCCDTemp: 37.5,
	}, byName(t, devs["cpu_pkg:1"]))
}

func TestHwmon_IntelCoretempDIMMAndFans(t *testing.T) {
	root := t.TempDir()
	classDir := filepath.Join(root, "class/hwmon")

	hw0 := filepath.Join(classDir, "hwmon0")
	writeSysFile(t, filepath.Join(hw0, "name"), "coretemp\n")
	writeSysFile(t, filepath.Join(hw0, "temp1_label"), "Package id 0\n")
	writeSysFile(t, filepath.Join(hw0, "temp1_input"), "52000\n")

	hw1 := filepath.Join(classDir, "hwmon1")
	writeSysFile(t, filepath.Join(hw1, "name"), "jc42\n")
	writeSysFile(t, filepath.Join(hw1, "temp1_input"), "43250\n")

	hw2 := filepath.Join(classDir, "hwmon2")
	writeSysFile(t, filepath.Join(hw2, "name"), "nct6775\n")
	writeSysFile(t, filepath.Join(hw2, "fan1_label"), "Case Front\n")
	writeSysFile(t, filepath.Join(hw2, "fan1_input"), "1450\n")
	writeSysFile(t, filepath.Join(hw2, "fan2_input"), "0\n") // disconnected fan

	h := &Hwmon{sysRoot: root}
	metrics, err := h.Collect(context.Background())
	require.NoError(t, err)

	devs := byDevice(metrics)
	assert.Equal(t, map[string]float64{perf.MetricCPUTemp: 52}, byName(t, devs["cpu_pkg:0"]))
	assert.Equal(t, map[string]float64{perf.MetricDIMMTemp: 43.25}, byName(t, devs["dimm:hwmon1"]))
	assert.Equal(t, map[string]float64{perf.MetricFanRPM: 1450}, byName(t, devs["fan:nct6775_hwmon2_1"]))
	assert.Len(t, devs, 3)
}

func TestHwmon_EmptyReturnsError(t *testing.T) {
	h := &Hwmon{sysRoot: t.TempDir()}
	_, err := h.Collect(context.Background())
	assert.Error(t, err)
}
