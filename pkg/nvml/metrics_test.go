// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"
	"unsafe"

	nvmlapi "github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/densify-dev/gpu-process-exporter/pkg/config"
	"github.com/densify-dev/gpu-process-exporter/pkg/kube"
	"github.com/densify-dev/gpu-process-exporter/pkg/model"
	"github.com/densify-dev/gpu-process-exporter/pkg/process"
	gpuprom "github.com/densify-dev/gpu-process-exporter/pkg/prometheus"
	clientprom "github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"k8s.io/apimachinery/pkg/types"
)

const (
	testNodeNameNVML      = "node-a"
	testNamespaceNVML     = "ns-a"
	testPodNameNVML       = "pod-a"
	testContainerNameNVML = "ctr-a"
	testContainerIDNVML   = "container-id-a"
	testModelNameNVML     = "model-a"
	testHelpNVML          = "test metric"
)

func TestDeduplicateProcessUtilizationInfo(t *testing.T) {
	samples := []nvmlapi.ProcessUtilizationInfo_v1{
		{Pid: 0, TimeStamp: 250, SmUtil: 99},
		{Pid: 20, TimeStamp: 200, SmUtil: 1},
		{Pid: 20, TimeStamp: 240, SmUtil: 2},
		{Pid: 21, TimeStamp: 230, SmUtil: 3},
		{Pid: 22, TimeStamp: 180, SmUtil: 4},
		{Pid: 20, TimeStamp: 240, SmUtil: 5},
	}
	testDeduplicateProcessUtilization(t, samples)
}

func TestDeduplicateProcessUtilizationSamples(t *testing.T) {
	samples := []nvmlapi.ProcessUtilizationSample{
		{Pid: 0, TimeStamp: 250, SmUtil: 99},
		{Pid: 20, TimeStamp: 200, SmUtil: 1},
		{Pid: 20, TimeStamp: 240, SmUtil: 2},
		{Pid: 21, TimeStamp: 230, SmUtil: 3},
		{Pid: 22, TimeStamp: 180, SmUtil: 4},
		{Pid: 20, TimeStamp: 240, SmUtil: 5},
	}
	testDeduplicateProcessUtilization(t, samples)
}

func testDeduplicateProcessUtilization[U Utilization](t *testing.T, us []U) {
	byPid, maxSeenTs, regressed := deduplicateProcessUtilizations(us, 200)
	if regressed {
		t.Fatalf("unexpected timestamp regression")
	}
	if maxSeenTs != 240 {
		t.Fatalf("maxSeenTs = %d, want 240", maxSeenTs)
	}
	if len(byPid) != 2 {
		t.Fatalf("len(byPid) = %d, want 2", len(byPid))
	}
	if _, ok := byPid[0]; ok {
		t.Fatalf("pid 0 should have been filtered")
	}
	if got := getSmUtil(byPid[21]); got != 3 {
		t.Fatalf("pid 21 SmUtil = %d, want 3", got)
	}
	if got := getSmUtil(byPid[20]); got != 5 {
		t.Fatalf("pid 20 duplicate timestamp SmUtil = %d, want 5", got)
	}
	if _, ok := byPid[22]; ok {
		t.Fatalf("pid 22 should have been filtered as stale")
	}
}

func getSmUtil[U Utilization](u U) (smUtil uint32) {
	switch ut := any(u).(type) {
	case nvmlapi.ProcessUtilizationSample:
		smUtil = ut.SmUtil
	case nvmlapi.ProcessUtilizationInfo_v1:
		smUtil = ut.SmUtil
	}
	return
}

func TestBoundedFallbackWindowSeconds(t *testing.T) {
	mc := &MetricsCollector{defaultUtilSampleInterval: 2.5}

	if got := mc.boundedFallbackWindowSeconds(0, 40, false); got != 2.5 {
		t.Fatalf("first sample window = %v, want 2.5", got)
	}
	if got := mc.boundedFallbackWindowSeconds(1_000_000, 3_500_000, false); got != 2.5 {
		t.Fatalf("delta window = %v, want 2.5", got)
	}
	if got := mc.boundedFallbackWindowSeconds(1_000_000, 121_000_000, true); got != 2.5 {
		t.Fatalf("post-idle fallback window = %v, want 2.5", got)
	}
	if got := mc.boundedFallbackWindowSeconds(1_000_000, 121_000_000, false); got != defaultDriverBufferHorizonSec {
		t.Fatalf("long gap capped window = %v, want %v", got, defaultDriverBufferHorizonSec)
	}
}

func TestEnrichGpuMetricsSkipsWhenAccountingDisabled(t *testing.T) {
	gpuMetrics := &model.GpuContainerMetrics{}
	device := &nvmlmock.Device{}

	(&MetricsCollector{}).enrichGpuMetrics(
		gpuMetrics,
		&model.DeviceInfo{AccountingEnabled: false},
		device,
		7,
		make(map[uint32]nvmlapi.AccountingStats),
		make(map[uint32]bool),
	)

	if got := len(device.GetAccountingStatsCalls()); got != 0 {
		t.Fatalf("GetAccountingStats call count = %d, want 0", got)
	}
	if gpuMetrics.AccountingSampled || gpuMetrics.AccountingGpuUtil != 0 {
		t.Fatalf("unexpected accounting metrics when disabled: %+v", gpuMetrics)
	}
}

func TestEnrichGpuMetricsCachesAccountingStats(t *testing.T) {
	device := &nvmlmock.Device{
		GetAccountingStatsFunc: func(pid uint32) (nvmlapi.AccountingStats, nvmlapi.Return) {
			return nvmlapi.AccountingStats{
				GpuUtilization:    10,
				MemoryUtilization: 20,
				MaxMemoryUsage:    30,
				Time:              40,
				StartTime:         50,
				IsRunning:         1,
			}, nvmlapi.SUCCESS
		},
	}
	gpuMetrics := &model.GpuContainerMetrics{}
	accountingStatsMap := make(map[uint32]nvmlapi.AccountingStats)
	accountingStatsKnown := make(map[uint32]bool)
	mc := &MetricsCollector{}

	mc.enrichGpuMetrics(
		gpuMetrics,
		&model.DeviceInfo{AccountingEnabled: true},
		device,
		11,
		accountingStatsMap,
		accountingStatsKnown,
	)
	mc.enrichGpuMetrics(
		gpuMetrics,
		&model.DeviceInfo{AccountingEnabled: true},
		device,
		11,
		accountingStatsMap,
		accountingStatsKnown,
	)

	if got := len(device.GetAccountingStatsCalls()); got != 1 {
		t.Fatalf("GetAccountingStats call count = %d, want 1", got)
	}
	if gpuMetrics.AccountingGpuUtil != 10 || gpuMetrics.AccountingMemUtil != 20 {
		t.Fatalf("unexpected accounting util values: %+v", gpuMetrics)
	}
	if gpuMetrics.AccountingMaxMemoryBytes != 30 ||
		gpuMetrics.AccountingTimeUs != 40 ||
		gpuMetrics.AccountingStartTimeUs != 50 ||
		gpuMetrics.AccountingIsRunning != 1 {
		t.Fatalf("unexpected accounting stats: %+v", gpuMetrics)
	}
}

func TestGetProcessDetailScanFallback(t *testing.T) {
	details := []nvmlapi.ProcessDetail_v1{
		{Pid: 21, UsedGpuCcProtectedMemory: 128},
		{Pid: 22, UsedGpuCcProtectedMemory: 256},
	}
	device := &nvmlmock.Device{
		GetRunningProcessDetailListFunc: func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
			return nvmlapi.ProcessDetailList{
				NumProcArrayEntries: uint32(len(details)),
				ProcArray:           &details[0],
			}, nvmlapi.SUCCESS
		},
	}

	got := (&MetricsCollector{}).scanProtectedProcessMemory("gpu-a", device)

	if !got.complete || len(got.nonMpsByPid) != 2 {
		t.Fatalf("unexpected process detail scan: %+v", got)
	}
	if got.nonMpsByPid[21] != 128 || got.nonMpsByPid[22] != 256 {
		t.Fatalf("unexpected process detail map: %+v", got.nonMpsByPid)
	}
}

func TestGetRunningProcessMemoryIncludesGraphicsOnlyProcesses(t *testing.T) {
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{
				{Pid: 31, UsedGpuMemory: 128},
			}, nvmlapi.SUCCESS
		},
		GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{
				{Pid: 32, UsedGpuMemory: 256},
			}, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}

	scan := scanRunningProcessMemory(device)
	if !scan.complete {
		t.Fatal("successful process lists should be complete")
	}

	if len(scan.nonMpsByPid) != 2 {
		t.Fatalf("len(nonMpsByPid) = %d, want 2: %+v", len(scan.nonMpsByPid), scan.nonMpsByPid)
	}
	if scan.nonMpsByPid[31] != 128 {
		t.Fatalf("compute process memory = %d, want 128", scan.nonMpsByPid[31])
	}
	if scan.nonMpsByPid[32] != 256 {
		t.Fatalf("graphics process memory = %d, want 256", scan.nonMpsByPid[32])
	}
}

func TestGetRunningProcessMemoryDeduplicatesComputeAndGraphicsProcesses(t *testing.T) {
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{
				{Pid: 41, UsedGpuMemory: 128},
				{Pid: 42, UsedGpuMemory: math.MaxUint64},
				{Pid: 43, UsedGpuMemory: math.MaxUint64},
				{Pid: 44, UsedGpuMemory: 0},
			}, nvmlapi.SUCCESS
		},
		GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{
				{Pid: 41, UsedGpuMemory: 256},
				{Pid: 43, UsedGpuMemory: 0},
				{Pid: 44, UsedGpuMemory: math.MaxUint64},
			}, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}

	scan := scanRunningProcessMemory(device)

	want := map[uint32]uint64{41: 256, 42: math.MaxUint64, 43: 0, 44: 0}
	if !reflect.DeepEqual(scan.nonMpsByPid, want) {
		t.Fatalf("deduplicated process memory = %v, want %v", scan.nonMpsByPid, want)
	}
}

func TestCollectReportsCapacityAndCompleteContainerMemory(t *testing.T) {
	cfg := &config.Config{
		NodeName:           testNodeNameNVML,
		HostProcMountPoint: t.TempDir(),
		DriverPollInterval: time.Second,
	}
	const (
		podUID      = "abcdef01-2345-6789-abcd-ef0123456789"
		containerID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		uuid        = "gpu-uuid-a"
	)
	for _, pid := range []int{31, 32} {
		procDir := filepath.Join(cfg.HostProcMountPoint, strconv.Itoa(pid))
		if err := os.Mkdir(procDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cgroup := "0::/kubepods.slice/pod" + podUID + ".slice/cri-containerd-" + containerID + ".scope\n"
		if err := os.WriteFile(filepath.Join(procDir, "cgroup"), []byte(cgroup), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var processes []nvmlapi.ProcessInfo
	graphicsStatus := nvmlapi.SUCCESS
	var samples []nvmlapi.ProcessUtilizationSample
	info := &model.DeviceInfo{
		Uuid: uuid, ModelName: testModelNameNVML, TotalMemory: 8 * model.MiB, AccountingEnabled: true,
	}
	device := &nvmlmock.Device{
		GetUUIDFunc: func() (string, nvmlapi.Return) {
			return uuid, nvmlapi.SUCCESS
		},
		GetNameFunc: func() (string, nvmlapi.Return) {
			return info.ModelName, nvmlapi.SUCCESS
		},
		GetAccountingModeFunc: func() (nvmlapi.EnableState, nvmlapi.Return) {
			return nvmlapi.FEATURE_ENABLED, nvmlapi.SUCCESS
		},
		GetMemoryInfo_v2Func: func() (nvmlapi.Memory_v2, nvmlapi.Return) {
			return nvmlapi.Memory_v2{Total: info.TotalMemory}, nvmlapi.SUCCESS
		},
		GetMigModeFunc: func() (int, int, nvmlapi.Return) {
			return nvmlapi.DEVICE_MIG_DISABLE, nvmlapi.DEVICE_MIG_DISABLE, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return processes, nvmlapi.SUCCESS
		},
		GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, graphicsStatus
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetRunningProcessDetailListFunc: func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
			return nvmlapi.ProcessDetailList{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetAccountingStatsFunc: func(uint32) (nvmlapi.AccountingStats, nvmlapi.Return) {
			return nvmlapi.AccountingStats{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return samples, nvmlapi.SUCCESS
		},
		GetProcessesUtilizationInfoFunc: func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
			return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetSamplesFunc: func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}

	store := &kube.Store{}
	setUnexportedField(store, "mapper", process.NewMapper(cfg))
	key := &model.GpuContainerKey{PodUid: podUID, ContainerId: containerID}
	setUnexportedField(store, "gpuContainers", map[types.UID]map[string]*model.GpuContainer{
		podUID: {containerID: {
			GpuContainerKey: key,
			NodeName:        cfg.NodeName,
			DeviceLabels:    make(map[string]*model.DeviceModelFingerprint),
		}},
	})
	gmp := newTestGpuMetricsProvider()
	mc := NewMetricsCollector(store, cfg, gmp)
	collect := func(count int, countStatus, handleStatus nvmlapi.Return) {
		t.Helper()
		mc.collect(
			func() (int, nvmlapi.Return) { return count, countStatus },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return device, handleStatus },
		)
	}
	assertGauges := func(vec *clientprom.GaugeVec, want ...float64) {
		t.Helper()
		registry := clientprom.NewRegistry()
		registry.MustRegister(vec)
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		var values []float64
		for _, family := range families {
			for _, metric := range family.GetMetric() {
				values = append(values, metric.GetGauge().GetValue())
			}
		}
		if !reflect.DeepEqual(values, want) {
			t.Fatalf("%v: gauge values = %v, want %v", vec, values, want)
		}
	}

	assertDeviceMemoryTotal := func(want ...float64) {
		t.Helper()
		registry := clientprom.NewRegistry()
		registry.MustRegister(gmp.DeviceCollector)
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		var values []float64
		for _, family := range families {
			if family.GetName() != gpuprom.MetricDeviceMemoryTotalBytesName {
				continue
			}
			for _, metric := range family.GetMetric() {
				values = append(values, metric.GetGauge().GetValue())
			}
		}
		if !reflect.DeepEqual(values, want) {
			t.Fatalf("%s: gauge values = %v, want %v", gpuprom.MetricDeviceMemoryTotalBytesName, values, want)
		}
	}

	collect(1, nvmlapi.SUCCESS, nvmlapi.SUCCESS)
	assertDeviceMemoryTotal(float64(info.TotalMemory))
	assertGauges(gmp.MemoryBytes)

	processes = []nvmlapi.ProcessInfo{{Pid: 31, UsedGpuMemory: 128}, {Pid: 32, UsedGpuMemory: 256}}
	collect(1, nvmlapi.SUCCESS, nvmlapi.SUCCESS)
	assertGauges(gmp.MemoryBytes, 384)
	assertGauges(gmp.MemoryFootprint, 100.0*384/float64(info.TotalMemory))

	graphicsStatus = nvmlapi.ERROR_UNKNOWN
	accountingCalls := len(device.GetAccountingStatsCalls())
	collect(1, nvmlapi.SUCCESS, nvmlapi.SUCCESS)
	assertGauges(gmp.MemoryBytes)
	assertGauges(gmp.MemoryFootprint)
	if got := len(device.GetAccountingStatsCalls()) - accountingCalls; got != 2 {
		t.Fatalf("accounting queries after a failed graphics scan = %d, want 2", got)
	}

	graphicsStatus = nvmlapi.ERROR_NOT_SUPPORTED
	collect(1, nvmlapi.SUCCESS, nvmlapi.SUCCESS)
	assertGauges(gmp.MemoryBytes, 384)

	graphicsStatus = nvmlapi.SUCCESS
	runningProcesses := processes
	processes = nil
	collect(1, nvmlapi.SUCCESS, nvmlapi.SUCCESS)
	assertGauges(gmp.MemoryBytes)
	assertGauges(gmp.MemoryFootprint)
	assertDeviceMemoryTotal(float64(info.TotalMemory))

	processes = runningProcesses
	collect(1, nvmlapi.SUCCESS, nvmlapi.SUCCESS)
	assertGauges(gmp.MemoryBytes, 384)

	processes[1].UsedGpuMemory = math.MaxUint64
	accountingCalls = len(device.GetAccountingStatsCalls())
	collect(1, nvmlapi.SUCCESS, nvmlapi.SUCCESS)
	assertGauges(gmp.MemoryBytes)
	assertGauges(gmp.MemoryFootprint)
	assertGauges(gmp.MemoryTotalBytes, float64(info.TotalMemory))
	if got := len(device.GetAccountingStatsCalls()) - accountingCalls; got != 2 {
		t.Fatalf("accounting queries with one unknown memory reading = %d, want 2", got)
	}

	processes[0].UsedGpuMemory = math.MaxUint64
	samples = []nvmlapi.ProcessUtilizationSample{{Pid: 31, TimeStamp: 1, SmUtil: 10}}
	collect(1, nvmlapi.SUCCESS, nvmlapi.SUCCESS)
	assertGauges(gmp.MemoryBytes)
	assertGauges(gmp.MemoryFootprint)
	_, perDeviceLabels, _, _, _ := mc.store.GetMetricLabelsAndValues(key, info)
	if got := counterValue(t, gmp.SmUtil.WithLabelValues(perDeviceLabels...)); got != 10 {
		t.Fatalf("utilization with unknown memory = %v, want 10", got)
	}

	processes = []nvmlapi.ProcessInfo{{Pid: 31, UsedGpuMemory: 0}}
	collect(1, nvmlapi.SUCCESS, nvmlapi.SUCCESS)
	assertGauges(gmp.MemoryBytes, 0)
	assertGauges(gmp.MemoryFootprint, 0)
	collect(0, nvmlapi.ERROR_UNKNOWN, nvmlapi.SUCCESS)
	assertDeviceMemoryTotal()
	collect(1, nvmlapi.SUCCESS, nvmlapi.ERROR_UNKNOWN)
	assertDeviceMemoryTotal(float64(info.TotalMemory))
	collect(1, nvmlapi.SUCCESS, nvmlapi.ERROR_GPU_IS_LOST)
	assertDeviceMemoryTotal()
	collect(0, nvmlapi.SUCCESS, nvmlapi.SUCCESS)
	assertDeviceMemoryTotal()
}

func TestReportMetricsSetsGaugesAndCounters(t *testing.T) {
	const (
		podUID      = types.UID("pod-uid-a")
		containerID = testContainerIDNVML
		uuid        = "gpu-uuid-a"
	)
	request := int64(1)
	limit := int64(2)
	gc := &model.GpuContainer{
		GpuContainerKey: &model.GpuContainerKey{
			PodUid:      podUID,
			ContainerId: containerID,
		},
		NodeName:      testNodeNameNVML,
		Namespace:     testNamespaceNVML,
		PodName:       testPodNameNVML,
		ContainerName: testContainerNameNVML,
		GpuRequest:    &request,
		GpuLimit:      &limit,
		DeviceLabels:  map[string]*model.DeviceModelFingerprint{},
	}
	store := &kube.Store{}
	setUnexportedField(store, "gpuContainers", map[types.UID]map[string]*model.GpuContainer{
		podUID: {
			containerID: gc,
		},
	})
	setUnexportedField(store, "gpuContainersMu", sync.RWMutex{})

	gmp := newTestGpuMetricsProvider()
	mc := &MetricsCollector{
		store: store,
		gmp:   gmp,
		devices: map[string]*model.DeviceInfo{
			uuid: {
				Uuid:              uuid,
				ModelName:         testModelNameNVML,
				TotalMemory:       2 * model.MiB,
				AccountingEnabled: true,
			},
		},
	}
	currentMetrics := map[model.GpuContainerKey]map[string]*model.GpuContainerMetrics{
		*gc.GpuContainerKey: {
			uuid: {
				MemoryBytes:              512,
				MemorySampled:            true,
				ProtectedMemoryBytes:     8,
				ProtectedMemorySampled:   true,
				SmUtil:                   4,
				SmUtilKnown:              true,
				MemUtil:                  5,
				MemUtilKnown:             true,
				EncUtil:                  6,
				EncUtilKnown:             true,
				DecUtil:                  7,
				DecUtilKnown:             true,
				OfaUtil:                  8,
				OfaUtilKnown:             true,
				JpgUtil:                  9,
				JpgUtilKnown:             true,
				AccountingSampled:        true,
				AccountingGpuUtil:        10,
				AccountingMemUtil:        11,
				AccountingMaxMemoryBytes: 12,
				AccountingTimeUs:         13,
				AccountingStartTimeUs:    14,
				AccountingIsRunning:      1,
			},
		},
	}
	containerLabels := []string{
		testNodeNameNVML,
		testNamespaceNVML,
		testPodNameNVML,
		testContainerNameNVML,
		testContainerIDNVML,
		model.K8sResource.String(),
	}
	perDeviceLabels := []string{
		testNodeNameNVML,
		testNamespaceNVML,
		testPodNameNVML,
		testContainerNameNVML,
		testContainerIDNVML,
		model.K8sResource.String(),
		uuid,
		testModelNameNVML,
	}

	mc.reportMetrics(currentMetrics)

	if got := gaugeValue(t, gmp.Requests.WithLabelValues(containerLabels...)); got != 1 {
		t.Fatalf("Requests = %v, want 1", got)
	}
	if got := gaugeValue(t, gmp.Limits.WithLabelValues(containerLabels...)); got != 2 {
		t.Fatalf("Limits = %v, want 2", got)
	}
	if got := gaugeValue(t, gmp.MemoryTotalBytes.WithLabelValues(perDeviceLabels...)); got != 2*model.MiB {
		t.Fatalf("MemoryTotalBytes = %v, want %d", got, 2*model.MiB)
	}
	if got := gaugeValue(t, gmp.MemoryBytes.WithLabelValues(perDeviceLabels...)); got != 512 {
		t.Fatalf("MemoryBytes = %v, want 512", got)
	}
	if got := gaugeValue(t, gmp.ProtectedMemoryBytes.WithLabelValues(perDeviceLabels...)); got != 8 {
		t.Fatalf("ProtectedMemoryBytes = %v, want 8", got)
	}
	if got := counterValue(t, gmp.SmUtil.WithLabelValues(perDeviceLabels...)); got != 4 {
		t.Fatalf("SmUtil counter = %v, want 4", got)
	}
	if got := counterValue(t, gmp.MemoryUtil.WithLabelValues(perDeviceLabels...)); got != 5 {
		t.Fatalf("MemoryUtil counter = %v, want 5", got)
	}
	if got := counterValue(t, gmp.EncUtil.WithLabelValues(perDeviceLabels...)); got != 6 {
		t.Fatalf("EncUtil counter = %v, want 6", got)
	}
	if got := counterValue(t, gmp.DecUtil.WithLabelValues(perDeviceLabels...)); got != 7 {
		t.Fatalf("DecUtil counter = %v, want 7", got)
	}
	if got := counterValue(t, gmp.OfaUtil.WithLabelValues(perDeviceLabels...)); got != 8 {
		t.Fatalf("OfaUtil counter = %v, want 8", got)
	}
	if got := counterValue(t, gmp.JpgUtil.WithLabelValues(perDeviceLabels...)); got != 9 {
		t.Fatalf("JpgUtil counter = %v, want 9", got)
	}
	if got := gaugeValue(t, gmp.AccountingGpuUtil.WithLabelValues(perDeviceLabels...)); got != 10 {
		t.Fatalf("AccountingGpuUtil gauge = %v, want 10", got)
	}
	if got := gaugeValue(t, gmp.AccountingMemUtil.WithLabelValues(perDeviceLabels...)); got != 11 {
		t.Fatalf("AccountingMemUtil gauge = %v, want 11", got)
	}
	if got := gaugeValue(t, gmp.AccountingMaxMemoryBytes.WithLabelValues(perDeviceLabels...)); got != 12 {
		t.Fatalf("AccountingMaxMemoryBytes = %v, want 12", got)
	}
	if got := gaugeValue(t, gmp.AccountingTimeUs.WithLabelValues(perDeviceLabels...)); got != 13 {
		t.Fatalf("AccountingTimeUs = %v, want 13", got)
	}
	if got := gaugeValue(t, gmp.AccountingStartTimeUs.WithLabelValues(perDeviceLabels...)); got != 14 {
		t.Fatalf("AccountingStartTimeUs = %v, want 14", got)
	}
	if got := gaugeValue(t, gmp.AccountingIsRunning.WithLabelValues(perDeviceLabels...)); got != 1 {
		t.Fatalf("AccountingIsRunning = %v, want 1", got)
	}
	wantFootprint := 100.0 * 512 / float64(2*model.MiB)
	if got := gaugeValue(t, gmp.MemoryFootprint.WithLabelValues(perDeviceLabels...)); got != wantFootprint {
		t.Fatalf("MemoryFootprint gauge = %v, want %v", got, wantFootprint)
	}
}

func newTestGpuMetricsProvider() *gpuprom.GpuMetricsProvider {
	containerLabels := []string{
		gpuprom.LabelNode,
		gpuprom.LabelNamespace,
		gpuprom.LabelPod,
		gpuprom.LabelContainer,
		gpuprom.LabelContainerId,
		gpuprom.LabelGpuAllocationType,
	}
	perDeviceLabels := append(append([]string{}, containerLabels...), gpuprom.LabelGpuUuid, gpuprom.LabelGpuModel)
	protectedMemoryBytes := clientprom.NewGaugeVec(
		clientprom.GaugeOpts{Name: "test_nvml_protected_memory_bytes", Help: testHelpNVML},
		perDeviceLabels,
	)

	gmp := &gpuprom.GpuMetricsProvider{
		Requests:                 newTestGaugeVec("test_nvml_requests", containerLabels),
		Limits:                   newTestGaugeVec("test_nvml_limits", containerLabels),
		MemoryBytes:              newTestGaugeVec("test_nvml_memory_bytes", perDeviceLabels),
		MemoryTotalBytes:         newTestGaugeVec("test_nvml_memory_total_bytes", perDeviceLabels),
		DeviceCollector:          gpuprom.NewDeviceCollector(),
		MemoryFootprint:          newTestGaugeVec("test_nvml_memory_footprint", perDeviceLabels),
		SmUtil:                   newTestCounterVec("test_nvml_sm_util", perDeviceLabels),
		MemoryUtil:               newTestCounterVec("test_nvml_memory_util", perDeviceLabels),
		EncUtil:                  newTestCounterVec("test_nvml_enc_util", perDeviceLabels),
		DecUtil:                  newTestCounterVec("test_nvml_dec_util", perDeviceLabels),
		OfaUtil:                  newTestCounterVec("test_nvml_ofa_util", perDeviceLabels),
		JpgUtil:                  newTestCounterVec("test_nvml_jpg_util", perDeviceLabels),
		ProtectedMemoryBytes:     protectedMemoryBytes,
		AccountingGpuUtil:        newTestGaugeVec("test_nvml_accounting_gpu_util", perDeviceLabels),
		AccountingMemUtil:        newTestGaugeVec("test_nvml_accounting_mem_util", perDeviceLabels),
		AccountingMaxMemoryBytes: newTestGaugeVec("test_nvml_accounting_max_memory_bytes", perDeviceLabels),
		AccountingTimeUs:         newTestGaugeVec("test_nvml_accounting_time_us", perDeviceLabels),
		AccountingStartTimeUs:    newTestGaugeVec("test_nvml_accounting_start_time_us", perDeviceLabels),
		AccountingIsRunning:      newTestGaugeVec("test_nvml_accounting_is_running", perDeviceLabels),
	}
	setUnexportedField(gmp, "fingerprintsByGauge", map[*clientprom.GaugeVec]map[uint64]bool{
		protectedMemoryBytes: make(map[uint64]bool),
	})
	return gmp
}

func setUnexportedField(target any, name string, value any) {
	field := reflect.ValueOf(target).Elem().FieldByName(name)
	reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Set(reflect.ValueOf(value))
}

func gaugeValue(t *testing.T, metric clientprom.Metric) float64 {
	t.Helper()

	var m dto.Metric
	if err := metric.Write(&m); err != nil {
		t.Fatalf("write metric: %v", err)
	}
	if m.Gauge == nil {
		t.Fatalf("metric is not a gauge")
	}
	return m.GetGauge().GetValue()
}

func counterValue(t *testing.T, metric clientprom.Metric) float64 {
	t.Helper()

	var m dto.Metric
	if err := metric.Write(&m); err != nil {
		t.Fatalf("write metric: %v", err)
	}
	if m.Counter == nil {
		t.Fatalf("metric is not a counter")
	}
	return m.GetCounter().GetValue()
}

func newTestGaugeVec(name string, labels []string) *clientprom.GaugeVec {
	return clientprom.NewGaugeVec(clientprom.GaugeOpts{Name: name, Help: testHelpNVML}, labels)
}

func newTestCounterVec(name string, labels []string) *clientprom.CounterVec {
	return clientprom.NewCounterVec(clientprom.CounterOpts{Name: name, Help: testHelpNVML}, labels)
}

func gatherGaugeValues(t *testing.T, vec *clientprom.GaugeVec) []float64 {
	t.Helper()
	registry := clientprom.NewRegistry()
	registry.MustRegister(vec)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var values []float64
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			values = append(values, metric.GetGauge().GetValue())
		}
	}
	return values
}

func gatherCounterValues(t *testing.T, vec *clientprom.CounterVec) []float64 {
	t.Helper()
	registry := clientprom.NewRegistry()
	registry.MustRegister(vec)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var values []float64
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			values = append(values, metric.GetCounter().GetValue())
		}
	}
	return values
}

func newTestProcCollector(
	t *testing.T,
	reportZeroMedia bool,
	pids []int,
	device *nvmlmock.Device,
) (*MetricsCollector, *gpuprom.GpuMetricsProvider) {
	t.Helper()
	const (
		podUID      = "abcdef01-2345-6789-abcd-ef0123456789"
		containerID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		uuid        = "gpu-uuid-a"
	)
	cfg := &config.Config{
		NodeName:                   testNodeNameNVML,
		HostProcMountPoint:         t.TempDir(),
		DriverPollInterval:         time.Second,
		ReportZeroMediaUtilization: reportZeroMedia,
	}
	for _, pid := range pids {
		procDir := filepath.Join(cfg.HostProcMountPoint, strconv.Itoa(pid))
		if err := os.Mkdir(procDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cgroup := "0::/kubepods.slice/pod" + podUID + ".slice/cri-containerd-" + containerID + ".scope\n"
		if err := os.WriteFile(filepath.Join(procDir, "cgroup"), []byte(cgroup), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	info := &model.DeviceInfo{
		Uuid:              uuid,
		ModelName:         testModelNameNVML,
		TotalMemory:       8 * model.MiB,
		AccountingEnabled: true,
	}
	device.GetUUIDFunc = func() (string, nvmlapi.Return) {
		return uuid, nvmlapi.SUCCESS
	}
	if device.GetNameFunc == nil {
		device.GetNameFunc = func() (string, nvmlapi.Return) {
			return info.ModelName, nvmlapi.SUCCESS
		}
	}
	if device.GetAccountingModeFunc == nil {
		device.GetAccountingModeFunc = func() (nvmlapi.EnableState, nvmlapi.Return) {
			return nvmlapi.FEATURE_ENABLED, nvmlapi.SUCCESS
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
	if device.GetSamplesFunc == nil {
		device.GetSamplesFunc = func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_SUPPORTED
		}
	}
	if device.GetMPSComputeRunningProcessesFunc == nil {
		device.GetMPSComputeRunningProcessesFunc = func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_SUPPORTED
		}
	}
	store := &kube.Store{}
	setUnexportedField(store, "mapper", process.NewMapper(cfg))
	key := &model.GpuContainerKey{PodUid: podUID, ContainerId: containerID}
	setUnexportedField(store, "gpuContainers", map[types.UID]map[string]*model.GpuContainer{
		podUID: {containerID: {
			GpuContainerKey: key,
			NodeName:        cfg.NodeName,
			DeviceLabels:    make(map[string]*model.DeviceModelFingerprint),
		}},
	})
	gmp := newTestGpuMetricsProvider()
	mc := NewMetricsCollector(store, cfg, gmp)
	return mc, gmp
}

func TestCollectIdleProcessUtilizationReporting(t *testing.T) {
	tests := []struct {
		name            string
		reportZeroMedia bool
		utilStatus      nvmlapi.Return
		extUtilStatus   nvmlapi.Return
		wantSmMem       []float64
		wantEncDec      []float64
		wantOfaJpg      []float64
	}{
		{
			name:            "idle process with NOT_FOUND reports SM and Mem zeros only by default",
			reportZeroMedia: false,
			utilStatus:      nvmlapi.ERROR_NOT_FOUND,
			extUtilStatus:   nvmlapi.ERROR_NOT_FOUND,
			wantSmMem:       []float64{0},
		},
		{
			name:            "idle process with SUCCESS empty samples reports all zeros when enabled",
			reportZeroMedia: true,
			utilStatus:      nvmlapi.SUCCESS,
			extUtilStatus:   nvmlapi.ERROR_NOT_FOUND,
			wantSmMem:       []float64{0},
			wantEncDec:      []float64{0},
			wantOfaJpg:      []float64{0},
		},
		{
			name:            "unsupported MIG and older driver omit utilization zeros even when enabled",
			reportZeroMedia: true,
			utilStatus:      nvmlapi.ERROR_NOT_SUPPORTED,
			extUtilStatus:   nvmlapi.ERROR_FUNCTION_NOT_FOUND,
		},
		{
			name:            "supported base util with unsupported ext util omits only OFA and JPG",
			reportZeroMedia: true,
			utilStatus:      nvmlapi.ERROR_NOT_FOUND,
			extUtilStatus:   nvmlapi.ERROR_NOT_SUPPORTED,
			wantSmMem:       []float64{0},
			wantEncDec:      []float64{0},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			device := &nvmlmock.Device{
				GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
					return []nvmlapi.ProcessInfo{{Pid: 31, UsedGpuMemory: 1024}}, nvmlapi.SUCCESS
				},
				GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
					return nil, nvmlapi.SUCCESS
				},
				GetRunningProcessDetailListFunc: func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
					return nvmlapi.ProcessDetailList{}, nvmlapi.ERROR_NOT_SUPPORTED
				},
				GetAccountingStatsFunc: func(uint32) (nvmlapi.AccountingStats, nvmlapi.Return) {
					return nvmlapi.AccountingStats{}, nvmlapi.ERROR_NOT_FOUND
				},
				GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
					return nil, tt.utilStatus
				},
				GetProcessesUtilizationInfoFunc: func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
					return nvmlapi.ProcessesUtilizationInfo{}, tt.extUtilStatus
				},
			}
			mc, gmp := newTestProcCollector(t, tt.reportZeroMedia, []int{31}, device)
			mc.collect(
				func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
				func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
			)

			for name, check := range map[string]struct {
				vec  *clientprom.CounterVec
				want []float64
			}{
				"SmUtil":     {gmp.SmUtil, tt.wantSmMem},
				"MemoryUtil": {gmp.MemoryUtil, tt.wantSmMem},
				"EncUtil":    {gmp.EncUtil, tt.wantEncDec},
				"DecUtil":    {gmp.DecUtil, tt.wantEncDec},
				"OfaUtil":    {gmp.OfaUtil, tt.wantOfaJpg},
				"JpgUtil":    {gmp.JpgUtil, tt.wantOfaJpg},
			} {
				if got := gatherCounterValues(t, check.vec); !reflect.DeepEqual(got, check.want) {
					t.Fatalf("%s = %v, want %v", name, got, check.want)
				}
			}
		})
	}
}

func TestCollectProtectedMemorySumsAndHandlesFailures(t *testing.T) {
	processes := []nvmlapi.ProcessInfo{
		{Pid: 31, UsedGpuMemory: 128},
		{Pid: 32, UsedGpuMemory: 256},
	}
	computeStatus := nvmlapi.SUCCESS
	var graphicsProcesses []nvmlapi.ProcessInfo
	details := []nvmlapi.ProcessDetail_v1{
		{Pid: 31, UsedGpuCcProtectedMemory: 64},
		{Pid: 32, UsedGpuCcProtectedMemory: 128},
	}
	detailStatus := nvmlapi.SUCCESS

	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return processes, computeStatus
		},
		GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return graphicsProcesses, nvmlapi.SUCCESS
		},
		GetRunningProcessDetailListFunc: func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
			if detailStatus != nvmlapi.SUCCESS || len(details) == 0 {
				return nvmlapi.ProcessDetailList{}, detailStatus
			}
			return nvmlapi.ProcessDetailList{
				NumProcArrayEntries: uint32(len(details)),
				ProcArray:           &details[0],
			}, nvmlapi.SUCCESS
		},
		GetAccountingStatsFunc: func(uint32) (nvmlapi.AccountingStats, nvmlapi.Return) {
			return nvmlapi.AccountingStats{}, nvmlapi.ERROR_NOT_FOUND
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_FOUND
		},
		GetProcessesUtilizationInfoFunc: func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
			return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}
	mc, gmp := newTestProcCollector(t, false, []int{31, 32}, device)
	collect := func() {
		t.Helper()
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
		)
	}

	collect()
	if got := gatherGaugeValues(t, gmp.ProtectedMemoryBytes); !reflect.DeepEqual(got, []float64{192}) {
		t.Fatalf("summed ProtectedMemoryBytes = %v, want [192]", got)
	}

	// Transient detail query failure must delete instead of reporting a fake 0.
	detailStatus = nvmlapi.ERROR_UNKNOWN
	collect()
	if got := gatherGaugeValues(t, gmp.ProtectedMemoryBytes); len(got) != 0 {
		t.Fatalf("ProtectedMemoryBytes after detail failure = %v, want empty", got)
	}

	// Recovery to genuine zero reports 0 because series was previously fingerprinted.
	detailStatus = nvmlapi.SUCCESS
	details = []nvmlapi.ProcessDetail_v1{
		{Pid: 31, UsedGpuCcProtectedMemory: 0},
		{Pid: 32, UsedGpuCcProtectedMemory: 0},
	}
	collect()
	if got := gatherGaugeValues(t, gmp.ProtectedMemoryBytes); !reflect.DeepEqual(got, []float64{0}) {
		t.Fatalf("ProtectedMemoryBytes after recovery to zero = %v, want [0]", got)
	}

	// NVML_VALUE_NOT_AVAILABLE marks protected memory incomplete and deletes the series.
	details = []nvmlapi.ProcessDetail_v1{
		{Pid: 31, UsedGpuCcProtectedMemory: 64},
		{Pid: 32, UsedGpuCcProtectedMemory: math.MaxUint64},
	}
	collect()
	if got := gatherGaugeValues(t, gmp.ProtectedMemoryBytes); len(got) != 0 {
		t.Fatalf("ProtectedMemoryBytes with unavailable reading = %v, want empty", got)
	}

	// A failed compute-process scan still aggregates all entries from a successful detail list.
	computeStatus = nvmlapi.ERROR_UNKNOWN
	graphicsProcesses = []nvmlapi.ProcessInfo{{Pid: 31, UsedGpuMemory: 128}}
	details = []nvmlapi.ProcessDetail_v1{
		{Pid: 31, UsedGpuCcProtectedMemory: 64},
		{Pid: 32, UsedGpuCcProtectedMemory: 128},
	}
	collect()
	if got := gatherGaugeValues(t, gmp.ProtectedMemoryBytes); !reflect.DeepEqual(got, []float64{192}) {
		t.Fatalf("ProtectedMemoryBytes after compute scan failure = %v, want [192]", got)
	}

	// Disappearing processes delete stale protected memory.
	computeStatus = nvmlapi.SUCCESS
	graphicsProcesses = nil
	processes = []nvmlapi.ProcessInfo{{Pid: 31, UsedGpuMemory: 128}}
	details = []nvmlapi.ProcessDetail_v1{{Pid: 31, UsedGpuCcProtectedMemory: 64}}
	collect()
	if got := gatherGaugeValues(t, gmp.ProtectedMemoryBytes); !reflect.DeepEqual(got, []float64{64}) {
		t.Fatalf("ProtectedMemoryBytes = %v, want [64]", got)
	}
	processes = nil
	details = nil
	collect()
	if got := gatherGaugeValues(t, gmp.ProtectedMemoryBytes); len(got) != 0 {
		t.Fatalf("ProtectedMemoryBytes after process exit = %v, want empty", got)
	}
}

func TestCollectAccountingStatsAvailabilityAndZeroHandling(t *testing.T) {
	statsStatus := nvmlapi.ERROR_NOT_FOUND
	stats := nvmlapi.AccountingStats{}
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 31, UsedGpuMemory: 128}}, nvmlapi.SUCCESS
		},
		GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.SUCCESS
		},
		GetRunningProcessDetailListFunc: func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
			return nvmlapi.ProcessDetailList{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetAccountingStatsFunc: func(uint32) (nvmlapi.AccountingStats, nvmlapi.Return) {
			return stats, statsStatus
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_FOUND
		},
		GetProcessesUtilizationInfoFunc: func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
			return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}
	mc, gmp := newTestProcCollector(t, false, []int{31}, device)
	collect := func() {
		t.Helper()
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
		)
	}

	assertAccounting := func(phase string, wantGpu, wantMem, wantMaxMem, wantTime, wantStart, wantRunning []float64) {
		t.Helper()
		for name, check := range map[string]struct {
			vec  *clientprom.GaugeVec
			want []float64
		}{
			"AccountingGpuUtil":        {gmp.AccountingGpuUtil, wantGpu},
			"AccountingMemUtil":        {gmp.AccountingMemUtil, wantMem},
			"AccountingMaxMemoryBytes": {gmp.AccountingMaxMemoryBytes, wantMaxMem},
			"AccountingTimeUs":         {gmp.AccountingTimeUs, wantTime},
			"AccountingStartTimeUs":    {gmp.AccountingStartTimeUs, wantStart},
			"AccountingIsRunning":      {gmp.AccountingIsRunning, wantRunning},
		} {
			if got := gatherGaugeValues(t, check.vec); !reflect.DeepEqual(got, check.want) {
				t.Fatalf("%s (%s) = %v, want %v", name, phase, got, check.want)
			}
		}
	}

	// Failed GetAccountingStats must not emit fake zeros.
	collect()
	assertAccounting("GetAccountingStats failure", nil, nil, nil, nil, nil, nil)

	// NVML_VALUE_NOT_AVAILABLE and zero StartTime/Time must not be emitted.
	statsStatus = nvmlapi.SUCCESS
	stats = nvmlapi.AccountingStats{
		GpuUtilization:    math.MaxUint32,
		MemoryUtilization: math.MaxUint32,
		MaxMemoryUsage:    math.MaxUint64,
		Time:              0,
		StartTime:         0,
		IsRunning:         1,
	}
	collect()
	assertAccounting("unavailable fields", nil, nil, nil, nil, nil, []float64{1})

	// Genuine zeros on successful query report 0 (except Time == 0 while running).
	stats = nvmlapi.AccountingStats{
		GpuUtilization:    0,
		MemoryUtilization: 0,
		MaxMemoryUsage:    0,
		Time:              0,
		StartTime:         123456,
		IsRunning:         0,
	}
	collect()
	assertAccounting("genuine zeros", []float64{0}, []float64{0}, []float64{0}, nil, []float64{123456}, []float64{0})

	// Populate all 6 accounting gauges with positive readings.
	stats = nvmlapi.AccountingStats{
		GpuUtilization:    25,
		MemoryUtilization: 35,
		MaxMemoryUsage:    4096,
		Time:              500,
		StartTime:         123456,
		IsRunning:         1,
	}
	collect()
	assertAccounting(
		"all positive",
		[]float64{25},
		[]float64{35},
		[]float64{4096},
		[]float64{500},
		[]float64{123456},
		[]float64{1},
	)

	// Success-to-unavailable transition clears stale individual gauges.
	stats = nvmlapi.AccountingStats{
		GpuUtilization:    math.MaxUint32,
		MemoryUtilization: math.MaxUint32,
		MaxMemoryUsage:    math.MaxUint64,
		Time:              0,
		StartTime:         0,
		IsRunning:         1,
	}
	collect()
	assertAccounting("success to unavailable", nil, nil, nil, nil, nil, []float64{1})

	// Success-to-failure transition clears all stale accounting gauges.
	stats = nvmlapi.AccountingStats{
		GpuUtilization:    25,
		MemoryUtilization: 35,
		MaxMemoryUsage:    4096,
		Time:              500,
		StartTime:         123456,
		IsRunning:         1,
	}
	collect()
	statsStatus = nvmlapi.ERROR_NOT_FOUND
	collect()
	assertAccounting("success to failure", nil, nil, nil, nil, nil, nil)
}

func TestMidPollInvalidationSkipsPreFaultContainerMemory(t *testing.T) {
	utilRet := nvmlapi.ERROR_NOT_FOUND
	procMem := uint64(4096)
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 31, UsedGpuMemory: procMem}}, nvmlapi.SUCCESS
		},
		GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.SUCCESS
		},
		GetRunningProcessDetailListFunc: func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
			return nvmlapi.ProcessDetailList{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetAccountingStatsFunc: func(uint32) (nvmlapi.AccountingStats, nvmlapi.Return) {
			return nvmlapi.AccountingStats{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return nil, utilRet
		},
		GetProcessesUtilizationInfoFunc: func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
			return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}

	mc, gmp := newTestProcCollector(t, false, []int{31}, device)
	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
		)
	}

	// Poll 0: healthy container memory published.
	run()
	if got := gatherGaugeValues(t, gmp.MemoryBytes); len(got) != 1 || got[0] != 4096 {
		t.Fatalf("healthy MemoryBytes = %v, want [4096]", got)
	}

	// Poll 1: memory scan succeeds with 8192, then GetProcessUtilization returns ERROR_RESET_REQUIRED
	// later in the same poll -> pre-fault memory must be skipped and reconciled away!
	procMem = 8192
	utilRet = nvmlapi.ERROR_RESET_REQUIRED
	run()
	if got := gatherGaugeValues(t, gmp.MemoryBytes); len(got) != 0 {
		t.Fatalf("MemoryBytes after mid-poll invalidation = %v, want empty", got)
	}
	if got := gatherGaugeValues(t, gmp.MemoryTotalBytes); len(got) != 0 {
		t.Fatalf("MemoryTotalBytes after mid-poll invalidation = %v, want empty", got)
	}
}

func TestDeviceCountFailureClearsContainerAccountingAndMemoryTotalWhilePreservingRequests(t *testing.T) {
	const (
		podUID      = "abcdef01-2345-6789-abcd-ef0123456789"
		containerID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 31, UsedGpuMemory: 4096}}, nvmlapi.SUCCESS
		},
		GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.SUCCESS
		},
		GetRunningProcessDetailListFunc: func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
			return nvmlapi.ProcessDetailList{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetAccountingStatsFunc: func(uint32) (nvmlapi.AccountingStats, nvmlapi.Return) {
			return nvmlapi.AccountingStats{
				GpuUtilization:    55,
				MemoryUtilization: 30,
				MaxMemoryUsage:    4096,
				Time:              1000,
				StartTime:         123456,
				IsRunning:         1,
			}, nvmlapi.SUCCESS
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_FOUND
		},
		GetProcessesUtilizationInfoFunc: func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
			return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}

	mc, gmp := newTestProcCollector(t, false, []int{31}, device)
	req, lim := int64(1), int64(1)
	setUnexportedField(mc.store, "gpuContainers", map[types.UID]map[string]*model.GpuContainer{
		podUID: {containerID: {
			GpuContainerKey: &model.GpuContainerKey{PodUid: podUID, ContainerId: containerID},
			NodeName:        mc.cfg.NodeName,
			GpuRequest:      &req,
			GpuLimit:        &lim,
			DeviceLabels:    make(map[string]*model.DeviceModelFingerprint),
		}},
	})

	collect := func(countRet nvmlapi.Return) {
		mc.collect(
			func() (int, nvmlapi.Return) {
				if countRet != nvmlapi.SUCCESS {
					return 0, countRet
				}
				return 1, nvmlapi.SUCCESS
			},
			func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
		)
	}

	// Healthy poll publishes Requests, Limits, MemoryBytes, MemoryTotalBytes, and Accounting*.
	collect(nvmlapi.SUCCESS)
	if got := gatherGaugeValues(t, gmp.MemoryTotalBytes); len(got) != 1 {
		t.Fatalf("healthy MemoryTotalBytes = %v, want 1 series", got)
	}
	if got := gatherGaugeValues(t, gmp.AccountingGpuUtil); len(got) != 1 || got[0] != 55 {
		t.Fatalf("healthy AccountingGpuUtil = %v, want [55]", got)
	}

	// DeviceGetCount failure clears MemoryBytes, MemoryTotalBytes, and Accounting* while preserving Requests/Limits.
	collect(nvmlapi.ERROR_UNINITIALIZED)
	for name, vec := range map[string]*clientprom.GaugeVec{
		"MemoryBytes":              gmp.MemoryBytes,
		"MemoryFootprint":          gmp.MemoryFootprint,
		"MemoryTotalBytes":         gmp.MemoryTotalBytes,
		"AccountingGpuUtil":        gmp.AccountingGpuUtil,
		"AccountingMemUtil":        gmp.AccountingMemUtil,
		"AccountingMaxMemoryBytes": gmp.AccountingMaxMemoryBytes,
		"AccountingTimeUs":         gmp.AccountingTimeUs,
		"AccountingStartTimeUs":    gmp.AccountingStartTimeUs,
		"AccountingIsRunning":      gmp.AccountingIsRunning,
	} {
		if got := gatherGaugeValues(t, vec); len(got) != 0 {
			t.Fatalf("%s during DeviceGetCount failure = %v, want empty", name, got)
		}
	}
	if got := gatherGaugeValues(t, gmp.Requests); len(got) != 1 || got[0] != 1 {
		t.Fatalf("Requests during DeviceGetCount failure = %v, want preserved [1]", got)
	}
	if got := gatherGaugeValues(t, gmp.Limits); len(got) != 1 || got[0] != 1 {
		t.Fatalf("Limits during DeviceGetCount failure = %v, want preserved [1]", got)
	}

	// Recovery republishes MemoryTotalBytes and Accounting* cleanly.
	collect(nvmlapi.SUCCESS)
	if got := gatherGaugeValues(t, gmp.MemoryTotalBytes); len(got) != 1 {
		t.Fatalf("recovered MemoryTotalBytes = %v, want 1 series", got)
	}
	if got := gatherGaugeValues(t, gmp.AccountingGpuUtil); len(got) != 1 || got[0] != 55 {
		t.Fatalf("recovered AccountingGpuUtil = %v, want [55]", got)
	}
}

func TestContainerUtilizationHidesUnavailableEngineAfterStalenessAndResumesMonotonically(t *testing.T) {
	simTs := uint64(0)
	smVal := uint32(50)
	memVal := uint32(25)
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 31, UsedGpuMemory: 4096}}, nvmlapi.SUCCESS
		},
		GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.SUCCESS
		},
		GetRunningProcessDetailListFunc: func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
			return nvmlapi.ProcessDetailList{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetAccountingStatsFunc: func(uint32) (nvmlapi.AccountingStats, nvmlapi.Return) {
			return nvmlapi.AccountingStats{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return []nvmlapi.ProcessUtilizationSample{
				{Pid: 31, TimeStamp: simTs, SmUtil: smVal, MemUtil: memVal},
			}, nvmlapi.SUCCESS
		},
		GetProcessesUtilizationInfoFunc: func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
			return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}

	mc, gmp := newTestProcCollector(t, false, []int{31}, device)
	step := func(n int) {
		for i := 0; i < n; i++ {
			simTs += 1_000_000
			mc.collect(
				func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
				func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
			)
		}
	}

	// 3 valid polls -> SmUtil = 150, MemoryUtil = 75.
	step(3)
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 1 || math.Abs(got[0]-150) > 1e-6 {
		t.Fatalf("healthy SmUtil = %v, want [150]", got)
	}

	// 1 transient unavailable sentinel must NOT flap/delete SmUtil immediately.
	smVal = math.MaxUint32
	step(1)
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 1 || math.Abs(got[0]-150) > 1e-6 {
		t.Fatalf("SmUtil after 1 transient sentinel = %v, want still [150]", got)
	}

	// Sustained unavailability past utilStalenessTicks() hides SmUtil while MemoryUtil keeps advancing!
	step(int(mc.utilStalenessTicks()))
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 0 {
		t.Fatalf("SmUtil after sustained unavailability = %v, want hidden []", got)
	}
	if got := gatherCounterValues(t, gmp.MemoryUtil); len(got) != 1 || got[0] <= 75 {
		t.Fatalf("healthy sibling MemoryUtil while SmUtil hidden = %v, want > 75", got)
	}

	// Recovery with SmUtil = 40 resumes monotonically from internal accumulated total (150 + 40 = 190)!
	smVal = 40
	step(1)
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 1 || math.Abs(got[0]-190) > 1e-6 {
		t.Fatalf("recovered SmUtil = %v, want monotonic [190] (never reset to 40)", got)
	}
}

func TestFinishedContainerDoesNotDoubleCountAfterCountFailureDuringRetention(t *testing.T) {
	const (
		podUID      = "abcdef01-2345-6789-abcd-ef0123456789"
		containerID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		uuid        = "gpu-uuid-a"
	)
	simTs := uint64(0)
	smVal := uint32(50)
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 31, UsedGpuMemory: 4096}}, nvmlapi.SUCCESS
		},
		GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.SUCCESS
		},
		GetRunningProcessDetailListFunc: func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
			return nvmlapi.ProcessDetailList{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetAccountingStatsFunc: func(uint32) (nvmlapi.AccountingStats, nvmlapi.Return) {
			return nvmlapi.AccountingStats{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return []nvmlapi.ProcessUtilizationSample{
				{Pid: 31, TimeStamp: simTs, SmUtil: smVal, MemUtil: 10},
			}, nvmlapi.SUCCESS
		},
		GetProcessesUtilizationInfoFunc: func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
			return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}

	mc, gmp := newTestProcCollector(t, false, []int{31}, device)
	gck := &model.GpuContainerKey{PodUid: podUID, ContainerId: containerID}
	gc := &model.GpuContainer{
		GpuContainerKey: gck,
		NodeName:        mc.cfg.NodeName,
		DeviceLabels:    make(map[string]*model.DeviceModelFingerprint),
	}
	setUnexportedField(mc.store, "gpuContainers", map[types.UID]map[string]*model.GpuContainer{
		podUID: {containerID: gc},
	})
	collect := func(countRet nvmlapi.Return) {
		simTs += 1_000_000
		mc.collect(
			func() (int, nvmlapi.Return) {
				if countRet != nvmlapi.SUCCESS {
					return 0, countRet
				}
				return 1, nvmlapi.SUCCESS
			},
			func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
		)
	}

	// Accumulate SmUtil = 100 across 2 ticks.
	collect(nvmlapi.SUCCESS)
	collect(nvmlapi.SUCCESS)
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 1 || math.Abs(got[0]-100) > 1e-6 {
		t.Fatalf("pre-finish SmUtil = %v, want [100]", got)
	}

	// Mark container finished and zeroed (simulating TTL retention window while keeping existing DeviceLabels).
	_, perDevLabels, fp, _, _ := mc.store.GetMetricLabelsAndValues(gck, mc.devices[uuid])
	gmp.ZeroValues([]model.LabelFingerprint{{Labels: perDevLabels, Fingerprint: fp}})
	gc.FinishedAt = time.Now()

	// DeviceGetCount failure during retention must NOT clear published flag (DeleteCounterSeries skips zeroed).
	collect(nvmlapi.ERROR_UNINITIALIZED)
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 1 || math.Abs(got[0]-100) > 1e-6 {
		t.Fatalf("retained finished SmUtil during count failure = %v, want [100]", got)
	}

	// Recovery after the 1s outage (2s elapsed since lastSeenTs=2s -> 5% * 2s = +10) must
	// advance 100 -> 110, NEVER double-count prior 100 to 210!
	smVal = 5
	collect(nvmlapi.SUCCESS)
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 1 || math.Abs(got[0]-110) > 1e-6 {
		t.Fatalf("finished SmUtil after recovery = %v, want [110] (no double-count to 210)", got)
	}
}

func newSimpleProcUtilMockDevice(simTs *uint64, smVal, memVal *uint32) *nvmlmock.Device {
	return &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 31, UsedGpuMemory: 4096}}, nvmlapi.SUCCESS
		},
		GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.SUCCESS
		},
		GetRunningProcessDetailListFunc: func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
			return nvmlapi.ProcessDetailList{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetAccountingStatsFunc: func(uint32) (nvmlapi.AccountingStats, nvmlapi.Return) {
			return nvmlapi.AccountingStats{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return []nvmlapi.ProcessUtilizationSample{
				{Pid: 31, TimeStamp: *simTs, SmUtil: *smVal, MemUtil: *memVal},
			}, nvmlapi.SUCCESS
		},
		GetProcessesUtilizationInfoFunc: func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
			return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}
}

func TestPersistentHandleLookupUnknownExpiresContainerCapacityAndUtilization(t *testing.T) {
	simTs := uint64(0)
	smVal, memVal := uint32(50), uint32(20)
	device := newSimpleProcUtilMockDevice(&simTs, &smVal, &memVal)

	mc, gmp := newTestProcCollector(t, false, []int{31}, device)
	handleRet := nvmlapi.SUCCESS
	step := func(n int) {
		for i := 0; i < n; i++ {
			simTs += 1_000_000
			mc.collect(
				func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
				func(int) (nvmlapi.Device, nvmlapi.Return) {
					if handleRet != nvmlapi.SUCCESS {
						return nil, handleRet
					}
					return device, nvmlapi.SUCCESS
				},
			)
		}
	}

	step(1)
	if got := gatherGaugeValues(t, gmp.MemoryTotalBytes); len(got) != 1 {
		t.Fatalf("healthy MemoryTotalBytes = %v, want 1 series", got)
	}
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 1 || math.Abs(got[0]-50) > 1e-6 {
		t.Fatalf("healthy SmUtil = %v, want [50]", got)
	}

	// Persistent ERROR_UNKNOWN handle lookup expires device publishability AND container capacity/util!
	handleRet = nvmlapi.ERROR_UNKNOWN
	step(int(mc.utilStalenessTicks()) + 2)
	if got := gatherGaugeValues(t, gmp.MemoryTotalBytes); len(got) != 0 {
		t.Fatalf("MemoryTotalBytes after persistent handle ERROR_UNKNOWN = %v, want empty", got)
	}
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 0 {
		t.Fatalf("SmUtil after persistent handle ERROR_UNKNOWN = %v, want empty", got)
	}

	// Recovery republishes MemoryTotalBytes and resumes SmUtil monotonically (> 50)!
	handleRet = nvmlapi.SUCCESS
	step(1)
	if got := gatherGaugeValues(t, gmp.MemoryTotalBytes); len(got) != 1 {
		t.Fatalf("recovered MemoryTotalBytes = %v, want 1 series", got)
	}
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 1 || got[0] <= 50 {
		t.Fatalf("recovered SmUtil = %v, want > 50", got)
	}
}

func TestPersistentProcessAndUtilErrorsAgeUnvisitedContainerWhileIdlePreservesCounter(t *testing.T) {
	simTs := uint64(0)
	procListRet := nvmlapi.SUCCESS
	utilRet := nvmlapi.SUCCESS
	hasRunningProc := true
	smVal := uint32(50)
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			if procListRet != nvmlapi.SUCCESS {
				return nil, procListRet
			}
			if !hasRunningProc {
				return nil, nvmlapi.SUCCESS
			}
			return []nvmlapi.ProcessInfo{{Pid: 31, UsedGpuMemory: 4096}}, nvmlapi.SUCCESS
		},
		GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, procListRet
		},
		GetRunningProcessDetailListFunc: func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
			return nvmlapi.ProcessDetailList{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetAccountingStatsFunc: func(uint32) (nvmlapi.AccountingStats, nvmlapi.Return) {
			return nvmlapi.AccountingStats{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			if utilRet != nvmlapi.SUCCESS {
				return nil, utilRet
			}
			if !hasRunningProc {
				return nil, nvmlapi.ERROR_NOT_FOUND
			}
			return []nvmlapi.ProcessUtilizationSample{
				{Pid: 31, TimeStamp: simTs, SmUtil: smVal, MemUtil: 10},
			}, nvmlapi.SUCCESS
		},
		GetProcessesUtilizationInfoFunc: func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
			return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}

	mc, gmp := newTestProcCollector(t, false, []int{31}, device)
	step := func(n int) {
		for i := 0; i < n; i++ {
			simTs += 1_000_000
			mc.collect(
				func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
				func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
			)
		}
	}

	// Accumulate SmUtil = 100.
	step(2)
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 1 || math.Abs(got[0]-100) > 1e-6 {
		t.Fatalf("healthy SmUtil = %v, want [100]", got)
	}

	// Healthy idle (process exits cleanly, utilization returns ERROR_NOT_FOUND) MUST keep counter visible.
	hasRunningProc = false
	step(int(mc.utilStalenessTicks()) + 3)
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 1 || math.Abs(got[0]-100) > 1e-6 {
		t.Fatalf("idle SmUtil after clean process exit = %v, want preserved [100]", got)
	}

	// Persistent process-list + utilization ERROR_NO_PERMISSION leaves container absent from currentMetrics,
	// yet MUST age and hide the stale counter once staleness elapses!
	procListRet = nvmlapi.ERROR_NO_PERMISSION
	utilRet = nvmlapi.ERROR_NO_PERMISSION
	step(int(mc.utilStalenessTicks()) + 1)
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 0 {
		t.Fatalf("SmUtil after persistent process/util ERROR_NO_PERMISSION = %v, want hidden []", got)
	}

	// Recovery with +30 resumes monotonically from 100 -> 130!
	procListRet = nvmlapi.SUCCESS
	utilRet = nvmlapi.SUCCESS
	hasRunningProc = true
	smVal = 30
	step(1)
	if got := gatherCounterValues(t, gmp.SmUtil); len(got) != 1 || math.Abs(got[0]-130) > 1e-6 {
		t.Fatalf("recovered SmUtil after unvisited failure = %v, want [130]", got)
	}
}

func TestPruneExitedContainerStatesClearsBothUtilAndMemoryTotalMaps(t *testing.T) {
	simTs := uint64(0)
	smVal, memVal := uint32(25), uint32(10)
	device := newSimpleProcUtilMockDevice(&simTs, &smVal, &memVal)

	mc, _ := newTestProcCollector(t, false, []int{31}, device)
	simTs += 1_000_000
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
	)
	if len(mc.containerUtilStates) != 1 || len(mc.reportedMemoryTotal) != 1 {
		t.Fatalf("pre-prune map sizes: util=%d memTotal=%d, want 1 and 1",
			len(mc.containerUtilStates), len(mc.reportedMemoryTotal))
	}

	// Simulate TTL purge removing the container from Store: pruning must clear BOTH maps.
	setUnexportedField(mc.store, "gpuContainers", map[types.UID]map[string]*model.GpuContainer{})
	mc.pruneExitedContainerStates()
	if len(mc.containerUtilStates) != 0 || len(mc.reportedMemoryTotal) != 0 {
		t.Fatalf("post-prune map sizes: util=%d memTotal=%d, want 0 and 0",
			len(mc.containerUtilStates), len(mc.reportedMemoryTotal))
	}
}
