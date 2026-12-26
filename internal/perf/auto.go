package perf

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// Auto builds the monitor list used when performance.monitors is empty. It
// picks the monitors for the current OS whose tool or service is available,
// in order of preference. The Controller takes each metric from the first
// monitor that reports it and prunes monitors that add nothing, so sources
// that need no extra install come before vendor tools that report the same:
//
//   - linux:   sysmon, hwmon, ipmi, xpu-smi, sysfs, nvidia-smi, rocm-smi, lactd
//   - windows: sysmon, nvidia-smi, d3dkmt
//   - darwin:  sysmon, mactop, ioreg
//   - others:  sysmon, nvidia-smi
//
// xpu-smi comes before sysfs because sysfs reads Intel GPUs only partly: it
// counts VRAM and engine use only for processes of llama-swap's user, and
// reads sensors only while the GPU is in use. xpu-smi reports the whole
// device, and is only found when the user installed it. For AMD, sysfs reads
// the same kernel counters as rocm-smi and lactd without waking an idle GPU,
// so it comes before them.
func Auto() []config.MonitorConfig {
	names := autoMonitors(runtime.GOOS, monitorAvailable)
	out := make([]config.MonitorConfig, 0, len(names))
	for _, name := range names {
		mc, err := config.NewMonitorConfig(name)
		if err != nil {
			// only possible if the lists here and in config disagree
			panic(err)
		}
		out = append(out, mc)
	}
	return out
}

// autoMonitors returns the monitor names for goos that available accepts,
// in order of preference.
func autoMonitors(goos string, available func(name string) bool) []string {
	var candidates []string
	switch goos {
	case "linux":
		candidates = []string{
			config.MonitorHwmon,
			config.MonitorIpmi,
			config.MonitorXpuSmi,
			config.MonitorSysfs,
			config.MonitorNvidiaSmi,
			config.MonitorRocmSmi,
			config.MonitorLactd,
		}
	case "windows":
		candidates = []string{config.MonitorNvidiaSmi, config.MonitorD3dkmt}
	case "darwin":
		candidates = []string{config.MonitorMactop, config.MonitorIoreg}
	default:
		candidates = []string{config.MonitorNvidiaSmi}
	}

	out := []string{config.MonitorSysmon}
	for _, name := range candidates {
		if available(name) {
			out = append(out, name)
		}
	}
	return out
}

// monitorAvailable reports whether the tool or service a monitor reads from
// is present on this machine.
func monitorAvailable(name string) bool {
	switch name {
	case config.MonitorSysmon, config.MonitorD3dkmt:
		return true
	case config.MonitorHwmon:
		return hwmonAvailable("/sys")
	case config.MonitorIpmi:
		return ipmiAvailable()
	case config.MonitorLactd:
		return FindLactSocket() != ""
	case config.MonitorSysfs:
		return sysfsHasGPU("/sys")
	default:
		// the monitor name is the name of its CLI
		_, err := exec.LookPath(name)
		return err == nil
	}
}

// FindLactSocket returns the path of the LACT daemon socket, or "" if none
// exists. It checks $LACT_DAEMON_SOCKET_PATH, /run/lactd.sock and
// /run/user/<uid>/lactd.sock, in that order, skipping paths that are not
// sockets.
func FindLactSocket() string {
	if p := os.Getenv("LACT_DAEMON_SOCKET_PATH"); p != "" && isSocket(p) {
		return p
	}

	const rootPath = "/run/lactd.sock"
	if isSocket(rootPath) {
		return rootPath
	}

	u, err := user.Current()
	if err != nil {
		return ""
	}
	userPath := filepath.Join("/run/user", u.Uid, "lactd.sock")
	if isSocket(userPath) {
		return userPath
	}
	return ""
}

func isSocket(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode()&os.ModeSocket != 0
}

// sysfsHasGPU reports whether the sysfs monitor has a GPU to report: a DRM
// card with hwmon sensors, or one using the amdgpu driver.
func sysfsHasGPU(root string) bool {
	if hwmon, _ := filepath.Glob(filepath.Join(root, "class/drm/card[0-9]*/device/hwmon/hwmon*")); len(hwmon) > 0 {
		return true
	}
	drivers, _ := filepath.Glob(filepath.Join(root, "class/drm/card[0-9]*/device/driver"))
	for _, d := range drivers {
		if target, err := filepath.EvalSymlinks(d); err == nil && filepath.Base(target) == "amdgpu" {
			return true
		}
	}
	return false
}

// hwmonAvailable reports whether Linux CPU frequency scaling or hwmon sensors
// are present under root.
func hwmonAvailable(root string) bool {
	if freqs, _ := filepath.Glob(filepath.Join(root, "devices/system/cpu/cpu[0-9]*/cpufreq/*_cur_freq")); len(freqs) > 0 {
		return true
	}
	if hwmons, _ := filepath.Glob(filepath.Join(root, "class/hwmon/hwmon*/name")); len(hwmons) > 0 {
		return true
	}
	return false
}

// ipmiAvailable reports whether ipmitool is in PATH and a local IPMI device
// node exists.
func ipmiAvailable() bool {
	if _, err := exec.LookPath("ipmitool"); err != nil {
		return false
	}
	for _, dev := range []string{"/dev/ipmi0", "/dev/ipmi/0", "/dev/ipmidev/0"} {
		if _, err := os.Stat(dev); err == nil {
			return true
		}
	}
	return false
}
