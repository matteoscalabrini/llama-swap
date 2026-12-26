//go:build !linux

package monitor

import (
	"context"
	"errors"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

// Hwmon reads Linux host hardware sensors. It fails on other platforms.
type Hwmon struct{ schedule }

var _ perf.Collector = (*Hwmon)(nil)

func NewHwmon() *Hwmon { return &Hwmon{} }

func (h *Hwmon) Name() string { return config.MonitorHwmon }

func (h *Hwmon) scheduleFor(perfConf config.PerformanceConfig, cfg config.MonitorConfig) schedule {
	sched := schedule{every: perfConf.MonitorEvery(cfg)}
	if d := cfg.Settings.Common().DisableIdlePause; d != nil {
		sched.requireActive = !*d
	}
	return sched
}

func (h *Hwmon) Collect(context.Context) ([]perf.Metric, error) {
	return nil, errors.New("hwmon is only available on Linux")
}
