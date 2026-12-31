// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"math"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/densify-dev/gpu-process-exporter/pkg/prometheus"
)

const (
	gpmMinSampleSpacing = 100 * time.Millisecond
	gpmMinMaxSampleGap  = 60 * time.Second
	gpmMibToBytes       = 1024.0 * 1024.0
)

type gpmCounterState struct {
	accumulated float64
	emitted     bool
}

type deviceGpmState struct {
	probed         bool
	supported      bool
	prevSample     nvml.GpmSample
	currSample     nvml.GpmSample
	hasPrevSample  bool
	prevSampleTime time.Time
	grEngine       gpmCounterState
	tensor         gpmCounterState
	dram           gpmCounterState
}

func (g *deviceGpmState) freeSamples() {
	if g.prevSample != nil {
		_ = g.prevSample.Free()
		g.prevSample = nil
	}
	if g.currSample != nil {
		_ = g.currSample.Free()
		g.currSample = nil
	}
	g.hasPrevSample = false
	g.prevSampleTime = time.Time{}
}

func (mc *MetricsCollector) collectGpmMetricsEnabled() bool {
	return mc.collectDeviceMetricsEnabled() && mc.cfg != nil && mc.cfg.CollectGpmMetrics
}

func (mc *MetricsCollector) maxGpmSampleGap() time.Duration {
	if mc.cfg != nil && mc.cfg.DeviceMetricsPollInterval > 0 {
		if gap := 4 * mc.cfg.DeviceMetricsPollInterval; gap > gpmMinMaxSampleGap {
			return gap
		}
	}
	return gpmMinMaxSampleGap
}

func (mc *MetricsCollector) now() time.Time {
	if mc.nowFn != nil {
		return mc.nowFn()
	}
	return time.Now()
}

// collectDeviceGpm runs zero-sleep two-sample NVML GPM collection on the slow tier.
// It returns whether GPM provided fresh PCIe TX and RX throughput readings so the caller
// can fall back to GetPcieThroughput whenever GPM is disabled, unsupported, priming, or fails.
func (mc *MetricsCollector) collectDeviceGpm(
	device nvml.Device,
	state *deviceState,
	snap *deviceSlowTelemetry,
) (pcieTxFromGpm, pcieRxFromGpm bool) {
	if !mc.collectGpmMetricsEnabled() || state == nil || state.invalidated || state.info.MigEnabled {
		return false, false
	}

	g := &state.gpm
	if !g.probed {
		g.probed = true
		support, ret := device.GpmQueryDeviceSupport()
		if isDeviceInvalidatingError(ret) {
			state.markInvalidated(mc)
			return false, false
		}
		if ret != nvml.SUCCESS || support.IsSupportedDevice == 0 {
			g.supported = false
			return false, false
		}
		if mc.gpmSampleAllocFn == nil || mc.gpmMetricsGetFn == nil {
			g.supported = false
			return false, false
		}
		prev, ret1 := mc.gpmSampleAllocFn()
		if ret1 != nvml.SUCCESS || prev == nil {
			g.supported = false
			return false, false
		}
		curr, ret2 := mc.gpmSampleAllocFn()
		if ret2 != nvml.SUCCESS || curr == nil {
			_ = prev.Free()
			g.supported = false
			return false, false
		}
		g.prevSample = prev
		g.currSample = curr
		g.supported = true
	}

	if !g.supported {
		return false, false
	}

	now := mc.now()
	if !g.hasPrevSample {
		ret := device.GpmSampleGet(g.prevSample)
		if isDeviceInvalidatingError(ret) {
			state.markInvalidated(mc)
			return false, false
		}
		if ret == nvml.SUCCESS {
			g.hasPrevSample = true
			g.prevSampleTime = now
		}
		return false, false
	}

	dt := now.Sub(g.prevSampleTime)
	if dt < gpmMinSampleSpacing {
		// Enforce documented >100ms spacing between GPM samples (nvml.h:15596).
		return false, false
	}
	if dt > mc.maxGpmSampleGap() {
		// Rebaseline after an extended polling gap instead of stretching across the stall.
		ret := device.GpmSampleGet(g.prevSample)
		if isDeviceInvalidatingError(ret) {
			state.markInvalidated(mc)
			return false, false
		}
		if ret == nvml.SUCCESS {
			g.prevSampleTime = now
		} else {
			g.hasPrevSample = false
		}
		return false, false
	}

	ret := device.GpmSampleGet(g.currSample)
	if isDeviceInvalidatingError(ret) {
		state.markInvalidated(mc)
		return false, false
	}
	if ret != nvml.SUCCESS {
		g.hasPrevSample = false
		return false, false
	}

	metricsGet := nvml.GpmMetricsGetType{
		Version:    nvml.GPM_METRICS_GET_VERSION,
		NumMetrics: 5,
		Sample1:    g.prevSample,
		Sample2:    g.currSample,
	}
	metricsGet.Metrics[0].MetricId = uint32(nvml.GPM_METRIC_GRAPHICS_UTIL)
	metricsGet.Metrics[1].MetricId = uint32(nvml.GPM_METRIC_ANY_TENSOR_UTIL)
	metricsGet.Metrics[2].MetricId = uint32(nvml.GPM_METRIC_DRAM_BW_UTIL)
	metricsGet.Metrics[3].MetricId = uint32(nvml.GPM_METRIC_PCIE_TX_PER_SEC)
	metricsGet.Metrics[4].MetricId = uint32(nvml.GPM_METRIC_PCIE_RX_PER_SEC)

	getRet := mc.gpmMetricsGetFn(&metricsGet)

	// Reuse handles by swapping (prev, curr) regardless of individual metric status.
	g.prevSample, g.currSample = g.currSample, g.prevSample
	g.prevSampleTime = now

	if isDeviceInvalidatingError(getRet) {
		state.markInvalidated(mc)
		return false, false
	}
	if getRet != nvml.SUCCESS {
		return false, false
	}

	dtSec := dt.Seconds()
	applyGpmUtilCounter(&g.grEngine, metricsGet.Metrics[0], dtSec)
	applyGpmUtilCounter(&g.tensor, metricsGet.Metrics[1], dtSec)
	applyGpmUtilCounter(&g.dram, metricsGet.Metrics[2], dtSec)

	if m := metricsGet.Metrics[3]; isValidGpmRate(m) {
		snap.pcieTxBytesPerSecond = prometheus.ValidFloat64(m.Value * gpmMibToBytes)
		pcieTxFromGpm = snap.pcieTxBytesPerSecond.Valid
	}
	if m := metricsGet.Metrics[4]; isValidGpmRate(m) {
		snap.pcieRxBytesPerSecond = prometheus.ValidFloat64(m.Value * gpmMibToBytes)
		pcieRxFromGpm = snap.pcieRxBytesPerSecond.Valid
	}
	return pcieTxFromGpm, pcieRxFromGpm
}

func applyGpmUtilCounter(counter *gpmCounterState, m nvml.GpmMetric, dtSec float64) {
	if nvml.Return(m.NvmlReturn) != nvml.SUCCESS || math.IsNaN(m.Value) || math.IsInf(m.Value, 0) {
		return
	}
	if m.Value < 0 || m.Value > maxUtilPercent {
		return
	}
	counter.accumulated += m.Value * dtSec
	counter.emitted = true
}

func isValidGpmRate(m nvml.GpmMetric) bool {
	return nvml.Return(m.NvmlReturn) == nvml.SUCCESS &&
		!math.IsNaN(m.Value) &&
		!math.IsInf(m.Value, 0) &&
		m.Value >= 0
}
