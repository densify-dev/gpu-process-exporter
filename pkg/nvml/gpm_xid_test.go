// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"math"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	nvmlapi "github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/densify-dev/gpu-process-exporter/pkg/config"
	"github.com/densify-dev/gpu-process-exporter/pkg/kube"
	"github.com/densify-dev/gpu-process-exporter/pkg/model"
	"github.com/densify-dev/gpu-process-exporter/pkg/process"
	gpuprom "github.com/densify-dev/gpu-process-exporter/pkg/prometheus"
	clientprom "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func TestGpmTwoSampleIntegrationSpacingRebaselineAndFallback(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: time.Second,
		CollectDeviceMetrics:      true,
		CollectGpmMetrics:         true,
	}

	now := time.Unix(1700000000, 0).UTC()
	allocCount := 0
	freeCount := 0
	gpmMetricsCalls := 0
	pcieFallbackCalls := 0

	dev := newBaseMockDevice("GPU-H100", "NVIDIA H100 80GB HBM3")
	dev.GpmQueryDeviceSupportFunc = func() (nvmlapi.GpmSupport, nvmlapi.Return) {
		return nvmlapi.GpmSupport{Version: 1, IsSupportedDevice: 1}, nvmlapi.SUCCESS
	}
	dev.GpmSampleGetFunc = func(nvmlapi.GpmSample) nvmlapi.Return {
		return nvmlapi.SUCCESS
	}
	dev.GetPcieThroughputFunc = func(c nvmlapi.PcieUtilCounter) (uint32, nvmlapi.Return) {
		pcieFallbackCalls++
		if c == nvmlapi.PCIE_UTIL_TX_BYTES {
			return 100, nvmlapi.SUCCESS // 100,000 B/s
		}
		return 200, nvmlapi.SUCCESS // 200,000 B/s
	}

	grVal, tensorVal, dramVal := 60.0, 40.0, 80.0
	pcieTxMib, pcieRxMib := 10.0, 20.0
	pcieRxStatus := nvmlapi.SUCCESS

	mc, gmp := newDeviceTestCollector(cfg)
	mc.nowFn = func() time.Time { return now }
	mc.gpmSampleAllocFn = func() (nvmlapi.GpmSample, nvmlapi.Return) {
		allocCount++
		return &nvmlmock.GpmSample{
			FreeFunc: func() nvmlapi.Return {
				freeCount++
				return nvmlapi.SUCCESS
			},
		}, nvmlapi.SUCCESS
	}
	mc.gpmMetricsGetFn = func(m *nvmlapi.GpmMetricsGetType) nvmlapi.Return {
		if m.Metrics[1].MetricId != uint32(nvmlapi.GPM_METRIC_ANY_TENSOR_UTIL) {
			t.Errorf("tensor GPM MetricId = %d, want GPM_METRIC_ANY_TENSOR_UTIL (%d)",
				m.Metrics[1].MetricId, nvmlapi.GPM_METRIC_ANY_TENSOR_UTIL)
		}
		gpmMetricsCalls++
		m.Metrics[0].NvmlReturn = uint32(nvmlapi.SUCCESS)
		m.Metrics[0].Value = grVal
		m.Metrics[1].NvmlReturn = uint32(nvmlapi.SUCCESS)
		m.Metrics[1].Value = tensorVal
		m.Metrics[2].NvmlReturn = uint32(nvmlapi.SUCCESS)
		m.Metrics[2].Value = dramVal
		m.Metrics[3].NvmlReturn = uint32(nvmlapi.SUCCESS)
		m.Metrics[3].Value = pcieTxMib
		m.Metrics[4].NvmlReturn = uint32(pcieRxStatus)
		m.Metrics[4].Value = pcieRxMib
		return nvmlapi.SUCCESS
	}

	run := func(count int) {
		mc.collect(
			func() (int, nvmlapi.Return) { return count, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
	}

	// Pass 1 (t=0): allocates 2 reusable handles, primes prevSample, falls back to GetPcieThroughput.
	run(1)
	if allocCount != 2 || gpmMetricsCalls != 0 {
		t.Fatalf("priming: allocCount=%d gpmMetricsCalls=%d, want 2 and 0", allocCount, gpmMetricsCalls)
	}
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDevicePcieTxBytesPerSecondName); !ok || got != 100_000 {
		t.Fatalf("priming PCIe TX fallback = %v (ok=%v), want 100000", got, ok)
	}

	// Pass 2 (t=+50ms < 100ms min spacing): skips GPM computation.
	now = now.Add(50 * time.Millisecond)
	run(1)
	if gpmMetricsCalls != 0 {
		t.Fatalf("gpmMetricsCalls at 50ms spacing = %d, want 0", gpmMetricsCalls)
	}

	// Pass 3 (t=+5s): integrates 5s interval -> gr=300, tensor=200, dram=400; PCIe TX uses GPM, RX falls back.
	now = now.Add(4950 * time.Millisecond) // exact +5.0s from t=0
	pcieRxStatus = nvmlapi.ERROR_NOT_SUPPORTED
	fallbackBefore := pcieFallbackCalls
	run(1)
	if gpmMetricsCalls != 1 || allocCount != 2 {
		t.Fatalf("after 5s: gpmMetricsCalls=%d allocCount=%d, want 1 and 2 (reused)", gpmMetricsCalls, allocCount)
	}
	// Only RX needed GetPcieThroughput fallback (1 call instead of 2).
	if got := pcieFallbackCalls - fallbackBefore; got != 1 {
		t.Fatalf("pcieFallbackCalls when TX from GPM & RX failed = %d, want 1", got)
	}
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceGrEngineActiveName); !ok || math.Abs(got-300) > 1e-6 {
		t.Fatalf("gr_engine_active = %v (ok=%v), want 300", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceTensorActiveName); !ok || math.Abs(got-200) > 1e-6 {
		t.Fatalf("tensor_active = %v (ok=%v), want 200", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceDramActiveName); !ok || math.Abs(got-400) > 1e-6 {
		t.Fatalf("dram_active = %v (ok=%v), want 400", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDevicePcieTxBytesPerSecondName); !ok ||
		got != 10*1024*1024 {
		t.Fatalf("GPM PCIe TX = %v (ok=%v), want %v", got, ok, 10*1024*1024)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDevicePcieRxBytesPerSecondName); !ok || got != 200_000 {
		t.Fatalf("fallback PCIe RX = %v (ok=%v), want 200000", got, ok)
	}

	// Pass 4 (t=+10s, 0% idle): GPM counters stay visible at accumulated values.
	now = now.Add(5 * time.Second)
	grVal, tensorVal, dramVal = 0, math.NaN(), 0
	pcieRxStatus = nvmlapi.SUCCESS
	run(1)
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceGrEngineActiveName); !ok || math.Abs(got-300) > 1e-6 {
		t.Fatalf("idle gr_engine_active = %v (ok=%v), want 300", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceTensorActiveName); !ok || math.Abs(got-200) > 1e-6 {
		t.Fatalf("NaN-skipped tensor_active = %v (ok=%v), want 200", got, ok)
	}

	// Pass 5 (t=+120s gap > 60s): rebaselines without integrating across the stall.
	now = now.Add(120 * time.Second)
	grVal = 100
	callsBeforeGap := gpmMetricsCalls
	run(1)
	if gpmMetricsCalls != callsBeforeGap {
		t.Fatalf("expected rebaseline after 120s gap without GpmMetricsGet call")
	}

	// Remove GPU -> both GpmSample handles must be freed.
	run(0)
	if freeCount != 2 {
		t.Fatalf("GpmSample Free() calls on GPU removal = %d, want 2", freeCount)
	}
}

func TestGpmDisabledStillAllowsPcieFallbackOnHopper(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: time.Second,
		CollectDeviceMetrics:      true,
		CollectGpmMetrics:         false,
	}
	dev := newBaseMockDevice("GPU-H100", "NVIDIA H100 80GB HBM3")
	mc, gmp := newDeviceTestCollector(cfg)
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
	)

	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if _, ok := families[gpuprom.MetricDeviceGrEngineActiveName]; ok {
		t.Fatalf("GPM metrics must not be emitted when COLLECT_GPM_METRICS=false")
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDevicePcieTxBytesPerSecondName); !ok || got != 500_000 {
		t.Fatalf("PCIe TX fallback when GPM disabled = %v (ok=%v), want 500000", got, ok)
	}
}

func TestXidFirstEventBusDropRetentionAndEventSetRebuild(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		ScrapeInterval:            20 * time.Second,
		DeviceMetricsPollInterval: time.Second,
		CollectDeviceMetrics:      true,
	}
	now := time.Unix(1700000000, 0).UTC()
	registeredAt := now

	dev := newBaseMockDevice("GPU-XID-1", "NVIDIA H100 80GB HBM3")
	registerCalls := 0
	dev.RegisterEventsFunc = func(eventTypes uint64, _ nvmlapi.EventSet) nvmlapi.Return {
		if eventTypes != nvmlapi.EventTypeXidCriticalError {
			t.Errorf("unexpected eventTypes = %d", eventTypes)
		}
		registerCalls++
		return nvmlapi.SUCCESS
	}

	var queuedEvents []nvmlapi.EventData
	nextWaitReturn := nvmlapi.ERROR_TIMEOUT
	freeCalls := 0
	createCalls := 0

	makeEventSet := func() nvmlapi.EventSet {
		return &nvmlmock.EventSet{
			WaitFunc: func(timeout uint32) (nvmlapi.EventData, nvmlapi.Return) {
				if timeout != 0 {
					t.Errorf("EventSet.Wait timeout = %d, want 0 (non-blocking)", timeout)
				}
				if len(queuedEvents) > 0 {
					ev := queuedEvents[0]
					queuedEvents = queuedEvents[1:]
					return ev, nvmlapi.SUCCESS
				}
				ret := nextWaitReturn
				nextWaitReturn = nvmlapi.ERROR_TIMEOUT
				return nvmlapi.EventData{}, ret
			},
			FreeFunc: func() nvmlapi.Return {
				freeCalls++
				return nvmlapi.SUCCESS
			},
		}
	}

	mc, gmp := newDeviceTestCollector(cfg)
	mc.nowFn = func() time.Time { return now }
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) {
		createCalls++
		return makeEventSet(), nvmlapi.SUCCESS
	}

	run := func(count int) {
		mc.collect(
			func() (int, nvmlapi.Return) { return count, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
	}

	// Tick 0: healthy GPU -> registers in EventSet, emits 0 XID series (lazy).
	run(1)
	if createCalls != 1 || registerCalls != 1 {
		t.Fatalf("createCalls=%d registerCalls=%d, want 1 and 1", createCalls, registerCalls)
	}
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if _, ok := families[gpuprom.MetricDeviceXidErrorsTotalName]; ok {
		t.Fatalf("healthy GPU must emit 0 XID series")
	}

	// Tick 1: lone first XID 79 event fires; UUID resolved via cached handleToUUID (NOT GetUUID on event).
	now = now.Add(time.Second)
	queuedEvents = []nvmlapi.EventData{
		{
			Device:    dev,
			EventType: nvmlapi.EventTypeXidCriticalError,
			EventData: 79,
		},
	}
	run(1)
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	xidFamily, ok := families[gpuprom.MetricDeviceXidErrorsTotalName]
	if !ok || len(xidFamily.GetMetric()) != 1 {
		t.Fatalf("expected 1 XID metric series after first event")
	}
	xidMetric := xidFamily.GetMetric()[0]
	if got := xidMetric.GetCounter().GetValue(); got != 1 {
		t.Fatalf("XID 79 counter = %v, want 1", got)
	}
	if got := xidMetric.GetCounter().GetCreatedTimestamp().AsTime(); !got.Equal(registeredAt) {
		t.Fatalf("XID CreatedTimestamp = %v, want %v", got, registeredAt)
	}

	// Tick 2: GPU disappears from enumeration (bus drop after XID 79).
	// Live gauges must expire immediately, while XID 79 counter is retained for 1.5 * 20s = 30s.
	now = now.Add(time.Second)
	run(0)
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if _, ok := families[gpuprom.MetricDeviceTemperatureCelsiusName]; ok {
		t.Fatalf("dead GPU live temperature gauge must expire immediately on bus drop")
	}
	if _, ok := families[gpuprom.MetricDeviceMemoryTotalBytesName]; ok {
		t.Fatalf("dead GPU memory total gauge must expire immediately on bus drop")
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceXidErrorsTotalName); !ok || got != 1 {
		t.Fatalf("retained XID 79 counter immediately after bus drop = %v (ok=%v), want 1", got, ok)
	}

	// Still retained at +25s (< 30s = 1.5 * SCRAPE_INTERVAL).
	now = now.Add(25 * time.Second)
	run(0)
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceXidErrorsTotalName); !ok || got != 1 {
		t.Fatalf("retained XID 79 counter at +25s = %v (ok=%v), want 1", got, ok)
	}

	// Pruned after +31s (> 30s retention window).
	now = now.Add(6 * time.Second)
	run(0)
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if _, ok := families[gpuprom.MetricDeviceXidErrorsTotalName]; ok {
		t.Fatalf("retained XID 79 counter should have expired after 1.5 * SCRAPE_INTERVAL")
	}

	// EventSet recovery on ERROR_GPU_IS_LOST rebuilds EventSet and re-registers healthy GPUs.
	nextWaitReturn = nvmlapi.ERROR_GPU_IS_LOST
	run(1)
	if !mc.xid.needsRebuild {
		t.Fatalf("expected needsRebuild = true after ERROR_GPU_IS_LOST")
	}
	run(1)
	if createCalls != 2 || freeCalls != 1 {
		t.Fatalf("EventSet rebuild: createCalls=%d freeCalls=%d, want 2 and 1", createCalls, freeCalls)
	}

	// Shutdown cleanup frees active EventSet.
	mc.cleanup()
	if freeCalls != 2 {
		t.Fatalf("EventSet Free() calls after cleanup = %d, want 2", freeCalls)
	}
}

func TestGpuIsLostAtHandleLookupExpiresStaleLiveGaugesWhileKeepingXid(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		ScrapeInterval:            20 * time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
	}
	dev := newBaseMockDevice("GPU-LOST-1", "NVIDIA H100 80GB HBM3")
	dev.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return { return nvmlapi.SUCCESS }

	var queuedEvents []nvmlapi.EventData
	mc, gmp := newDeviceTestCollector(cfg)
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) {
		return &nvmlmock.EventSet{
			WaitFunc: func(uint32) (nvmlapi.EventData, nvmlapi.Return) {
				if len(queuedEvents) > 0 {
					ev := queuedEvents[0]
					queuedEvents = queuedEvents[1:]
					return ev, nvmlapi.SUCCESS
				}
				return nvmlapi.EventData{}, nvmlapi.ERROR_TIMEOUT
			},
			FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS },
		}, nvmlapi.SUCCESS
	}

	// Healthy poll populates temperature, power, and registers for XID events.
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
	)
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceTemperatureCelsiusName); !ok || got != 62.5 {
		t.Fatalf("healthy temp = %v (ok=%v), want 62.5", got, ok)
	}

	// XID 79 fires and GPU handle lookup fails with ERROR_GPU_IS_LOST.
	queuedEvents = []nvmlapi.EventData{{
		Device:    dev,
		EventType: nvmlapi.EventTypeXidCriticalError,
		EventData: 79,
	}}
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return nil, nvmlapi.ERROR_GPU_IS_LOST },
	)
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if _, ok := families[gpuprom.MetricDeviceTemperatureCelsiusName]; ok {
		t.Fatalf("stale temperature gauge must expire immediately on ERROR_GPU_IS_LOST")
	}
	if _, ok := families[gpuprom.MetricDevicePowerUsageWattsName]; ok {
		t.Fatalf("stale power gauge must expire immediately on ERROR_GPU_IS_LOST")
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceXidErrorsTotalName); !ok || got != 1 {
		t.Fatalf("XID 79 counter after ERROR_GPU_IS_LOST = %v (ok=%v), want 1", got, ok)
	}

	// GPU recovers -> slow-tier gauges immediately re-prime on next healthy tick.
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
	)
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceTemperatureCelsiusName); !ok || got != 62.5 {
		t.Fatalf("recovered temp = %v (ok=%v), want 62.5", got, ok)
	}
}

func TestXidDrainLoopIsBounded(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: time.Second,
		CollectDeviceMetrics:      true,
	}
	dev := newBaseMockDevice("GPU-STORM", "NVIDIA H100")
	dev.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return { return nvmlapi.SUCCESS }

	waitCalls := 0
	mc, _ := newDeviceTestCollector(cfg)
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) {
		return &nvmlmock.EventSet{
			WaitFunc: func(uint32) (nvmlapi.EventData, nvmlapi.Return) {
				waitCalls++
				return nvmlapi.EventData{
					Device:    dev,
					EventType: nvmlapi.EventTypeXidCriticalError,
					EventData: 31,
				}, nvmlapi.SUCCESS
			},
			FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS },
		}, nvmlapi.SUCCESS
	}

	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
	)

	if waitCalls != maxXidEventsPerTick {
		t.Fatalf("EventSet.Wait calls during XID storm = %d, want bounded %d", waitCalls, maxXidEventsPerTick)
	}
}

func BenchmarkCollectEightGPUs(b *testing.B) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        b.TempDir(),
		DriverPollInterval:        time.Second,
		ScrapeInterval:            20 * time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
		CollectGpmMetrics:         true,
	}
	const numGPUs = 8
	devices := make([]*nvmlmock.Device, numGPUs)
	for i := 0; i < numGPUs; i++ {
		dev := newBaseMockDevice("GPU-BENCH-"+strconv.Itoa(i), "NVIDIA H100 80GB HBM3")
		dev.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return { return nvmlapi.SUCCESS }
		dev.GpmQueryDeviceSupportFunc = func() (nvmlapi.GpmSupport, nvmlapi.Return) {
			return nvmlapi.GpmSupport{Version: 1, IsSupportedDevice: 1}, nvmlapi.SUCCESS
		}
		dev.GpmSampleGetFunc = func(nvmlapi.GpmSample) nvmlapi.Return { return nvmlapi.SUCCESS }
		devices[i] = dev
	}

	now := time.Unix(1700000000, 0).UTC()
	mc, _ := newDeviceTestCollector(cfg)
	mc.nowFn = func() time.Time { return now }
	mc.gpmSampleAllocFn = func() (nvmlapi.GpmSample, nvmlapi.Return) {
		return &nvmlmock.GpmSample{FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS }}, nvmlapi.SUCCESS
	}
	mc.gpmMetricsGetFn = func(m *nvmlapi.GpmMetricsGetType) nvmlapi.Return {
		for i := uint32(0); i < m.NumMetrics; i++ {
			m.Metrics[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
			m.Metrics[i].Value = 50
		}
		return nvmlapi.SUCCESS
	}
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) {
		return &nvmlmock.EventSet{
			WaitFunc: func(uint32) (nvmlapi.EventData, nvmlapi.Return) {
				return nvmlapi.EventData{}, nvmlapi.ERROR_TIMEOUT
			},
			FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS },
		}, nvmlapi.SUCCESS
	}

	// Prime initial discovery.
	mc.collect(
		func() (int, nvmlapi.Return) { return numGPUs, nvmlapi.SUCCESS },
		func(i int) (nvmlapi.Device, nvmlapi.Return) { return devices[i], nvmlapi.SUCCESS },
	)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		now = now.Add(time.Second)
		mc.collect(
			func() (int, nvmlapi.Return) { return numGPUs, nvmlapi.SUCCESS },
			func(idx int) (nvmlapi.Device, nvmlapi.Return) { return devices[idx], nvmlapi.SUCCESS },
		)
	}
	mc.cleanup()
}

func TestSustainedGpuIsLostExpiresCapacityAndRetainsThenExpiresXidWithRateLimitedLogs(t *testing.T) {
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		ScrapeInterval:            20 * time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
	}
	now := time.Unix(1700000000, 0).UTC()
	dev0 := newBaseMockDevice("GPU-HEALTHY-0", "NVIDIA H100 80GB HBM3")
	dev1 := newBaseMockDevice("GPU-BUSLOST-1", "NVIDIA H100 80GB HBM3")
	dev0.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return { return nvmlapi.SUCCESS }
	dev1.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return { return nvmlapi.SUCCESS }

	var queuedEvents []nvmlapi.EventData
	persistentEventSetLost := false
	mc, gmp := newDeviceTestCollector(cfg)
	mc.nowFn = func() time.Time { return now }
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) {
		return &nvmlmock.EventSet{
			WaitFunc: func(uint32) (nvmlapi.EventData, nvmlapi.Return) {
				if len(queuedEvents) > 0 {
					ev := queuedEvents[0]
					queuedEvents = queuedEvents[1:]
					return ev, nvmlapi.SUCCESS
				}
				if persistentEventSetLost {
					return nvmlapi.EventData{}, nvmlapi.ERROR_GPU_IS_LOST
				}
				return nvmlapi.EventData{}, nvmlapi.ERROR_TIMEOUT
			},
			FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS },
		}, nvmlapi.SUCCESS
	}

	gpu1Lost := false
	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 2, nvmlapi.SUCCESS },
			func(idx int) (nvmlapi.Device, nvmlapi.Return) {
				if idx == 1 && gpu1Lost {
					return nil, nvmlapi.ERROR_GPU_IS_LOST
				}
				if idx == 0 {
					return dev0, nvmlapi.SUCCESS
				}
				return dev1, nvmlapi.SUCCESS
			},
		)
	}

	// Tick 0: both GPUs healthy (2 memory_total_bytes series).
	run()
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got := len(families[gpuprom.MetricDeviceMemoryTotalBytesName].GetMetric()); got != 2 {
		t.Fatalf("healthy memory_total_bytes series count = %d, want 2", got)
	}

	// Tick 1: GPU-1 drops off the PCIe bus with XID 79 while DeviceGetCount continues returning 2!
	gpu1Lost = true
	queuedEvents = []nvmlapi.EventData{{
		Device:    dev1,
		EventType: nvmlapi.EventTypeXidCriticalError,
		EventData: 79,
	}}
	now = now.Add(time.Second)
	run()

	// Dead GPU-1 capacity MUST immediately disappear (leaving only healthy GPU-0), while XID 79 is retained!
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got := len(families[gpuprom.MetricDeviceMemoryTotalBytesName].GetMetric()); got != 1 {
		t.Fatalf("memory_total_bytes series count after GPU-1 bus drop = %d, want 1 (dead GPU expired)", got)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceXidErrorsTotalName); !ok || got != 1 {
		t.Fatalf("retained XID 79 on bus drop = %v (ok=%v), want 1", got, ok)
	}

	// Simulate 34 more consecutive 1s ticks with GPU-1 returning ERROR_GPU_IS_LOST (> 30s = 1.5 * 20s)
	// AND EventSet.Wait(0) returning ERROR_GPU_IS_LOST continuously.
	persistentEventSetLost = true
	for sec := 0; sec < 34; sec++ {
		now = now.Add(time.Second)
		run()
		mc.recordPollDuration(1500 * time.Millisecond)
	}

	// XID 79 series must now have expired cleanly!
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if _, ok := families[gpuprom.MetricDeviceXidErrorsTotalName]; ok {
		t.Fatal("XID 79 series must expire after 1.5 * SCRAPE_INTERVAL even while DeviceGetCount stays 2")
	}

	// Handle error log, EventSet rebuild log, and overdue poll log must all be strictly rate-limited!
	logs := logBuf.String()
	handleErrCount := strings.Count(logs, "get device handle for index 1 failed: ERROR_GPU_IS_LOST")
	if handleErrCount < 1 || handleErrCount > 3 {
		t.Fatalf("handle error log count over 35s = %d, want rate-limited 1..3", handleErrCount)
	}
	rebuildLogCount := strings.Count(logs, "xid event set reported ERROR_GPU_IS_LOST")
	if rebuildLogCount < 1 || rebuildLogCount > 3 {
		t.Fatalf("EventSet ERROR_GPU_IS_LOST log count over 34s = %d, want rate-limited 1..3", rebuildLogCount)
	}
	overdueLogCount := strings.Count(logs, "overdue_polls=")
	if overdueLogCount < 1 || overdueLogCount > 4 {
		t.Fatalf("overdue poll log count over 34s = %d, want rate-limited 1..4", overdueLogCount)
	}
}

func TestGetUuidGpuIsLostAndWaitOnlyGpuIsLostRetiresCapacityWithoutFabricatedXid(t *testing.T) {
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		ScrapeInterval:            20 * time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
	}
	now := time.Unix(1700000000, 0).UTC()

	// Part A: Index lookup succeeds, but device.GetUUID() returns ERROR_GPU_IS_LOST after an XID 79 event.
	dev0 := newBaseMockDevice("GPU-UUID-OK-0", "NVIDIA H100 80GB HBM3")
	dev1Lost := false
	dev1 := newBaseMockDevice("GPU-UUID-LOST-1", "NVIDIA H100 80GB HBM3")
	dev1.GetUUIDFunc = func() (string, nvmlapi.Return) {
		if dev1Lost {
			return "", nvmlapi.ERROR_GPU_IS_LOST
		}
		return "GPU-UUID-LOST-1", nvmlapi.SUCCESS
	}
	dev0.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return { return nvmlapi.SUCCESS }
	dev1.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return { return nvmlapi.SUCCESS }

	var queuedEvents []nvmlapi.EventData
	waitOnlyLost := false
	mc, gmp := newDeviceTestCollector(cfg)
	mc.nowFn = func() time.Time { return now }
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) {
		return &nvmlmock.EventSet{
			WaitFunc: func(uint32) (nvmlapi.EventData, nvmlapi.Return) {
				if len(queuedEvents) > 0 {
					ev := queuedEvents[0]
					queuedEvents = queuedEvents[1:]
					return ev, nvmlapi.SUCCESS
				}
				if waitOnlyLost {
					return nvmlapi.EventData{}, nvmlapi.ERROR_GPU_IS_LOST
				}
				return nvmlapi.EventData{}, nvmlapi.ERROR_TIMEOUT
			},
			FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS },
		}, nvmlapi.SUCCESS
	}

	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 2, nvmlapi.SUCCESS },
			func(idx int) (nvmlapi.Device, nvmlapi.Return) {
				if idx == 0 {
					return dev0, nvmlapi.SUCCESS
				}
				return dev1, nvmlapi.SUCCESS
			},
		)
	}

	run()
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got := len(families[gpuprom.MetricDeviceMemoryTotalBytesName].GetMetric()); got != 2 {
		t.Fatalf("healthy memory_total_bytes series count = %d, want 2", got)
	}

	// GPU-1 drops during GetUUID() with queued XID 79: dead 80 GiB capacity must expire immediately,
	// XID 79 must be retained for 1.5 * 20s = 30s and then expire, and GetUUID log must be rate-limited!
	dev1Lost = true
	queuedEvents = []nvmlapi.EventData{{
		Device:    dev1,
		EventType: nvmlapi.EventTypeXidCriticalError,
		EventData: 79,
	}}
	now = now.Add(time.Second)
	run()

	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got := len(families[gpuprom.MetricDeviceMemoryTotalBytesName].GetMetric()); got != 1 {
		t.Fatalf("memory_total_bytes count after GetUUID ERROR_GPU_IS_LOST = %d, want 1", got)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceXidErrorsTotalName); !ok || got != 1 {
		t.Fatalf("retained XID 79 after GetUUID ERROR_GPU_IS_LOST = %v (ok=%v), want 1", got, ok)
	}

	for sec := 0; sec < 34; sec++ {
		now = now.Add(time.Second)
		run()
	}
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if _, ok := families[gpuprom.MetricDeviceXidErrorsTotalName]; ok {
		t.Fatal("retained XID 79 after GetUUID ERROR_GPU_IS_LOST must expire after 1.5 * SCRAPE_INTERVAL")
	}
	uuidErrCount := strings.Count(logBuf.String(), "get uuid for device index 1 failed: ERROR_GPU_IS_LOST")
	if uuidErrCount < 1 || uuidErrCount > 3 {
		t.Fatalf("GetUUID ERROR_GPU_IS_LOST log count over 35s = %d, want rate-limited 1..3", uuidErrCount)
	}

	// Part B: GPU-1 recovers, then drops again where EventSet.Wait(0) returns ONLY ERROR_GPU_IS_LOST
	// without delivering any EventData XID record -> dead capacity must retire and 0 fabricated XID series may appear!
	dev1Lost = false
	now = now.Add(time.Second)
	run()
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got := len(families[gpuprom.MetricDeviceMemoryTotalBytesName].GetMetric()); got != 2 {
		t.Fatalf("recovered memory_total_bytes count = %d, want 2", got)
	}

	dev1Lost = true
	waitOnlyLost = true
	now = now.Add(time.Second)
	run()
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got := len(families[gpuprom.MetricDeviceMemoryTotalBytesName].GetMetric()); got != 1 {
		t.Fatalf("memory_total_bytes count on Wait(0)-only ERROR_GPU_IS_LOST = %d, want 1", got)
	}
	if _, ok := families[gpuprom.MetricDeviceXidErrorsTotalName]; ok {
		t.Fatal("Wait(0)-only ERROR_GPU_IS_LOST without EventData must not fabricate an XID counter series")
	}
	if !mc.xid.needsRebuild {
		t.Fatal("Wait(0)-only ERROR_GPU_IS_LOST must schedule EventSet rebuild")
	}
}

func TestConcurrentCollectStorePurgeAndHttpScrapeRace(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        10 * time.Millisecond,
		ScrapeInterval:            40 * time.Millisecond,
		DeviceMetricsPollInterval: 20 * time.Millisecond,
		CollectDeviceMetrics:      true,
	}
	gmp := newTestGpuMetricsProvider()
	reg := clientprom.NewRegistry()
	reg.MustRegister(
		gmp.DeviceCollector,
		gmp.Requests,
		gmp.Limits,
		gmp.MemoryBytes,
		gmp.MemoryTotalBytes,
		gmp.MemoryFootprint,
		gmp.SmUtil,
		gmp.MemoryUtil,
	)

	client := fake.NewClientset()
	sweepCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store, err := kube.NewStoreFromClient(sweepCtx, client, cfg, gmp)
	if err != nil {
		t.Fatalf("NewStoreFromClient error = %v", err)
	}

	const numPods = 12
	var activePidMu sync.RWMutex
	activePids := make(map[uint32]bool)

	makePod := func(idx int) (*corev1.Pod, uint32, string) {
		pid := uint32(2000 + idx)
		podUID := fmt.Sprintf("00000000-0000-0000-0000-%012d", idx)
		cid := fmt.Sprintf("%064x", idx+1)
		procDir := filepath.Join(cfg.HostProcMountPoint, strconv.FormatUint(uint64(pid), 10))
		if mkErr := os.MkdirAll(procDir, 0o755); mkErr == nil {
			cgroup := "0::/kubepods.slice/pod" + podUID + ".slice/cri-containerd-" + cid + ".scope\n"
			_ = os.WriteFile(filepath.Join(procDir, "cgroup"), []byte(cgroup), 0o600)
			_ = os.WriteFile(filepath.Join(procDir, "cmdline"), []byte("/usr/bin/python3\x00"), 0o600)
		}
		qty := resource.MustParse("1")
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID(podUID),
				Name:      fmt.Sprintf("pod-%d", idx),
				Namespace: "ml",
			},
			Spec: corev1.PodSpec{
				NodeName: cfg.NodeName,
				Containers: []corev1.Container{{
					Name: "worker",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{kube.NvidiaGpuResource: qty},
						Limits:   corev1.ResourceList{kube.NvidiaGpuResource: qty},
					},
				}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:        "worker",
					ContainerID: "containerd://" + cid,
				}},
			},
		}
		return pod, pid, cid
	}

	dev := newBaseMockDevice("GPU-STRESS-0", "NVIDIA H100 80GB HBM3")
	dev.GetComputeRunningProcessesFunc = func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
		activePidMu.RLock()
		defer activePidMu.RUnlock()
		out := make([]nvmlapi.ProcessInfo, 0, len(activePids))
		for pid := range activePids {
			out = append(out, nvmlapi.ProcessInfo{Pid: pid, UsedGpuMemory: 64 * model.MiB})
		}
		return out, nvmlapi.SUCCESS
	}
	dev.GetProcessUtilizationFunc = func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
		activePidMu.RLock()
		defer activePidMu.RUnlock()
		out := make([]nvmlapi.ProcessUtilizationSample, 0, len(activePids))
		ts := uint64(time.Now().UnixMicro())
		for pid := range activePids {
			out = append(out, nvmlapi.ProcessUtilizationSample{Pid: pid, TimeStamp: ts, SmUtil: 50, MemUtil: 25})
		}
		return out, nvmlapi.SUCCESS
	}

	mc := NewMetricsCollector(store, cfg, gmp)
	mc.systemDriverVersionFn = func() (string, nvmlapi.Return) { return testDriverVersionNVML, nvmlapi.SUCCESS }
	mc.systemCudaDriverVersionFn = func() (int, nvmlapi.Return) { return 12040, nvmlapi.SUCCESS }
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) { return nil, nvmlapi.ERROR_NOT_SUPPORTED }

	handler := promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
	stopCh := make(chan struct{})
	var wg sync.WaitGroup

	// Goroutine 1: Continuous 1-5ms NVML collection polls.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
				mc.collect(
					func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
					func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
				)
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()

	// Goroutine 2: Concurrent HTTP /metrics scrapes.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
				req := httptest.NewRequest("GET", "/metrics", nil)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != 200 {
					t.Errorf("scrape HTTP status = %d, want 200", rec.Code)
				}
				_, _ = io.Copy(io.Discard, rec.Body)
				time.Sleep(3 * time.Millisecond)
			}
		}
	}()

	// Churn pods while collector, sweeper, and scraper run concurrently.
	for i := 0; i < numPods; i++ {
		pod, pid, _ := makePod(i)
		_, _ = client.CoreV1().Pods("ml").Create(t.Context(), pod, metav1.CreateOptions{})
		activePidMu.Lock()
		activePids[pid] = true
		activePidMu.Unlock()
		time.Sleep(8 * time.Millisecond)
		activePidMu.Lock()
		delete(activePids, pid)
		activePidMu.Unlock()
		_ = client.CoreV1().Pods("ml").Delete(t.Context(), pod.Name, metav1.DeleteOptions{})
	}

	// Wait past 1.5 * ScrapeInterval (60ms + margin) so CleanupScheduler purges all deleted pods.
	time.Sleep(180 * time.Millisecond)
	close(stopCh)
	wg.Wait()
	store.Stop()

	// Verify zero zombie container gauges or counters survived purge!
	if got := len(gatherGaugeValues(t, gmp.Requests)); got != 0 {
		t.Fatalf("zombie Requests series after purge = %d, want 0", got)
	}
	if got := len(gatherGaugeValues(t, gmp.MemoryBytes)); got != 0 {
		t.Fatalf("zombie MemoryBytes series after purge = %d, want 0", got)
	}
	if got := len(gatherCounterValues(t, gmp.SmUtil)); got != 0 {
		t.Fatalf("zombie SmUtil series after purge = %d, want 0", got)
	}
}

func BenchmarkCollectEightGPUsLoaded(b *testing.B) {
	cc, err := exec.LookPath("gcc")
	if err != nil {
		b.Skip("gcc not available to compile loaded mock libnvidia-ml.so")
	}

	const mockC = `
#include <stdint.h>
#include <string.h>

typedef void *nvmlDevice_t;
typedef uint32_t nvmlReturn_t;
#define NVML_SUCCESS 0U
#define NVML_ERROR_INVALID_ARGUMENT 2U
#define NVML_ERROR_INSUFFICIENT_SIZE 7U
#define PROCS_PER_GPU 48U

typedef struct {
	uint32_t pid; uint64_t timeStamp;
	uint32_t smUtil; uint32_t memUtil; uint32_t encUtil; uint32_t decUtil;
} sample_t;
typedef struct {
	uint64_t timeStamp; uint32_t pid;
	uint32_t smUtil; uint32_t memUtil; uint32_t encUtil; uint32_t decUtil;
	uint32_t jpgUtil; uint32_t ofaUtil;
} info_v1_t;
typedef struct {
	uint32_t version; uint32_t processSamplesCount;
	uint64_t lastSeenTimeStamp; info_v1_t *procUtilArray;
} infos_v1_t;
typedef struct {
	uint32_t pid; uint64_t usedGpuMemory;
	uint32_t gpuInstanceId; uint32_t computeInstanceId;
	uint64_t usedGpuCcProtectedMemory;
} detail_v1_t;
typedef struct {
	uint32_t version; uint32_t mode;
	uint32_t numProcArrayEntries; detail_v1_t *procArray;
} detail_list_v1_t;

static int gpu_handles[8] = {0,1,2,3,4,5,6,7};

nvmlReturn_t nvmlDeviceGetHandleByUUID(const char *uuid, nvmlDevice_t *dev) {
	if (!uuid || strncmp(uuid, "GPU-LOAD-", 9) != 0) return NVML_ERROR_INVALID_ARGUMENT;
	int idx = uuid[9] - '0';
	if (idx < 0 || idx >= 8) return NVML_ERROR_INVALID_ARGUMENT;
	*dev = &gpu_handles[idx];
	return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetProcessUtilization(
	nvmlDevice_t dev, sample_t *arr, uint32_t *cnt, uint64_t since
) {
	if (!arr) { *cnt = PROCS_PER_GPU; return NVML_ERROR_INSUFFICIENT_SIZE; }
	if (*cnt < PROCS_PER_GPU) { *cnt = PROCS_PER_GPU; return NVML_ERROR_INSUFFICIENT_SIZE; }
	int g = *(int *)dev;
	uint64_t ts = since + 1000000ULL;
	for (uint32_t i = 0; i < PROCS_PER_GPU; i++) {
		arr[i].pid = (uint32_t)(10000 + g * 100 + i);
		arr[i].timeStamp = ts;
		arr[i].smUtil = 40; arr[i].memUtil = 20; arr[i].encUtil = 0; arr[i].decUtil = 0;
	}
	*cnt = PROCS_PER_GPU;
	return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetProcessesUtilizationInfo(nvmlDevice_t dev, infos_v1_t *info) {
	if (!info->procUtilArray || info->processSamplesCount < PROCS_PER_GPU) {
		info->processSamplesCount = PROCS_PER_GPU;
		return NVML_ERROR_INSUFFICIENT_SIZE;
	}
	int g = *(int *)dev;
	uint64_t ts = info->lastSeenTimeStamp + 1000000ULL;
	for (uint32_t i = 0; i < PROCS_PER_GPU; i++) {
		info->procUtilArray[i].pid = (uint32_t)(10000 + g * 100 + i);
		info->procUtilArray[i].timeStamp = ts;
		info->procUtilArray[i].ofaUtil = 5; info->procUtilArray[i].jpgUtil = 0;
	}
	info->processSamplesCount = PROCS_PER_GPU;
	return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetRunningProcessDetailList(nvmlDevice_t dev, detail_list_v1_t *pl) {
	if (pl->mode != 0) { pl->numProcArrayEntries = 0; return NVML_SUCCESS; }
	if (pl->numProcArrayEntries < PROCS_PER_GPU) {
		pl->numProcArrayEntries = PROCS_PER_GPU;
		return NVML_ERROR_INSUFFICIENT_SIZE;
	}
	int g = *(int *)dev;
	for (uint32_t i = 0; i < PROCS_PER_GPU; i++) {
		pl->procArray[i].pid = (uint32_t)(10000 + g * 100 + i);
		pl->procArray[i].usedGpuMemory = 256ULL * 1024ULL * 1024ULL;
		pl->procArray[i].usedGpuCcProtectedMemory = 0;
	}
	pl->numProcArrayEntries = PROCS_PER_GPU;
	return NVML_SUCCESS;
}
`
	soDir := b.TempDir()
	srcPath := filepath.Join(soDir, "loaded_nvml.c")
	soPath := filepath.Join(soDir, "libloaded_nvml.so")
	if wErr := os.WriteFile(srcPath, []byte(mockC), 0o600); wErr != nil {
		b.Fatal(wErr)
	}
	if out, cErr := exec.Command(cc, "-shared", "-fPIC", "-O2", "-o", soPath, srcPath).CombinedOutput(); cErr != nil {
		b.Fatalf("compile loaded mock .so: %v\n%s", cErr, string(out))
	}
	dlHandle := openSharedLibraryLocal(soPath)
	if dlHandle == nil {
		b.Fatal("dlopen failed")
	}
	defer closeSharedLibrary(dlHandle)

	const (
		numGPUs       = 8
		procsPerGPU   = 48
		numContainers = 16
		podUID        = types.UID("12345678-1234-1234-1234-123456789abc")
	)
	procRoot := b.TempDir()
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        procRoot,
		DriverPollInterval:        time.Second,
		ScrapeInterval:            20 * time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
		CollectGpmMetrics:         true,
	}

	req, lim := int64(1), int64(1)
	containers := make(map[string]*model.GpuContainer, numContainers)
	cids := make([]string, numContainers)
	for c := 0; c < numContainers; c++ {
		cid := fmt.Sprintf("%064x", c+1)
		cids[c] = cid
		containers[cid] = &model.GpuContainer{
			GpuContainerKey: &model.GpuContainerKey{PodUid: podUID, ContainerId: cid},
			NodeName:        cfg.NodeName,
			Namespace:       "ml-prod",
			PodName:         fmt.Sprintf("trainer-%d", c),
			ContainerName:   "pytorch",
			GpuRequest:      &req,
			GpuLimit:        &lim,
			DeviceLabels:    make(map[string]*model.DeviceModelFingerprint),
		}
	}

	procInfosByGPU := make([][]nvmlapi.ProcessInfo, numGPUs)
	for g := 0; g < numGPUs; g++ {
		procInfosByGPU[g] = make([]nvmlapi.ProcessInfo, procsPerGPU)
		for p := 0; p < procsPerGPU; p++ {
			pid := uint32(10000 + g*100 + p)
			procInfosByGPU[g][p] = nvmlapi.ProcessInfo{Pid: pid, UsedGpuMemory: 256 * model.MiB}
			cid := cids[(g*procsPerGPU+p)%numContainers]
			pDir := filepath.Join(procRoot, strconv.FormatUint(uint64(pid), 10))
			if err := os.MkdirAll(pDir, 0o755); err != nil {
				b.Fatal(err)
			}
			cg := "0::/kubepods.slice/pod" + string(podUID) + ".slice/cri-containerd-" + cid + ".scope\n"
			if err := os.WriteFile(filepath.Join(pDir, "cgroup"), []byte(cg), 0o600); err != nil {
				b.Fatal(err)
			}
			cmdline := []byte("/usr/bin/python3\x00train.py\x00")
			if err := os.WriteFile(filepath.Join(pDir, "cmdline"), cmdline, 0o600); err != nil {
				b.Fatal(err)
			}
		}
	}

	var simTs uint64 = 1_000_000
	devices := make([]*nvmlmock.Device, numGPUs)
	for g := 0; g < numGPUs; g++ {
		gpuIdx := g
		dev := newBaseMockDevice("GPU-LOAD-"+strconv.Itoa(g), "NVIDIA H100 80GB HBM3")
		dev.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return { return nvmlapi.SUCCESS }
		dev.GpmQueryDeviceSupportFunc = func() (nvmlapi.GpmSupport, nvmlapi.Return) {
			return nvmlapi.GpmSupport{Version: 1, IsSupportedDevice: 1}, nvmlapi.SUCCESS
		}
		dev.GpmSampleGetFunc = func(nvmlapi.GpmSample) nvmlapi.Return { return nvmlapi.SUCCESS }
		dev.GetComputeRunningProcessesFunc = func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return procInfosByGPU[gpuIdx], nvmlapi.SUCCESS
		}
		dev.GetGraphicsRunningProcessesFunc = func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_SUPPORTED
		}
		dev.GetSamplesFunc = func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
			base := simTs
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, []nvmlapi.Sample{
				{TimeStamp: base - 800_000, SampleValue: encodeUint32(85)},
				{TimeStamp: base - 600_000, SampleValue: encodeUint32(85)},
				{TimeStamp: base - 400_000, SampleValue: encodeUint32(85)},
				{TimeStamp: base - 200_000, SampleValue: encodeUint32(85)},
				{TimeStamp: base, SampleValue: encodeUint32(85)},
			}, nvmlapi.SUCCESS
		}
		devices[g] = dev
	}

	store := &kube.Store{}
	setUnexportedField(store, "mapper", process.NewMapper(cfg))
	setUnexportedField(store, "gpuContainers", map[types.UID]map[string]*model.GpuContainer{podUID: containers})
	gmp := newTestGpuMetricsProvider()
	mc := NewMetricsCollector(store, cfg, gmp)
	mc.bridge = newNvmlBridgeFromHandle(dlHandle)
	mc.systemDriverVersionFn = func() (string, nvmlapi.Return) { return testDriverVersionNVML, nvmlapi.SUCCESS }
	mc.systemCudaDriverVersionFn = func() (int, nvmlapi.Return) { return 12040, nvmlapi.SUCCESS }
	now := time.Unix(1700000000, 0).UTC()
	mc.nowFn = func() time.Time { return now }
	mc.gpmSampleAllocFn = func() (nvmlapi.GpmSample, nvmlapi.Return) {
		return &nvmlmock.GpmSample{FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS }}, nvmlapi.SUCCESS
	}
	mc.gpmMetricsGetFn = func(m *nvmlapi.GpmMetricsGetType) nvmlapi.Return {
		for i := uint32(0); i < m.NumMetrics; i++ {
			m.Metrics[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
			m.Metrics[i].Value = 70
		}
		return nvmlapi.SUCCESS
	}
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) {
		return &nvmlmock.EventSet{
			WaitFunc: func(uint32) (nvmlapi.EventData, nvmlapi.Return) {
				return nvmlapi.EventData{}, nvmlapi.ERROR_TIMEOUT
			},
			FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS },
		}, nvmlapi.SUCCESS
	}

	// Prime discovery, caches, and cursors.
	mc.collect(
		func() (int, nvmlapi.Return) { return numGPUs, nvmlapi.SUCCESS },
		func(i int) (nvmlapi.Device, nvmlapi.Return) { return devices[i], nvmlapi.SUCCESS },
	)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		now = now.Add(time.Second)
		simTs += 1_000_000
		mc.collect(
			func() (int, nvmlapi.Return) { return numGPUs, nvmlapi.SUCCESS },
			func(idx int) (nvmlapi.Device, nvmlapi.Return) { return devices[idx], nvmlapi.SUCCESS },
		)
	}
	b.StopTimer()
	mc.cleanup()
}

func TestTransientGpmSupportAndXidEventSetErrorsRecoverCleanly(t *testing.T) {
	t.Run("transient_gpm_query_error_retries_and_recovers", testTransientGpmSupportErrorRecovers)
	t.Run("xid_register_not_supported_memoized_and_unknown_frees_set", testXidRegisterErrorHandling)
	t.Run("xid_wait_unknown_logs_and_rebuilds_event_set", testXidWaitUnknownRebuildsEventSet)
}

func testTransientGpmSupportErrorRecovers(t *testing.T) {
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: time.Second,
		CollectDeviceMetrics:      true,
		CollectGpmMetrics:         true,
	}
	dev := newBaseMockDevice("GPU-GPM-RETRY", "NVIDIA H100")
	supportCalls := 0
	dev.GpmQueryDeviceSupportFunc = func() (nvmlapi.GpmSupport, nvmlapi.Return) {
		supportCalls++
		if supportCalls <= 2 {
			return nvmlapi.GpmSupport{}, nvmlapi.ERROR_UNKNOWN
		}
		return nvmlapi.GpmSupport{IsSupportedDevice: 1}, nvmlapi.SUCCESS
	}
	dev.GpmSampleGetFunc = func(nvmlapi.GpmSample) nvmlapi.Return { return nvmlapi.SUCCESS }

	mc, gmp := newDeviceTestCollector(cfg)
	now := time.Unix(1700000000, 0).UTC()
	mc.nowFn = func() time.Time { return now }
	mc.gpmSampleAllocFn = func() (nvmlapi.GpmSample, nvmlapi.Return) {
		return &nvmlmock.GpmSample{FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS }}, nvmlapi.SUCCESS
	}
	mc.gpmMetricsGetFn = func(m *nvmlapi.GpmMetricsGetType) nvmlapi.Return {
		for i := uint32(0); i < m.NumMetrics; i++ {
			m.Metrics[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
			m.Metrics[i].Value = 50
		}
		return nvmlapi.SUCCESS
	}

	for i := 0; i < 5; i++ {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
		now = now.Add(time.Second)
	}
	if supportCalls != 3 {
		t.Fatalf("GpmQueryDeviceSupport calls = %d, want 3 (2 transient retries + 1 success)", supportCalls)
	}
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceTensorActiveName); !ok || got <= 0 {
		t.Fatalf("GPM tensor_active after transient support recovery = %v (ok=%v), want > 0", got, ok)
	}
}

func testXidRegisterErrorHandling(t *testing.T) {
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
	}
	devUnsupported := newBaseMockDevice("GPU-XID-UNSUP", "NVIDIA T4")
	unsupRegCalls := 0
	devUnsupported.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return {
		unsupRegCalls++
		return nvmlapi.ERROR_NOT_SUPPORTED
	}

	devFlaky := newBaseMockDevice("GPU-XID-FLAKY", "NVIDIA H100")
	flakyRegCalls := 0
	devFlaky.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return {
		flakyRegCalls++
		if flakyRegCalls == 1 {
			return nvmlapi.ERROR_UNKNOWN
		}
		return nvmlapi.SUCCESS
	}

	mc, gmp := newDeviceTestCollector(cfg)
	setCreates, setFrees, waitOnFreedSet := 0, 0, 0
	emitXid := false
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) {
		setCreates++
		freed := false
		return &nvmlmock.EventSet{
			FreeFunc: func() nvmlapi.Return {
				freed = true
				setFrees++
				return nvmlapi.SUCCESS
			},
			WaitFunc: func(uint32) (nvmlapi.EventData, nvmlapi.Return) {
				if freed {
					waitOnFreedSet++
				}
				if emitXid {
					emitXid = false
					return nvmlapi.EventData{
						Device:    devFlaky,
						EventType: nvmlapi.EventTypeXidCriticalError,
						EventData: 48,
					}, nvmlapi.SUCCESS
				}
				return nvmlapi.EventData{}, nvmlapi.ERROR_TIMEOUT
			},
		}, nvmlapi.SUCCESS
	}

	devs := []nvmlapi.Device{devUnsupported, devFlaky}
	for i := 0; i < 10; i++ {
		if i == 2 {
			emitXid = true
		}
		mc.collect(
			func() (int, nvmlapi.Return) { return len(devs), nvmlapi.SUCCESS },
			func(idx int) (nvmlapi.Device, nvmlapi.Return) { return devs[idx], nvmlapi.SUCCESS },
		)
	}
	if unsupRegCalls != 1 {
		t.Fatalf("RegisterEvents calls on ERROR_NOT_SUPPORTED device = %d, want 1 (memoized)", unsupRegCalls)
	}
	if setFrees != 1 || setCreates != 2 || waitOnFreedSet != 0 {
		t.Fatalf("after RegisterEvents ERROR_UNKNOWN: creates=%d frees=%d waitOnFreed=%d, want 2/1/0",
			setCreates, setFrees, waitOnFreedSet)
	}
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceXidErrorsTotalName); !ok || got != 1 {
		t.Fatalf("XID counter after EventSet rebuild = %v (ok=%v), want 1", got, ok)
	}
}

func testXidWaitUnknownRebuildsEventSet(t *testing.T) {
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
	}
	dev := newBaseMockDevice("GPU-XID-WAIT", "NVIDIA H100")
	dev.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return { return nvmlapi.SUCCESS }

	mc, gmp := newDeviceTestCollector(cfg)
	setIdx := 0
	emitted := false
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) {
		setIdx++
		myIdx := setIdx
		return &nvmlmock.EventSet{
			FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS },
			WaitFunc: func(uint32) (nvmlapi.EventData, nvmlapi.Return) {
				if myIdx == 1 {
					return nvmlapi.EventData{}, nvmlapi.ERROR_UNKNOWN
				}
				if !emitted {
					emitted = true
					return nvmlapi.EventData{
						Device:    dev,
						EventType: nvmlapi.EventTypeXidCriticalError,
						EventData: 79,
					}, nvmlapi.SUCCESS
				}
				return nvmlapi.EventData{}, nvmlapi.ERROR_TIMEOUT
			},
		}, nvmlapi.SUCCESS
	}

	for i := 0; i < 3; i++ {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
	}
	if setIdx != 2 {
		t.Fatalf("EventSet creations after Wait ERROR_UNKNOWN = %d, want 2", setIdx)
	}
	if !strings.Contains(logBuf.String(), "xid event set reported ERROR_UNKNOWN during wait") {
		t.Fatalf("expected rate-limited rebuild log for Wait ERROR_UNKNOWN, got:\n%s", logBuf.String())
	}
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceXidErrorsTotalName); !ok || got != 1 {
		t.Fatalf("XID counter on rebuilt EventSet = %v (ok=%v), want 1", got, ok)
	}
}

func TestXidRebuildBackoffDoesNotLivelockWhenFirstRebuildAlsoFails(t *testing.T) {
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: 5 * time.Second, // slowPollTicks() == 5 (> 1)
		CollectDeviceMetrics:      true,
	}
	dev := newBaseMockDevice("GPU-XID-BACKOFF", "NVIDIA H100")
	dev.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return { return nvmlapi.SUCCESS }

	mc, gmp := newDeviceTestCollector(cfg)
	setIdx := 0
	waitCallsBySet := make(map[int]int)
	delivered := false
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) {
		setIdx++
		myIdx := setIdx
		return &nvmlmock.EventSet{
			FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS },
			WaitFunc: func(uint32) (nvmlapi.EventData, nvmlapi.Return) {
				waitCallsBySet[myIdx]++
				// Both initial set (#1) and first rebuilt set (#2) fail in Wait(0).
				// Set #3 succeeds once the slow-tier backoff deadline elapses at tick 1 + 5 = 6.
				if myIdx <= 2 {
					return nvmlapi.EventData{}, nvmlapi.ERROR_GPU_IS_LOST
				}
				if !delivered {
					delivered = true
					return nvmlapi.EventData{
						Device:    dev,
						EventType: nvmlapi.EventTypeXidCriticalError,
						EventData: 48,
					}, nvmlapi.SUCCESS
				}
				return nvmlapi.EventData{}, nvmlapi.ERROR_TIMEOUT
			},
		}, nvmlapi.SUCCESS
	}

	for tick := 0; tick < 8; tick++ {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
	}

	if waitCallsBySet[2] != 1 {
		t.Fatalf("Wait calls on failed EventSet #2 during pending rebuild = %d, want 1 (no backoff livelock)",
			waitCallsBySet[2])
	}
	if setIdx != 3 {
		t.Fatalf("EventSet creations over 8 ticks = %d, want 3 (initial + 1st fail + recovered 3rd)", setIdx)
	}
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceXidErrorsTotalName); !ok || got != 1 {
		t.Fatalf("XID counter after backoff rebuild recovery = %v (ok=%v), want 1", got, ok)
	}
}
