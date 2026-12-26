package perf

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPerf_AutoMonitors(t *testing.T) {
	all := func(string) bool { return true }
	none := func(string) bool { return false }

	assert.Equal(t, []string{"sysmon", "hwmon", "ipmi", "xpu-smi", "sysfs", "nvidia-smi", "rocm-smi", "lactd"}, autoMonitors("linux", all))
	assert.Equal(t, []string{"sysmon"}, autoMonitors("linux", none))
	assert.Equal(t, []string{"sysmon", "sysfs", "lactd"}, autoMonitors("linux", func(n string) bool { return n == "sysfs" || n == "lactd" }))
	assert.Equal(t, []string{"sysmon", "nvidia-smi"}, autoMonitors("linux", func(n string) bool { return n == "nvidia-smi" }))
	assert.Equal(t, []string{"sysmon", "nvidia-smi", "d3dkmt"}, autoMonitors("windows", all))
	assert.Equal(t, []string{"sysmon", "mactop", "ioreg"}, autoMonitors("darwin", all))
	assert.Equal(t, []string{"sysmon", "nvidia-smi"}, autoMonitors("freebsd", all))
}

func TestPerf_AutoReturnsValidConfigs(t *testing.T) {
	monitors := Auto()
	assert.NotEmpty(t, monitors)
	assert.Equal(t, "sysmon", monitors[0].Use)
	for _, m := range monitors {
		assert.NotNil(t, m.Settings, m.Use)
	}
}

func TestPerf_SysfsHasGPU(t *testing.T) {
	root := t.TempDir()
	assert.False(t, sysfsHasGPU(root))

	// a virtual GPU without sensors
	require.NoError(t, os.MkdirAll(filepath.Join(root, "class/drm/card0/device"), 0o755))
	assert.False(t, sysfsHasGPU(root))

	require.NoError(t, os.MkdirAll(filepath.Join(root, "class/drm/card0/device/hwmon/hwmon3"), 0o755))
	assert.True(t, sysfsHasGPU(root))
}

func TestPerf_HwmonAvailable(t *testing.T) {
	root := t.TempDir()
	assert.False(t, hwmonAvailable(root))

	freqDir := filepath.Join(root, "devices/system/cpu/cpu0/cpufreq")
	require.NoError(t, os.MkdirAll(freqDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(freqDir, "scaling_cur_freq"), []byte("2400000\n"), 0o644))
	assert.True(t, hwmonAvailable(root))
}

func TestAuto_FindLactSocketSkipsRegularFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "lactd.sock")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	t.Setenv("LACT_DAEMON_SOCKET_PATH", file)
	assert.NotEqual(t, file, FindLactSocket())
}
