// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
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
	"k8s.io/apimachinery/pkg/types"
)

type fakeNvmlBridge struct {
	getProcUtilFn            func(uuid string, lastSeenTs uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return)
	getExtUtilFn             func(uuid string, lastSeenTs uint64) ([]nvmlapi.ProcessUtilizationInfo_v1, nvmlapi.Return)
	getDetailFn              func(uuid string, mode uint32) ([]nvmlapi.ProcessDetail_v1, nvmlapi.Return)
	getConfComputeStateFn    func() (nvmlapi.ConfComputeSystemState, nvmlapi.Return)
	getConfComputeSettingsFn func() (nvmlapi.SystemConfComputeSettings, nvmlapi.Return)
	resetCalls               int
	onReset                  func()
}

func (f *fakeNvmlBridge) GetProcessUtilization(
	uuid string,
	lastSeenTs uint64,
) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
	if f.getProcUtilFn == nil {
		return nil, nvmlapi.ERROR_FUNCTION_NOT_FOUND
	}
	return f.getProcUtilFn(uuid, lastSeenTs)
}

func (f *fakeNvmlBridge) GetProcessesUtilizationInfo(
	uuid string,
	lastSeenTs uint64,
) ([]nvmlapi.ProcessUtilizationInfo_v1, nvmlapi.Return) {
	if f.getExtUtilFn == nil {
		return nil, nvmlapi.ERROR_FUNCTION_NOT_FOUND
	}
	return f.getExtUtilFn(uuid, lastSeenTs)
}

func (f *fakeNvmlBridge) GetRunningProcessDetailList(
	uuid string,
	mode uint32,
) ([]nvmlapi.ProcessDetail_v1, nvmlapi.Return) {
	if f.getDetailFn == nil {
		return nil, nvmlapi.ERROR_FUNCTION_NOT_FOUND
	}
	return f.getDetailFn(uuid, mode)
}

func (f *fakeNvmlBridge) GetSystemConfComputeState() (nvmlapi.ConfComputeSystemState, nvmlapi.Return) {
	if f.getConfComputeStateFn == nil {
		return nvmlapi.ConfComputeSystemState{}, nvmlapi.ERROR_FUNCTION_NOT_FOUND
	}
	return f.getConfComputeStateFn()
}

func (f *fakeNvmlBridge) GetSystemConfComputeSettings() (nvmlapi.SystemConfComputeSettings, nvmlapi.Return) {
	if f.getConfComputeSettingsFn == nil {
		return nvmlapi.SystemConfComputeSettings{}, nvmlapi.ERROR_FUNCTION_NOT_FOUND
	}
	return f.getConfComputeSettingsFn()
}

func (f *fakeNvmlBridge) InvalidateHandle(string) {}

func (f *fakeNvmlBridge) Reset() {
	f.resetCalls++
	if f.onReset != nil {
		f.onReset()
	}
}

func gatherCounterSeriesByContainer(t *testing.T, vec *clientprom.CounterVec) map[string]float64 {
	t.Helper()
	reg := clientprom.NewRegistry()
	reg.MustRegister(vec)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]float64)
	for _, fam := range families {
		for _, m := range fam.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == gpuprom.LabelContainerId {
					out[lp.GetValue()] = m.GetCounter().GetValue()
				}
			}
		}
	}
	return out
}

func newMultiContainerUtilTest(
	t *testing.T,
	pidToContainer map[int]string,
	device *nvmlmock.Device,
) (*MetricsCollector, *gpuprom.GpuMetricsProvider, map[string][]string) {
	t.Helper()
	const (
		podUID = "abcdef01-2345-6789-abcd-ef0123456789"
		uuid   = "GPU-UTIL-1"
	)
	cfg := &config.Config{
		NodeName:                   testNodeNameNVML,
		HostProcMountPoint:         t.TempDir(),
		DriverPollInterval:         time.Second,
		DeviceMetricsPollInterval:  5 * time.Second,
		CollectDeviceMetrics:       false,
		ReportZeroMediaUtilization: true,
	}
	req := int64(1)
	lim := int64(1)
	containers := make(map[string]*model.GpuContainer)
	for pid, cid := range pidToContainer {
		procDir := filepath.Join(cfg.HostProcMountPoint, strconv.Itoa(pid))
		if err := os.Mkdir(procDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cgroup := "0::/kubepods.slice/pod" + podUID + ".slice/cri-containerd-" + cid + ".scope\n"
		if err := os.WriteFile(filepath.Join(procDir, "cgroup"), []byte(cgroup), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, exists := containers[cid]; !exists {
			containers[cid] = &model.GpuContainer{
				GpuContainerKey: &model.GpuContainerKey{PodUid: podUID, ContainerId: cid},
				NodeName:        cfg.NodeName,
				Namespace:       testNamespaceNVML,
				PodName:         testPodNameNVML,
				ContainerName:   cid[:8],
				GpuRequest:      &req,
				GpuLimit:        &lim,
				DeviceLabels:    make(map[string]*model.DeviceModelFingerprint),
			}
		}
	}

	modelName := testModelNameNVML
	if device.GetNameFunc != nil {
		if name, ret := device.GetNameFunc(); ret == nvmlapi.SUCCESS && name != "" {
			modelName = name
		}
	} else {
		device.GetNameFunc = func() (string, nvmlapi.Return) {
			return modelName, nvmlapi.SUCCESS
		}
	}
	info := &model.DeviceInfo{
		Uuid:        uuid,
		ModelName:   modelName,
		TotalMemory: 80 * 1024 * model.MiB,
	}
	device.GetUUIDFunc = func() (string, nvmlapi.Return) { return uuid, nvmlapi.SUCCESS }
	if device.GetAccountingModeFunc == nil {
		device.GetAccountingModeFunc = func() (nvmlapi.EnableState, nvmlapi.Return) {
			return nvmlapi.FEATURE_DISABLED, nvmlapi.SUCCESS
		}
	}
	if device.GetMemoryInfo_v2Func == nil {
		device.GetMemoryInfo_v2Func = func() (nvmlapi.Memory_v2, nvmlapi.Return) {
			return nvmlapi.Memory_v2{Total: info.TotalMemory}, nvmlapi.SUCCESS
		}
	}
	if device.GetMigModeFunc == nil {
		device.GetMigModeFunc = func() (int, int, nvmlapi.Return) {
			return nvmlapi.DEVICE_MIG_DISABLE, nvmlapi.DEVICE_MIG_DISABLE, nvmlapi.ERROR_NOT_SUPPORTED
		}
	}
	if device.GetComputeRunningProcessesFunc == nil {
		device.GetComputeRunningProcessesFunc = func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.SUCCESS
		}
	}
	if device.GetGraphicsRunningProcessesFunc == nil {
		device.GetGraphicsRunningProcessesFunc = func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.SUCCESS
		}
	}
	if device.GetMPSComputeRunningProcessesFunc == nil {
		device.GetMPSComputeRunningProcessesFunc = func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_SUPPORTED
		}
	}
	if device.GetRunningProcessDetailListFunc == nil {
		device.GetRunningProcessDetailListFunc = func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
			return nvmlapi.ProcessDetailList{}, nvmlapi.ERROR_NOT_SUPPORTED
		}
	}
	if device.GetProcessesUtilizationInfoFunc == nil {
		device.GetProcessesUtilizationInfoFunc = func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
			return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_SUPPORTED
		}
	}

	store := &kube.Store{}
	setUnexportedField(store, "mapper", process.NewMapper(cfg))
	setUnexportedField(store, "gpuContainers", map[types.UID]map[string]*model.GpuContainer{
		podUID: containers,
	})
	gmp := newTestGpuMetricsProvider()
	mc := NewMetricsCollector(store, cfg, gmp)

	labelsByContainer := make(map[string][]string, len(containers))
	for cid := range containers {
		_, perDev, _, _, _ := store.GetMetricLabelsAndValues(
			&model.GpuContainerKey{PodUid: podUID, ContainerId: cid},
			info,
		)
		labelsByContainer[cid] = perDev
	}
	return mc, gmp, labelsByContainer
}

func TestPostIdleInflationPreventedByGetSamplesBracketEvenWithDeviceMetricsOff(t *testing.T) {
	const cidA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	var currentGpuSamples []nvmlapi.Sample
	var currentProcSamples []nvmlapi.ProcessUtilizationSample
	procRet := nvmlapi.ERROR_NOT_FOUND
	var seenSince []uint64

	device := &nvmlmock.Device{
		GetSamplesFunc: func(st nvmlapi.SamplingType, since uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
			if st != nvmlapi.GPU_UTILIZATION_SAMPLES {
				return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_SUPPORTED
			}
			var out []nvmlapi.Sample
			for _, s := range currentGpuSamples {
				if s.TimeStamp > since {
					out = append(out, s)
				}
			}
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, out, nvmlapi.SUCCESS
		},
		GetProcessUtilizationFunc: func(since uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			seenSince = append(seenSince, since)
			return currentProcSamples, procRet
		},
	}

	// COLLECT_DEVICE_METRICS=false MUST NOT disable GetSamples(GPU_UTILIZATION_SAMPLES) for container utilization.
	mc, gmp, labels := newMultiContainerUtilTest(t, map[int]string{101: cidA}, device)
	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
		)
	}

	// Tick 0: prime cursor at t=1.0s without injecting pre-startup ring-buffer history.
	currentGpuSamples = []nvmlapi.Sample{
		{TimeStamp: 800_000, SampleValue: encodeUint32(50)},
		{TimeStamp: 1_000_000, SampleValue: encodeUint32(50)},
	}
	currentProcSamples = []nvmlapi.ProcessUtilizationSample{
		{Pid: 101, TimeStamp: 1_000_000, SmUtil: 50},
	}
	procRet = nvmlapi.SUCCESS
	run()
	if got := mc.utilizationLastSeenByGpu["GPU-UTIL-1"]; got != 1_000_000 {
		t.Fatalf("cursor after startup prime = %d, want 1000000", got)
	}
	initialVal := counterValue(t, gmp.SmUtil.WithLabelValues(labels[cidA]...))
	if initialVal != 0 {
		t.Fatalf("initial primed SmUtil = %v, want 0", initialVal)
	}

	// Simulate 120s idle period where GetProcessUtilization returns NOT_FOUND,
	// while GetSamples advances the cursor at t=120.0s.
	procRet = nvmlapi.ERROR_NOT_FOUND
	currentProcSamples = nil
	currentGpuSamples = []nvmlapi.Sample{
		{TimeStamp: 119_800_000, SampleValue: encodeUint32(0)},
		{TimeStamp: 120_000_000, SampleValue: encodeUint32(0)},
	}
	run()
	if got := mc.utilizationLastSeenByGpu["GPU-UTIL-1"]; got != 120_000_000 {
		t.Fatalf("cursor after idle NOT_FOUND = %d, want 120000000", got)
	}

	// Tick 2: 1s burst from 120.0s to 121.0s (50% SM).
	// Without GetSamples advancement, weight would have been 120s (inflated to +6000);
	// with GetSamples bracket, weight is exactly 1.0s (+50).
	procRet = nvmlapi.SUCCESS
	currentGpuSamples = []nvmlapi.Sample{
		{TimeStamp: 120_200_000, SampleValue: encodeUint32(50)},
		{TimeStamp: 120_400_000, SampleValue: encodeUint32(50)},
		{TimeStamp: 120_600_000, SampleValue: encodeUint32(50)},
		{TimeStamp: 120_800_000, SampleValue: encodeUint32(50)},
		{TimeStamp: 121_000_000, SampleValue: encodeUint32(50)},
	}
	currentProcSamples = []nvmlapi.ProcessUtilizationSample{
		{Pid: 101, TimeStamp: 121_000_000, SmUtil: 50},
	}
	run()
	delta := counterValue(t, gmp.SmUtil.WithLabelValues(labels[cidA]...)) - initialVal
	if math.Abs(delta-50.0) > 1e-6 {
		t.Fatalf("post-idle burst SmUtil delta = %v, want 50.0 (not inflated by 120s idle)", delta)
	}
	if len(seenSince) < 3 || seenSince[2] != 120_000_000 {
		t.Fatalf("expected post-idle GetProcessUtilization since = 120000000, got %v", seenSince)
	}
}

func TestFullSliceBracketRetryAndNoAdvanceOnPersistentRace(t *testing.T) {
	const cidA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	sampleCall := 0
	raceForever := false
	device := &nvmlmock.Device{
		GetSamplesFunc: func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
			sampleCall++
			if raceForever {
				// Every call returns a different slice -> bracket never stabilizes.
				return nvmlapi.VALUE_TYPE_UNSIGNED_INT, []nvmlapi.Sample{
					{TimeStamp: uint64(5_000_000 + sampleCall*200_000), SampleValue: encodeUint32(10)},
				}, nvmlapi.SUCCESS
			}
			// Call 1 (before) sees [2.0s]; Call 2 (after) sees [2.0s, 2.2s] -> mismatch -> retry!
			// Call 3 (retry before) and Call 4 (retry after) both see [2.0s, 2.2s] -> stable!
			if sampleCall == 1 {
				return nvmlapi.VALUE_TYPE_UNSIGNED_INT, []nvmlapi.Sample{
					{TimeStamp: 2_000_000, SampleValue: encodeUint32(50)},
				}, nvmlapi.SUCCESS
			}
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, []nvmlapi.Sample{
				{TimeStamp: 2_000_000, SampleValue: encodeUint32(50)},
				{TimeStamp: 2_200_000, SampleValue: encodeUint32(50)},
			}, nvmlapi.SUCCESS
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_FOUND
		},
	}

	mc, _, _ := newMultiContainerUtilTest(t, map[int]string{101: cidA}, device)
	mc.utilizationLastSeenByGpu["GPU-UTIL-1"] = 1_800_000

	// First collect: initial bracket races, immediate retry succeeds and advances cursor to 2_200_000.
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
	)
	if got := mc.utilizationLastSeenByGpu["GPU-UTIL-1"]; got != 2_200_000 {
		t.Fatalf("cursor after successful retry = %d, want 2200000", got)
	}
	if got := len(device.GetProcessUtilizationCalls()); got != 2 {
		t.Fatalf("GetProcessUtilization calls on 1 retry = %d, want 2", got)
	}

	// Second collect: persistent race -> cursor MUST remain unchanged at 2_200_000.
	raceForever = true
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
	)
	if got := mc.utilizationLastSeenByGpu["GPU-UTIL-1"]; got != 2_200_000 {
		t.Fatalf("cursor after persistent race = %d, want unchanged 2200000", got)
	}
}

func TestMultiPidFullWindowWeightingAndSentinelRejection(t *testing.T) {
	const (
		cidA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		cidB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	device := &nvmlmock.Device{
		GetSamplesFunc: func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
			// Full 1.0s window from 1.0s to 2.0s (200ms ticks).
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, []nvmlapi.Sample{
				{TimeStamp: 1_200_000, SampleValue: encodeUint32(80)},
				{TimeStamp: 1_400_000, SampleValue: encodeUint32(80)},
				{TimeStamp: 1_600_000, SampleValue: encodeUint32(80)},
				{TimeStamp: 1_800_000, SampleValue: encodeUint32(80)},
				{TimeStamp: 2_000_000, SampleValue: encodeUint32(80)},
			}, nvmlapi.SUCCESS
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			// Two staggered PIDs ending at different ticks (1.4s and 2.0s), plus pid==0 and MaxUint32 sentinel.
			return []nvmlapi.ProcessUtilizationSample{
				{Pid: 0, TimeStamp: 2_000_000, SmUtil: 100},
				{Pid: 101, TimeStamp: 1_400_000, SmUtil: 40, MemUtil: math.MaxUint32, EncUtil: 101, DecUtil: 10},
				{Pid: 202, TimeStamp: 2_000_000, SmUtil: 60, MemUtil: 30},
			}, nvmlapi.SUCCESS
		},
	}

	mc, gmp, labels := newMultiContainerUtilTest(
		t,
		map[int]string{101: cidA, 202: cidB},
		device,
	)
	mc.utilizationLastSeenByGpu["GPU-UTIL-1"] = 1_000_000
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
	)

	// Both PIDs get full 1.0s window weight (40*1.0=40, 60*1.0=60), NOT chained (40*0.4 + 60*0.6)!
	smByCtr := gatherCounterSeriesByContainer(t, gmp.SmUtil)
	if math.Abs(smByCtr[cidA]-40.0) > 1e-6 {
		t.Fatalf("cidA SmUtil = %v, want 40.0 (full window)", smByCtr[cidA])
	}
	if math.Abs(smByCtr[cidB]-60.0) > 1e-6 {
		t.Fatalf("cidB SmUtil = %v, want 60.0 (full window)", smByCtr[cidB])
	}
	// Unavailable sentinels (> 100, e.g. math.MaxUint32 and 101) MUST omit the series (never invent a 0 counter!).
	memByCtr := gatherCounterSeriesByContainer(t, gmp.MemoryUtil)
	if val, exists := memByCtr[cidA]; exists {
		t.Fatalf("cidA MemoryUtil with MaxUint32 sentinel must be omitted, got series value %v", val)
	}
	if math.Abs(memByCtr[cidB]-30.0) > 1e-6 {
		t.Fatalf("cidB MemoryUtil = %v, want 30.0", memByCtr[cidB])
	}
	encByCtr := gatherCounterSeriesByContainer(t, gmp.EncUtil)
	if val, exists := encByCtr[cidA]; exists {
		t.Fatalf("cidA EncUtil with >100 sentinel must be omitted, got series value %v", val)
	}
	decByCtr := gatherCounterSeriesByContainer(t, gmp.DecUtil)
	if math.Abs(decByCtr[cidA]-10.0) > 1e-6 {
		t.Fatalf("cidA DecUtil = %v, want 10.0 (labels=%v)", decByCtr[cidA], len(labels))
	}
}

func TestExtendedUtilizationBridgeCursorAndTimestampRegression(t *testing.T) {
	const cidA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	var extSeenSince []uint64
	gpuSamples := []nvmlapi.Sample{
		{TimeStamp: 4_500_000, SampleValue: encodeUint32(10)},
		{TimeStamp: 5_000_000, SampleValue: encodeUint32(10)},
	}
	extRecords := []nvmlapi.ProcessUtilizationInfo_v1{
		{Pid: 101, TimeStamp: 5_000_000, OfaUtil: 25, JpgUtil: 15},
	}

	// Strictly enforce NVML's TimeStamp > since filtering contract (returning ERROR_NOT_FOUND when empty).
	device := &nvmlmock.Device{
		GetSamplesFunc: func(_ nvmlapi.SamplingType, since uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
			var filtered []nvmlapi.Sample
			for _, s := range gpuSamples {
				if s.TimeStamp > since {
					filtered = append(filtered, s)
				}
			}
			if len(filtered) == 0 {
				return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_FOUND
			}
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, filtered, nvmlapi.SUCCESS
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_FOUND
		},
	}

	mc, gmp, _ := newMultiContainerUtilTest(t, map[int]string{101: cidA}, device)
	mc.bridge = &fakeNvmlBridge{
		getExtUtilFn: func(_ string, since uint64) ([]nvmlapi.ProcessUtilizationInfo_v1, nvmlapi.Return) {
			extSeenSince = append(extSeenSince, since)
			var filtered []nvmlapi.ProcessUtilizationInfo_v1
			for _, rec := range extRecords {
				if rec.TimeStamp > since {
					filtered = append(filtered, rec)
				}
			}
			if len(filtered) == 0 {
				return nil, nvmlapi.ERROR_NOT_FOUND
			}
			return filtered, nvmlapi.SUCCESS
		},
	}
	mc.utilizationLastSeenByGpu["GPU-UTIL-1"] = 4_000_000
	mc.extendedUtilizationLastSeenByGpu["GPU-UTIL-1"] = 4_000_000

	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
		)
	}

	// Normal poll: window = 1.0s (4.0s -> 5.0s), Ofa += 25, Jpg += 15, cursor advances to 5_000_000.
	run()
	if got := gatherCounterSeriesByContainer(t, gmp.OfaUtil)[cidA]; math.Abs(got-25.0) > 1e-6 {
		t.Fatalf("OfaUtil = %v, want 25.0", got)
	}
	if got := gatherCounterSeriesByContainer(t, gmp.JpgUtil)[cidA]; math.Abs(got-15.0) > 1e-6 {
		t.Fatalf("JpgUtil = %v, want 15.0", got)
	}
	if len(extSeenSince) != 1 || extSeenSince[0] != 4_000_000 {
		t.Fatalf("extSeenSince = %v, want [4000000]", extSeenSince)
	}
	if got := mc.extendedUtilizationLastSeenByGpu["GPU-UTIL-1"]; got != 5_000_000 {
		t.Fatalf("ext cursor = %d, want 5000000", got)
	}

	// Driver reset / timestamp regression with strict ts > since filtering:
	// Ring buffer now holds [500_000, 1_000_000] (< 5_000_000).
	// The rate-limited since=0 regression probe fires on the N-th (slow-tier cadence) consecutive
	// ERROR_NOT_FOUND poll, re-priming the cursor to 1_000_000 WITHOUT replaying startup history!
	probeZeroCalls := 0
	origGetSamples := device.GetSamplesFunc
	device.GetSamplesFunc = func(
		st nvmlapi.SamplingType,
		since uint64,
	) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		if since == 0 {
			probeZeroCalls++
		}
		return origGetSamples(st, since)
	}
	gpuSamples = []nvmlapi.Sample{
		{TimeStamp: 500_000, SampleValue: encodeUint32(80)},
		{TimeStamp: 1_000_000, SampleValue: encodeUint32(80)},
	}
	extRecords = []nvmlapi.ProcessUtilizationInfo_v1{
		{Pid: 101, TimeStamp: 500_000, OfaUtil: 90, JpgUtil: 90},
		{Pid: 101, TimeStamp: 1_000_000, OfaUtil: 90, JpgUtil: 90},
	}
	cadence := int(mc.regressionProbeCadenceTicks())
	for i := 0; i < cadence-1; i++ {
		run()
	}
	if probeZeroCalls != 0 {
		t.Fatalf("since=0 regression probes during first %d empty polls = %d, want 0 (throttled)", cadence-1, probeZeroCalls)
	}
	run()
	if probeZeroCalls != 1 {
		t.Fatalf("since=0 regression probes on %d-th empty poll = %d, want 1", cadence, probeZeroCalls)
	}
	if got := mc.extendedUtilizationLastSeenByGpu["GPU-UTIL-1"]; got != 1_000_000 {
		t.Fatalf("ext cursor after filtered regression = %d, want 1000000", got)
	}
	if got := gatherCounterSeriesByContainer(t, gmp.OfaUtil)[cidA]; math.Abs(got-25.0) > 1e-6 {
		t.Fatalf("OfaUtil after regression re-prime = %v, want unchanged 25.0 (no history replay)", got)
	}

	// Next active ticks at 2_000_000 and 3_000_000 must accumulate normally (+25 each -> 50, then 75)!
	gpuSamples = []nvmlapi.Sample{
		{TimeStamp: 1_500_000, SampleValue: encodeUint32(25)},
		{TimeStamp: 2_000_000, SampleValue: encodeUint32(25)},
	}
	extRecords = []nvmlapi.ProcessUtilizationInfo_v1{
		{Pid: 101, TimeStamp: 2_000_000, OfaUtil: 25, JpgUtil: 15},
	}
	run()
	if got := gatherCounterSeriesByContainer(t, gmp.OfaUtil)[cidA]; math.Abs(got-50.0) > 1e-6 {
		t.Fatalf("OfaUtil on tick 2_000_000 after regression = %v, want 50.0", got)
	}

	gpuSamples = []nvmlapi.Sample{
		{TimeStamp: 2_500_000, SampleValue: encodeUint32(25)},
		{TimeStamp: 3_000_000, SampleValue: encodeUint32(25)},
	}
	extRecords = []nvmlapi.ProcessUtilizationInfo_v1{
		{Pid: 101, TimeStamp: 3_000_000, OfaUtil: 25, JpgUtil: 15},
	}
	run()
	if got := gatherCounterSeriesByContainer(t, gmp.OfaUtil)[cidA]; math.Abs(got-75.0) > 1e-6 {
		t.Fatalf("OfaUtil on tick 3_000_000 after regression = %v, want 75.0", got)
	}
}

func TestProcessUtilizationJitterSharedBracketAndMigMemoization(t *testing.T) {
	const cidA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	gpuSampleCalls := 0
	gpuSamples := []nvmlapi.Sample{
		{TimeStamp: 1_180_000, SampleValue: encodeUint32(100)},
		{TimeStamp: 1_350_000, SampleValue: encodeUint32(100)},
		{TimeStamp: 1_680_000, SampleValue: encodeUint32(100)},
		{TimeStamp: 2_000_000, SampleValue: encodeUint32(100)},
	}
	device := newBaseMockDevice("GPU-UTIL-1", "NVIDIA H100")
	device.GetSamplesFunc = func(st nvmlapi.SamplingType, _ uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		if st == nvmlapi.GPU_UTILIZATION_SAMPLES {
			gpuSampleCalls++
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, gpuSamples, nvmlapi.SUCCESS
		}
		return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_FOUND
	}
	device.GetProcessUtilizationFunc = func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
		return []nvmlapi.ProcessUtilizationSample{
			{Pid: 101, TimeStamp: 2_000_000, SmUtil: 100},
		}, nvmlapi.SUCCESS
	}

	mc, gmp, labels := newMultiContainerUtilTest(t, map[int]string{101: cidA}, device)
	mc.cfg.CollectDeviceMetrics = true
	mc.systemDriverVersionFn = func() (string, nvmlapi.Return) { return testDriverVersionNVML, nvmlapi.SUCCESS }
	mc.systemCudaDriverVersionFn = func() (int, nvmlapi.Return) { return 12040, nvmlapi.SUCCESS }
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) { return nil, nvmlapi.ERROR_NOT_SUPPORTED }
	mc.bridge = &fakeNvmlBridge{
		getExtUtilFn: func(string, uint64) ([]nvmlapi.ProcessUtilizationInfo_v1, nvmlapi.Return) {
			return []nvmlapi.ProcessUtilizationInfo_v1{
				{Pid: 101, TimeStamp: 2_000_000, OfaUtil: 50},
			}, nvmlapi.SUCCESS
		},
	}
	mc.utilizationLastSeenByGpu["GPU-UTIL-1"] = 1_000_000
	mc.extendedUtilizationLastSeenByGpu["GPU-UTIL-1"] = 1_000_000
	seededInfo := &model.DeviceInfo{
		Uuid:        "GPU-UTIL-1",
		ModelName:   testH100ModelName,
		TotalMemory: 80 * 1024 * model.MiB,
	}
	mc.devices["GPU-UTIL-1"] = seededInfo
	mc.deviceStates["GPU-UTIL-1"] = newDeviceState(seededInfo)
	mc.deviceStates["GPU-UTIL-1"].smUtil.lastSeenTs = 1_000_000
	mc.deviceStates["GPU-UTIL-1"].primed = true

	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
	)

	// Unified bracket makes ONLY 2 GetSamples(GPU_UTILIZATION_SAMPLES) calls (before + after)
	// across GetProcessUtilization, GetProcessesUtilizationInfo, AND device fast-tier SM util!
	if gpuSampleCalls != 2 {
		t.Fatalf("GPU_UTILIZATION_SAMPLES calls per tick = %d, want 2 (unified bracket)", gpuSampleCalls)
	}
	if got := counterValue(t, gmp.SmUtil.WithLabelValues(labels[cidA]...)); math.Abs(got-100.0) > 1e-6 {
		t.Fatalf("container SmUtil under [180,170,330,320]ms jitter = %v, want 100.0", got)
	}
	if got := counterValue(t, gmp.OfaUtil.WithLabelValues(labels[cidA]...)); math.Abs(got-50.0) > 1e-6 {
		t.Fatalf("container OfaUtil under jitter = %v, want 50.0", got)
	}

	// Verify MIG fast-tier memoization: after tick 0 sees ERROR_NOT_SUPPORTED, tick 1..N make 0 proc-util calls.
	migDev := newBaseMockDevice("GPU-MIG-MEMO", "NVIDIA H100 MIG")
	procUtilCalls, extUtilCalls := 0, 0
	migDev.GetSamplesFunc = func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_SUPPORTED
	}
	migDev.GetUtilizationRatesFunc = func() (nvmlapi.Utilization, nvmlapi.Return) {
		return nvmlapi.Utilization{Gpu: 10, Memory: 5}, nvmlapi.SUCCESS
	}
	migDev.GetEncoderUtilizationFunc = func() (uint32, uint32, nvmlapi.Return) {
		return 0, 0, nvmlapi.ERROR_NOT_SUPPORTED
	}
	migDev.GetDecoderUtilizationFunc = func() (uint32, uint32, nvmlapi.Return) {
		return 0, 0, nvmlapi.ERROR_NOT_SUPPORTED
	}
	migDev.GetProcessUtilizationFunc = func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
		procUtilCalls++
		return nil, nvmlapi.ERROR_NOT_SUPPORTED
	}
	migDev.GetProcessesUtilizationInfoFunc = func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
		extUtilCalls++
		return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_SUPPORTED
	}
	mcMig, _ := newDeviceTestCollector(mc.cfg)
	for i := 0; i < 4; i++ {
		mcMig.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return migDev, nvmlapi.SUCCESS },
		)
	}
	if procUtilCalls != 1 || extUtilCalls != 1 {
		t.Fatalf("MIG memoization failed: procUtilCalls=%d extUtilCalls=%d across 4 ticks, want 1 and 1",
			procUtilCalls, extUtilCalls)
	}
}

func TestProcessUtilizationExcludesMpsServerDaemonDoubleCountAndMisattribution(t *testing.T) {
	const (
		cidIntra  = "1111111111111111111111111111111111111111111111111111111111111111"
		cidServer = "2222222222222222222222222222222222222222222222222222222222222222"
	)

	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{
				{Pid: 100, UsedGpuMemory: 4096},
				{Pid: 200, UsedGpuMemory: 4096},
			}, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 101, UsedGpuMemory: 4096}}, nvmlapi.SUCCESS
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			// Driver reports BOTH nvidia-cuda-mps-server (100 & 200) and MPS client (101) at 60% SM.
			return []nvmlapi.ProcessUtilizationSample{
				{Pid: 100, TimeStamp: 2_000_000, SmUtil: 60},
				{Pid: 101, TimeStamp: 2_000_000, SmUtil: 60},
				{Pid: 200, TimeStamp: 2_000_000, SmUtil: 60},
			}, nvmlapi.SUCCESS
		},
	}

	mc, gmp := newMpsAttributionTest(t, []mpsTestProc{
		{pid: 100, containerID: cidIntra, cmdline: []byte("/usr/bin/nvidia-cuda-mps-server\x00")},
		{pid: 101, containerID: cidIntra, cmdline: []byte("/usr/bin/python3\x00worker.py\x00")},
		{pid: 200, containerID: cidServer, cmdline: []byte("/usr/bin/nvidia-cuda-mps-server\x00")},
	}, device)
	mc.utilizationLastSeenByGpu["GPU-MPS-1"] = 1_000_000
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
	)

	// cidIntra must receive 60.0 (from client 101 only, NOT 120.0 double-counted with daemon 100!),
	// and shared server cidServer must receive 0 series (never misattributed!).
	vals := gatherCounterValues(t, gmp.SmUtil)
	if len(vals) != 1 || math.Abs(vals[0]-60.0) > 1e-6 {
		t.Fatalf("SmUtil series with MPS server + client records = %v, want [60]", vals)
	}
}

func TestSharedMpsDaemonOnlyOmitsClientZeroesAndPrivateMixedKeepsBoth(t *testing.T) {
	const (
		cidServer  = "1111111111111111111111111111111111111111111111111111111111111111"
		cidClient1 = "2222222222222222222222222222222222222222222222222222222222222222"
		cidClient2 = "3333333333333333333333333333333333333333333333333333333333333333"
		cidPrivate = "4444444444444444444444444444444444444444444444444444444444444444"
	)

	// Case 1 (Must-Fix #4b): Two clients sharing an external MPS daemon where NVML only returns
	// a utilization record for the daemon PID (200). Neither client may get invented 0 counters!
	sharedDev := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 200, UsedGpuMemory: 8192}}, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{
				{Pid: 201, UsedGpuMemory: 4096},
				{Pid: 202, UsedGpuMemory: 4096},
			}, nvmlapi.SUCCESS
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return []nvmlapi.ProcessUtilizationSample{
				{Pid: 200, TimeStamp: 2_000_000, SmUtil: 70, MemUtil: 35},
			}, nvmlapi.SUCCESS
		},
	}
	mcShared, gmpShared := newMpsAttributionTest(t, []mpsTestProc{
		{pid: 200, containerID: cidServer, cmdline: []byte("/usr/bin/nvidia-cuda-mps-server\x00")},
		{pid: 201, containerID: cidClient1, cmdline: []byte("/usr/bin/python3\x00client1.py\x00")},
		{pid: 202, containerID: cidClient2, cmdline: []byte("/usr/bin/python3\x00client2.py\x00")},
	}, sharedDev)
	mcShared.utilizationLastSeenByGpu["GPU-MPS-1"] = 1_000_000
	mcShared.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return sharedDev, nvmlapi.SUCCESS },
	)

	memByCtr := gatherSeriesByContainer(t, gmpShared.MemoryBytes)
	if memByCtr[cidClient1] != 4096 || memByCtr[cidClient2] != 4096 {
		t.Fatalf("shared MPS per-client MemoryBytes = %+v, want 4096 each", memByCtr)
	}
	if smSeries := gatherCounterSeriesByContainer(t, gmpShared.SmUtil); len(smSeries) != 0 {
		t.Fatalf("shared MPS daemon-only SmUtil series = %+v, want empty (no invented [0, 0] counters)", smSeries)
	}
	if memUtilSeries := gatherCounterSeriesByContainer(t, gmpShared.MemoryUtil); len(memUtilSeries) != 0 {
		t.Fatalf("shared MPS daemon-only MemoryUtil series = %+v, want empty", memUtilSeries)
	}

	// Case 2 (Must-Fix #7): Private sole-owner container running BOTH a private MPS daemon (PID 100 at 60%,
	// serving MPS client PID 101 with no direct utilization record) AND an independent regular CUDA worker
	// (PID 102 at 10%). Both must sum to 70% (not 10%)!
	privateDev := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{
				{Pid: 100, UsedGpuMemory: 4096}, // private nvidia-cuda-mps-server
				{Pid: 102, UsedGpuMemory: 2048}, // unrelated regular CUDA worker
			}, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{
				{Pid: 101, UsedGpuMemory: 4096}, // private MPS client (no direct util record)
			}, nvmlapi.SUCCESS
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return []nvmlapi.ProcessUtilizationSample{
				{Pid: 100, TimeStamp: 2_000_000, SmUtil: 60, MemUtil: 20},
				{Pid: 102, TimeStamp: 2_000_000, SmUtil: 10, MemUtil: 5},
			}, nvmlapi.SUCCESS
		},
	}
	mcPriv, gmpPriv := newMpsAttributionTest(t, []mpsTestProc{
		{pid: 100, containerID: cidPrivate, cmdline: []byte("/usr/bin/nvidia-cuda-mps-server\x00")},
		{pid: 101, containerID: cidPrivate, cmdline: []byte("/usr/bin/python3\x00mps_client.py\x00")},
		{pid: 102, containerID: cidPrivate, cmdline: []byte("/usr/bin/python3\x00regular_worker.py\x00")},
	}, privateDev)
	mcPriv.utilizationLastSeenByGpu["GPU-MPS-1"] = 1_000_000
	mcPriv.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return privateDev, nvmlapi.SUCCESS },
	)

	privSm := gatherCounterSeriesByContainer(t, gmpPriv.SmUtil)
	if math.Abs(privSm[cidPrivate]-70.0) > 1e-6 {
		t.Fatalf("private MPS daemon (60%%) + regular worker (10%%) SmUtil = %v, want 70.0", privSm[cidPrivate])
	}
	privMem := gatherCounterSeriesByContainer(t, gmpPriv.MemoryUtil)
	if math.Abs(privMem[cidPrivate]-25.0) > 1e-6 {
		t.Fatalf("private MPS daemon (20%%) + regular worker (5%%) MemoryUtil = %v, want 25.0", privMem[cidPrivate])
	}
}

func TestMigOnToOffRestoresContainerUtilizationWithDeviceMetricsDisabled(t *testing.T) {
	for _, startMigEnabled := range []bool{true, false} {
		name := "start_mig_on_then_off"
		if !startMigEnabled {
			name = "mig_off_to_on_to_off"
		}
		t.Run(name, func(t *testing.T) {
			const cidA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
			migEnabled := startMigEnabled
			procUtilCalls := 0
			simTs := uint64(1_000_000)

			device := &nvmlmock.Device{
				GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
					return []nvmlapi.ProcessInfo{{Pid: 101, UsedGpuMemory: 1024}}, nvmlapi.SUCCESS
				},
				GetMigModeFunc: func() (int, int, nvmlapi.Return) {
					if migEnabled {
						return nvmlapi.DEVICE_MIG_ENABLE, nvmlapi.DEVICE_MIG_ENABLE, nvmlapi.SUCCESS
					}
					return nvmlapi.DEVICE_MIG_DISABLE, nvmlapi.DEVICE_MIG_DISABLE, nvmlapi.SUCCESS
				},
				GetSamplesFunc: func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
					return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_SUPPORTED
				},
				GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
					procUtilCalls++
					if migEnabled {
						return nil, nvmlapi.ERROR_NOT_SUPPORTED
					}
					return []nvmlapi.ProcessUtilizationSample{
						{Pid: 101, TimeStamp: simTs, SmUtil: 50, MemUtil: 25},
					}, nvmlapi.SUCCESS
				},
			}

			mc, gmp, _ := newMultiContainerUtilTest(t, map[int]string{101: cidA}, device)
			mc.cfg.CollectDeviceMetrics = false

			run := func(ticks int) {
				for i := 0; i < ticks; i++ {
					simTs += 1_000_000
					mc.collect(
						func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
						func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
					)
				}
			}

			var baselineSm float64
			if !startMigEnabled {
				run(3)
				baselineSm = gatherCounterSeriesByContainer(t, gmp.SmUtil)[cidA]
				if baselineSm <= 0 {
					t.Fatalf("pre-MIG container SmUtil = %v, want > 0", baselineSm)
				}
				migEnabled = true
			}

			// Run 10 ticks with MIG enabled: procUtilUnsupported is memoized after the first MIG poll.
			run(10)
			callsWhileMigOn := procUtilCalls
			run(5)
			if procUtilCalls != callsWhileMigOn {
				t.Fatalf("GetProcessUtilization calls while MIG remains enabled = %d, want %d", procUtilCalls, callsWhileMigOn)
			}

			// Turn MIG off with COLLECT_DEVICE_METRICS=false: slow-tier MIG check MUST invalidate
			// procUtilUnsupported and restore container utilization within one slow-tier cycle!
			migEnabled = false
			run(6)
			if procUtilCalls <= callsWhileMigOn {
				t.Fatalf("GetProcessUtilization was never called after MIG turned off with COLLECT_DEVICE_METRICS=false")
			}
			gotSm := gatherCounterSeriesByContainer(t, gmp.SmUtil)[cidA]
			if gotSm <= baselineSm {
				t.Fatalf("post-MIG container SmUtil = %v, want > %v", gotSm, baselineSm)
			}
		})
	}
}
