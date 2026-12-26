package monitor

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sampleROME2D16SDR = `
invalid sdr header version 00
TEMP_CPU1        | 28h | ok  |  7.0 | 37 degrees C
TEMP_CPU2        | 29h | ns  |  7.0 | No Reading
TEMP_MB1         | 2Ah | ok  |  7.0 | 32 degrees C
TEMP_MB2         | 2Bh | ok  |  7.0 | 38 degrees C
TEMP_CARD_SIDE1  | 2Ch | ok  |  7.0 | 36 degrees C
TEMP_LAN         | 2Eh | ok  |  7.0 | 52 degrees C
TEMP_DDR4_A      | 48h | ok  |  7.0 | 41 degrees C
TEMP_DDR4_B      | 49h | ok  |  7.0 | 41 degrees C
TEMP_DDR4_C      | 4Ah | ok  |  7.0 | 40 degrees C
TEMP_DDR4_D      | 4Bh | ok  |  7.0 | 40 degrees C
TEMP_DDR4_E      | 4Ch | ok  |  7.0 | 44 degrees C
TEMP_DDR4_F      | 4Dh | ok  |  7.0 | 45 degrees C
TEMP_DDR4_G      | 4Eh | ok  |  7.0 | 45 degrees C
TEMP_DDR4_H      | 4Fh | ok  |  7.0 | 44 degrees C
TEMP_DDR4_I      | 50h | ok  |  7.0 | 39 degrees C
TEMP_DDR4_J      | 51h | ok  |  7.0 | 41 degrees C
TEMP_DDR4_K      | 52h | ok  |  7.0 | 42 degrees C
TEMP_DDR4_L      | 53h | ok  |  7.0 | 42 degrees C
TEMP_DDR4_M      | 54h | ok  |  7.0 | 36 degrees C
TEMP_DDR4_N      | 55h | ok  |  7.0 | 35 degrees C
TEMP_DDR4_O      | 56h | ok  |  7.0 | 36 degrees C
TEMP_DDR4_P      | 57h | ok  |  7.0 | 35 degrees C
TEMP_PSU1        | 58h | ns  |  3.0 | No Reading
FAN1_1           | 60h | ok  | 29.0 | 4700 RPM
FAN2_1           | 61h | ok  | 29.0 | 2000 RPM
FAN3_1           | 62h | ok  | 29.0 | 4300 RPM
FAN4_1           | 63h | ns  | 29.0 | No Reading
FAN5_1           | 64h | ok  | 29.0 | 4300 RPM
FAN6_1           | 65h | ok  | 29.0 | 4400 RPM
FAN7_1           | 66h | ok  | 29.0 | 2000 RPM
FAN8_1           | 67h | ok  | 29.0 | 2000 RPM
FAN1_2           | 68h | ns  | 29.0 | No Reading
`

func TestIpmi_ParseROME2D16SDR(t *testing.T) {
	metrics := ParseIpmiSDROutput(sampleROME2D16SDR)
	devs := byDevice(metrics)

	// 1 CPU + 16 DIMMs + 7 active fans = 24 devices
	assert.Len(t, devs, 24)

	assert.Equal(t, map[string]float64{perf.MetricCPUTemp: 37}, byName(t, devs["cpu_pkg:0"]))
	assert.NotContains(t, devs, "cpu_pkg:1", "ns/No Reading CPU2 must be omitted")
	assert.Equal(t, map[string]float64{perf.MetricDIMMTemp: 41}, byName(t, devs["dimm:A"]))
	assert.Equal(t, map[string]float64{perf.MetricDIMMTemp: 45}, byName(t, devs["dimm:G"]))
	assert.Equal(t, map[string]float64{perf.MetricDIMMTemp: 35}, byName(t, devs["dimm:P"]))
	assert.Equal(t, map[string]float64{perf.MetricFanRPM: 4700}, byName(t, devs["fan:FAN1_1"]))
	assert.Equal(t, map[string]float64{perf.MetricFanRPM: 2000}, byName(t, devs["fan:FAN8_1"]))
	assert.NotContains(t, devs, "fan:FAN4_1", "ns fan must be omitted")
	assert.NotContains(t, devs, "fan:FAN1_2", "ns fan must be omitted")

	// Verify DIMM display names and sequential ordering A..P
	assert.Equal(t, "DIMM A", devs["dimm:A"][0].Device().Name)
	assert.Equal(t, 0, devs["dimm:A"][0].Device().Index)
	assert.Equal(t, "DIMM P", devs["dimm:P"][0].Device().Name)
	assert.Equal(t, 15, devs["dimm:P"][0].Device().Index)
}

func TestIpmi_ParseThreeColumnAndZeroBasedCPU(t *testing.T) {
	const out = `
CPU0 Temp        | 48 degrees C      | ok
CPU1 Temp        | 122 degrees F     | ok
P1-DIMMA1        | 39 degrees C      | ok
P1-DIMMA2        | no reading        | ns
SYS_FAN10        | 1800 RPM          | ok
SYS_FAN2         | 1500 RPM          | ok
VOLT_VCCM_ABCD   | 1.21 Volts        | ok
VR_DIMM_AB       | 42 degrees C      | ok
`
	metrics := ParseIpmiSDROutput(out)
	devs := byDevice(metrics)
	assert.Equal(t, map[string]float64{perf.MetricCPUTemp: 48}, byName(t, devs["cpu_pkg:0"]))
	assert.Equal(t, map[string]float64{perf.MetricCPUTemp: 50}, byName(t, devs["cpu_pkg:1"]))
	assert.Equal(t, map[string]float64{perf.MetricDIMMTemp: 39}, byName(t, devs["dimm:P1-DIMMA1"]))
	assert.NotContains(t, devs, "dimm:VR_DIMM_AB", "VRM sensor must not be classified as DIMM")
	assert.Equal(t, 0, devs["fan:SYS_FAN2"][0].Device().Index, "natural sort puts FAN2 before FAN10")
	assert.Equal(t, 1, devs["fan:SYS_FAN10"][0].Device().Index)
}

func TestIpmi_CollectWithFakeCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake CLI")
	}

	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls.log")
	script := filepath.Join(dir, "fake-ipmitool")
	body := `#!/bin/sh
echo "$@" >> "` + callsFile + `"
if [ "$1" = "sdr" ] && [ "$2" = "dump" ]; then
  echo "cached-sdr" > "$3"
  exit 0
fi
if [ "$1" = "-S" ] && [ "$3" = "sdr" ] && [ "$4" = "type" ] && [ "$5" = "Temperature" ]; then
  echo "TEMP_DDR4_A      | 48h | ok  |  7.0 | 42 degrees C"
  exit 0
fi
if [ "$1" = "-S" ] && [ "$3" = "sdr" ] && [ "$4" = "type" ] && [ "$5" = "Fan" ]; then
  echo "FAN1_1           | 60h | ok  | 29.0 | 3200 RPM"
  exit 0
fi
echo "unexpected args: $@" >&2
exit 1
`
	require.NoError(t, os.WriteFile(script, []byte(body), 0o755))

	m := NewIpmi(config.IpmiSettings{Path: script})
	defer m.Close()

	// First collect builds the cache and reads Temperature + Fan.
	metrics, err := m.Collect(context.Background())
	require.NoError(t, err)
	devs := byDevice(metrics)
	assert.Equal(t, map[string]float64{perf.MetricDIMMTemp: 42}, byName(t, devs["dimm:A"]))
	assert.Equal(t, map[string]float64{perf.MetricFanRPM: 3200}, byName(t, devs["fan:FAN1_1"]))

	// Second collect reuses the cache without calling `sdr dump` again.
	metrics, err = m.Collect(context.Background())
	require.NoError(t, err)
	assert.Len(t, metrics, 2)

	logBytes, err := os.ReadFile(callsFile)
	require.NoError(t, err)
	assert.Equal(t, 1, countLinesContaining(string(logBytes), "sdr dump"))
	assert.Equal(t, 2, countLinesContaining(string(logBytes), "sdr type Temperature"))
	assert.Equal(t, 2, countLinesContaining(string(logBytes), "sdr type Fan"))

	// Close removes the managed temp cache file.
	cachePath := m.tempCache
	require.NotEmpty(t, cachePath)
	require.NoError(t, m.Close())
	_, err = os.Stat(cachePath)
	assert.True(t, os.IsNotExist(err))
}

func countLinesContaining(s, substr string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, substr) {
			n++
		}
	}
	return n
}
