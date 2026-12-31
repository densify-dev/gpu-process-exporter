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

type mpsTestProc struct {
	pid         int
	containerID string
	cmdline     []byte // nil means omit cmdline file (unreadable/missing)
}

func newMpsAttributionTest(
	t *testing.T,
	procs []mpsTestProc,
	device *nvmlmock.Device,
) (*MetricsCollector, *gpuprom.GpuMetricsProvider) {
	t.Helper()
	const (
		podUID = "abcdef01-2345-6789-abcd-ef0123456789"
		uuid   = "GPU-MPS-1"
	)
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      false,
	}
	req := int64(1)
	lim := int64(1)
	containers := make(map[string]*model.GpuContainer)
	for _, p := range procs {
		procDir := filepath.Join(cfg.HostProcMountPoint, strconv.Itoa(p.pid))
		if err := os.Mkdir(procDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if p.containerID != "" {
			cgroup := "0::/kubepods.slice/pod" + podUID + ".slice/cri-containerd-" + p.containerID + ".scope\n"
			if err := os.WriteFile(filepath.Join(procDir, "cgroup"), []byte(cgroup), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, exists := containers[p.containerID]; !exists {
				containers[p.containerID] = &model.GpuContainer{
					GpuContainerKey: &model.GpuContainerKey{PodUid: podUID, ContainerId: p.containerID},
					NodeName:        cfg.NodeName,
					Namespace:       testNamespaceNVML,
					PodName:         testPodNameNVML,
					ContainerName:   p.containerID[:8],
					GpuRequest:      &req,
					GpuLimit:        &lim,
					DeviceLabels:    make(map[string]*model.DeviceModelFingerprint),
				}
			}
		} else {
			if err := os.WriteFile(
				filepath.Join(procDir, "cgroup"),
				[]byte("0::/system.slice/untracked.service\n"),
				0o600,
			); err != nil {
				t.Fatal(err)
			}
		}
		if p.cmdline != nil {
			if err := os.WriteFile(filepath.Join(procDir, "cmdline"), p.cmdline, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	info := &model.DeviceInfo{
		Uuid:        uuid,
		ModelName:   testModelNameNVML,
		TotalMemory: 80 * 1024 * model.MiB,
	}
	device.GetUUIDFunc = func() (string, nvmlapi.Return) { return uuid, nvmlapi.SUCCESS }
	if device.GetNameFunc == nil {
		device.GetNameFunc = func() (string, nvmlapi.Return) {
			return info.ModelName, nvmlapi.SUCCESS
		}
	}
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
	if device.GetGraphicsRunningProcessesFunc == nil {
		device.GetGraphicsRunningProcessesFunc = func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.SUCCESS
		}
	}
	if device.GetRunningProcessDetailListFunc == nil {
		device.GetRunningProcessDetailListFunc = func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
			return nvmlapi.ProcessDetailList{}, nvmlapi.ERROR_NOT_SUPPORTED
		}
	}
	if device.GetProcessUtilizationFunc == nil {
		device.GetProcessUtilizationFunc = func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_FOUND
		}
	}
	if device.GetProcessesUtilizationInfoFunc == nil {
		device.GetProcessesUtilizationInfoFunc = func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
			return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_SUPPORTED
		}
	}
	if device.GetSamplesFunc == nil {
		device.GetSamplesFunc = func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_SUPPORTED
		}
	}

	store := &kube.Store{}
	setUnexportedField(store, "mapper", process.NewMapper(cfg))
	setUnexportedField(store, "gpuContainers", map[types.UID]map[string]*model.GpuContainer{
		podUID: containers,
	})
	gmp := newTestGpuMetricsProvider()
	mc := NewMetricsCollector(store, cfg, gmp)

	return mc, gmp
}

func gatherSeriesByContainer(t *testing.T, vec *clientprom.GaugeVec) map[string]float64 {
	t.Helper()
	reg := clientprom.NewRegistry()
	reg.MustRegister(vec)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]float64)
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == gpuprom.LabelContainerId {
					out[lp.GetValue()] = m.GetGauge().GetValue()
				}
			}
		}
	}
	return out
}

func TestMpsIntraContainerNoDoubleCountAndUnavailableWithholds(t *testing.T) {
	const cidA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const gib = uint64(1024 * model.MiB)

	mpsClients := []nvmlapi.ProcessInfo{
		{Pid: 101, UsedGpuMemory: 4 * gib},
		{Pid: 102, UsedGpuMemory: 6 * gib},
	}
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			// Intra-container nvidia-cuda-mps-server rollup (10 GiB).
			return []nvmlapi.ProcessInfo{{Pid: 100, UsedGpuMemory: 10 * gib}}, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return mpsClients, nvmlapi.SUCCESS
		},
	}

	mc, gmp := newMpsAttributionTest(t, []mpsTestProc{
		{pid: 100, containerID: cidA, cmdline: []byte("/usr/bin/nvidia-cuda-mps-server\x00")},
		{pid: 101, containerID: cidA, cmdline: []byte("/usr/bin/python3\x00worker1.py\x00")},
		{pid: 102, containerID: cidA, cmdline: []byte("/usr/bin/python3\x00worker2.py\x00")},
	}, device)
	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
		)
	}

	// Both clients valid: sum is 4+6 = 10 GiB (server rollup NOT added -> never 20 GiB).
	run()
	got := gatherSeriesByContainer(t, gmp.MemoryBytes)
	if got[cidA] != float64(10*gib) {
		t.Fatalf("cidA MemoryBytes = %v, want %v (no server rollup double-count)", got[cidA], float64(10*gib))
	}

	// One client reports MaxUint64: container must be MemoryIncomplete & withheld (never 14 GiB!).
	mpsClients[1].UsedGpuMemory = math.MaxUint64
	run()
	got = gatherSeriesByContainer(t, gmp.MemoryBytes)
	if _, exists := got[cidA]; exists {
		t.Fatalf("cidA MemoryBytes with unavailable MPS client = %v, want withheld", got[cidA])
	}
}

func TestMpsSharedServerPodDoesNotMisattributeUntrackedClients(t *testing.T) {
	const (
		cidServer = "1111111111111111111111111111111111111111111111111111111111111111"
		cidClient = "2222222222222222222222222222222222222222222222222222222222222222"
		gib       = uint64(1024 * model.MiB)
	)

	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			// Shared MPS server pod reports 10 GiB rollup (4 GiB tracked client + 6 GiB untracked client).
			return []nvmlapi.ProcessInfo{{Pid: 200, UsedGpuMemory: 10 * gib}}, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{
				{Pid: 201, UsedGpuMemory: 4 * gib},
				{Pid: 202, UsedGpuMemory: 6 * gib}, // untracked host process
			}, nvmlapi.SUCCESS
		},
	}

	mc, gmp := newMpsAttributionTest(t, []mpsTestProc{
		{pid: 200, containerID: cidServer, cmdline: []byte("/usr/bin/nvidia-cuda-mps-server\x00")},
		{pid: 201, containerID: cidClient, cmdline: []byte("/usr/bin/python3\x00client.py\x00")},
		{pid: 202, containerID: "", cmdline: []byte("/usr/bin/python3\x00untracked.py\x00")},
	}, device)
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
	)

	got := gatherSeriesByContainer(t, gmp.MemoryBytes)
	if got[cidClient] != float64(4*gib) {
		t.Fatalf("client pod MemoryBytes = %v, want %v", got[cidClient], float64(4*gib))
	}
	if _, exists := got[cidServer]; exists {
		t.Fatalf("shared MPS server pod must not receive daemon rollup %v", got[cidServer])
	}
}

func TestMpsUnknownCmdlineIdentityMarksContainerIncomplete(t *testing.T) {
	const (
		cidClient  = "3333333333333333333333333333333333333333333333333333333333333333"
		cidUnknown = "4444444444444444444444444444444444444444444444444444444444444444"
		gib        = uint64(1024 * model.MiB)
	)

	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 300, UsedGpuMemory: 10 * gib}}, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 301, UsedGpuMemory: 4 * gib}}, nvmlapi.SUCCESS
		},
	}

	// pid 300 has unreadable/missing cmdline while MPS clients are active on the GPU -> must withhold.
	mc, gmp := newMpsAttributionTest(t, []mpsTestProc{
		{pid: 300, containerID: cidUnknown, cmdline: nil},
		{pid: 301, containerID: cidClient, cmdline: []byte("/usr/bin/python3\x00")},
	}, device)
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
	)

	got := gatherSeriesByContainer(t, gmp.MemoryBytes)
	if got[cidClient] != float64(4*gib) {
		t.Fatalf("cidClient MemoryBytes = %v, want %v", got[cidClient], float64(4*gib))
	}
	if _, exists := got[cidUnknown]; exists {
		t.Fatalf("container with unknown compute PID identity while MPS active must be withheld, got %v", got[cidUnknown])
	}
}

func TestProtectedMemoryModeAwareMpsAndPartialModeFailureWithholding(t *testing.T) {
	const (
		cidServer = "5555555555555555555555555555555555555555555555555555555555555555"
		cidClient = "6666666666666666666666666666666666666666666666666666666666666666"
	)

	mpsModeStatus := nvmlapi.SUCCESS
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 401, UsedGpuMemory: 4096}}, nvmlapi.SUCCESS
		},
	}

	mc, gmp := newMpsAttributionTest(t, []mpsTestProc{
		{pid: 400, containerID: cidServer, cmdline: []byte("/usr/bin/nvidia-cuda-mps-server\x00")},
		{pid: 401, containerID: cidClient, cmdline: []byte("/usr/bin/python3\x00")},
		{pid: 402, containerID: cidClient, cmdline: []byte("/usr/bin/python3\x00helper.py\x00")},
	}, device)
	mc.bridge = &fakeNvmlBridge{
		getDetailFn: func(_ string, mode uint32) ([]nvmlapi.ProcessDetail_v1, nvmlapi.Return) {
			switch nvmlapi.ProcessMode(mode) {
			case nvmlapi.PROCESS_MODE_COMPUTE:
				return []nvmlapi.ProcessDetail_v1{
					{Pid: 400, UsedGpuCcProtectedMemory: 1024}, // server daemon rollup -> ignored
					{Pid: 402, UsedGpuCcProtectedMemory: 128},  // non-daemon compute process in client container
				}, nvmlapi.SUCCESS
			case nvmlapi.PROCESS_MODE_GRAPHICS:
				return nil, nvmlapi.SUCCESS
			case nvmlapi.PROCESS_MODE_MPS:
				if mpsModeStatus != nvmlapi.SUCCESS {
					return nil, mpsModeStatus
				}
				return []nvmlapi.ProcessDetail_v1{
					{Pid: 401, UsedGpuCcProtectedMemory: 256}, // MPS client protected bytes
				}, nvmlapi.SUCCESS
			default:
				return nil, nvmlapi.ERROR_INVALID_ARGUMENT
			}
		},
	}

	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
		)
	}

	// All 3 modes succeed: cidClient gets 128 (compute) + 256 (MPS) = 384; server daemon rollup ignored.
	run()
	got := gatherSeriesByContainer(t, gmp.ProtectedMemoryBytes)
	if got[cidClient] != 384 {
		t.Fatalf("cidClient ProtectedMemoryBytes = %v, want 384", got[cidClient])
	}
	if _, exists := got[cidServer]; exists {
		t.Fatalf("server container must not receive protected daemon rollup %v", got[cidServer])
	}

	// MPS mode fails transiently while COMPUTE still returns 128: MUST withhold rather than publish partial 128!
	mpsModeStatus = nvmlapi.ERROR_UNKNOWN
	run()
	got = gatherSeriesByContainer(t, gmp.ProtectedMemoryBytes)
	if _, exists := got[cidClient]; exists {
		t.Fatalf("cidClient ProtectedMemoryBytes on partial mode failure = %v, want withheld", got[cidClient])
	}
}

func TestHopperConfidentialComputeProhibitsGraphicsAndMpsWithoutWithholdingCompute(t *testing.T) {
	const cidCC = "7777777777777777777777777777777777777777777777777777777777777777"
	const gib = uint64(1024 * model.MiB)

	device := &nvmlmock.Device{
		GetNameFunc: func() (string, nvmlapi.Return) { return "NVIDIA H100 80GB HBM3", nvmlapi.SUCCESS },
		GetAccountingModeFunc: func() (nvmlapi.EnableState, nvmlapi.Return) {
			return nvmlapi.FEATURE_DISABLED, nvmlapi.SUCCESS
		},
		GetMemoryInfo_v2Func: func() (nvmlapi.Memory_v2, nvmlapi.Return) {
			return nvmlapi.Memory_v2{Total: 80 * gib, Used: 4 * gib, Free: 76 * gib}, nvmlapi.SUCCESS
		},
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 501, UsedGpuMemory: 4 * gib}}, nvmlapi.SUCCESS
		},
		GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}

	mc, gmp := newMpsAttributionTest(t, []mpsTestProc{
		{pid: 501, containerID: cidCC, cmdline: []byte("/usr/bin/python3\x00cc_infer.py\x00")},
	}, device)

	modeCalls := make(map[nvmlapi.ProcessMode]int)
	mc.bridge = &fakeNvmlBridge{
		getDetailFn: func(_ string, mode uint32) ([]nvmlapi.ProcessDetail_v1, nvmlapi.Return) {
			pm := nvmlapi.ProcessMode(mode)
			modeCalls[pm]++
			switch pm {
			case nvmlapi.PROCESS_MODE_COMPUTE:
				return []nvmlapi.ProcessDetail_v1{
					{Pid: 501, UsedGpuMemory: 4 * gib, UsedGpuCcProtectedMemory: 2 * gib},
				}, nvmlapi.SUCCESS
			case nvmlapi.PROCESS_MODE_GRAPHICS:
				return nil, nvmlapi.ERROR_INVALID_ARGUMENT
			case nvmlapi.PROCESS_MODE_MPS:
				return nil, nvmlapi.ERROR_NO_PERMISSION
			default:
				return nil, nvmlapi.ERROR_INVALID_ARGUMENT
			}
		},
	}

	for i := 0; i < 3; i++ {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
		)
	}

	got := gatherSeriesByContainer(t, gmp.ProtectedMemoryBytes)
	if got[cidCC] != float64(2*gib) {
		t.Fatalf("Hopper CC ProtectedMemoryBytes = %v, want %v", got[cidCC], float64(2*gib))
	}
	// GRAPHICS and MPS modes must be memoized as unsupported after tick 0.
	if modeCalls[nvmlapi.PROCESS_MODE_GRAPHICS] != 1 || modeCalls[nvmlapi.PROCESS_MODE_MPS] != 1 {
		t.Fatalf("expected GRAPHICS and MPS detail modes to be memoized after 1 probe, got %+v", modeCalls)
	}
}

func TestZombieWorkerWithEmptyCmdlineAndPythonCommDoesNotWithholdActiveMpsGpu(t *testing.T) {
	const (
		cidMps     = "8888888888888888888888888888888888888888888888888888888888888888"
		cidPytorch = "9999999999999999999999999999999999999999999999999999999999999999"
		gib        = uint64(1024 * model.MiB)
	)
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{
				{Pid: 601, UsedGpuMemory: 12 * gib}, // live main worker
				{Pid: 602, UsedGpuMemory: 1 * gib},  // exiting zombie worker (0-byte cmdline, comm="python3\n")
			}, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 600, UsedGpuMemory: 4 * gib}}, nvmlapi.SUCCESS
		},
	}

	mc, gmp := newMpsAttributionTest(t, []mpsTestProc{
		{pid: 600, containerID: cidMps, cmdline: []byte("/usr/bin/python3\x00mps_client.py\x00")},
		{pid: 601, containerID: cidPytorch, cmdline: []byte("/usr/bin/python3\x00train.py\x00")},
		{pid: 602, containerID: cidPytorch, cmdline: []byte{}},
	}, device)
	// Populate /proc/602/comm as Linux kernel keeps for zombie (Z) tasks.
	commPath := filepath.Join(mc.cfg.HostProcMountPoint, "602", "comm")
	if err := os.WriteFile(commPath, []byte("python3\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
	)

	got := gatherSeriesByContainer(t, gmp.MemoryBytes)
	if got[cidPytorch] != float64(13*gib) {
		t.Fatalf("cidPytorch MemoryBytes with zombie worker = %v, want %v (not wiped out!)", got[cidPytorch], float64(13*gib))
	}
}

func TestSystemConfComputeDisabledSkipsProtectedMemoryQueries(t *testing.T) {
	const cidA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 701, UsedGpuMemory: 4096}}, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}

	mc, gmp := newMpsAttributionTest(t, []mpsTestProc{
		{pid: 701, containerID: cidA, cmdline: []byte("/usr/bin/python3\x00")},
	}, device)
	detailCalls := 0
	ccFeature := uint32(0)
	mc.bridge = &fakeNvmlBridge{
		getConfComputeStateFn: func() (nvmlapi.ConfComputeSystemState, nvmlapi.Return) {
			return nvmlapi.ConfComputeSystemState{CcFeature: ccFeature}, nvmlapi.SUCCESS
		},
		getDetailFn: func(string, uint32) ([]nvmlapi.ProcessDetail_v1, nvmlapi.Return) {
			detailCalls++
			return []nvmlapi.ProcessDetail_v1{{Pid: 701, UsedGpuCcProtectedMemory: 2048}}, nvmlapi.SUCCESS
		},
	}

	for i := 0; i < 3; i++ {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
		)
	}
	if detailCalls != 0 {
		t.Fatalf("GetRunningProcessDetailList calls when CC disabled (ccFeature=0) = %d, want 0", detailCalls)
	}
	if got := gatherSeriesByContainer(t, gmp.ProtectedMemoryBytes); len(got) != 0 {
		t.Fatalf("ProtectedMemoryBytes when CC disabled = %+v, want empty", got)
	}
}

func TestSharedMpsClientWithIdleOrActiveRegularProcessOmitsContainerUtil(t *testing.T) {
	const (
		cidServer = "1212121212121212121212121212121212121212121212121212121212121212"
		cidClient = "3434343434343434343434343434343434343434343434343434343434343434"
		gib       = uint64(1024 * model.MiB)
	)

	var utilSamples []nvmlapi.ProcessUtilizationSample
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{
				{Pid: 800, UsedGpuMemory: 10 * gib}, // shared nvidia-cuda-mps-server in cidServer
				{Pid: 802, UsedGpuMemory: 1 * gib},  // regular non-MPS process in cidClient
			}, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{
				{Pid: 801, UsedGpuMemory: 4 * gib}, // shared-MPS client in cidClient
			}, nvmlapi.SUCCESS
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return utilSamples, nvmlapi.SUCCESS
		},
	}

	mc, gmp := newMpsAttributionTest(t, []mpsTestProc{
		{pid: 800, containerID: cidServer, cmdline: []byte("/usr/bin/nvidia-cuda-mps-server\x00")},
		{pid: 801, containerID: cidClient, cmdline: []byte("/usr/bin/python3\x00mps_client.py\x00")},
		{pid: 802, containerID: cidClient, cmdline: []byte("/usr/bin/python3\x00regular_helper.py\x00")},
	}, device)
	mc.utilizationLastSeenByGpu["GPU-MPS-1"] = 1_000_000

	// Poll 1: shared MPS daemon is 70% busy, regular process 802 in cidClient is idle (absent from utilSamples),
	// and shared-MPS client 801 has no direct utilization record -> cidClient MUST NOT get an invented 0!
	utilSamples = []nvmlapi.ProcessUtilizationSample{
		{Pid: 800, TimeStamp: 2_000_000, SmUtil: 70, MemUtil: 35},
	}
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
	)

	mem := gatherSeriesByContainer(t, gmp.MemoryBytes)
	if mem[cidClient] != float64(5*gib) {
		t.Fatalf("cidClient MemoryBytes (4 GiB MPS + 1 GiB regular) = %v, want %v", mem[cidClient], float64(5*gib))
	}
	if sm := gatherCounterSeriesByContainer(t, gmp.SmUtil); len(sm) != 0 {
		t.Fatalf("SmUtil with shared-MPS client + idle regular process = %+v, want empty (no invented 0)", sm)
	}
	if memU := gatherCounterSeriesByContainer(t, gmp.MemoryUtil); len(memU) != 0 {
		t.Fatalf("MemoryUtil with shared-MPS client + idle regular process = %+v, want empty", memU)
	}

	// Poll 2: regular process 802 reports 10% SM while shared-MPS client 801 remains unattributed ->
	// incomplete container subtotal must still be withheld rather than undercounting as 10%!
	utilSamples = []nvmlapi.ProcessUtilizationSample{
		{Pid: 800, TimeStamp: 3_000_000, SmUtil: 70, MemUtil: 35},
		{Pid: 802, TimeStamp: 3_000_000, SmUtil: 10, MemUtil: 5},
	}
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
	)
	if sm := gatherCounterSeriesByContainer(t, gmp.SmUtil); len(sm) != 0 {
		t.Fatalf("SmUtil with shared-MPS client + active regular process = %+v, want withheld subtotal", sm)
	}
}

func TestConfComputeMultiGpuProtectedPcieSettingsKeepsProtectedScanEnabled(t *testing.T) {
	const cidA = "abababababababababababababababababababababababababababababababab"
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return []nvmlapi.ProcessInfo{{Pid: 901, UsedGpuMemory: 4096}}, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}

	mc, gmp := newMpsAttributionTest(t, []mpsTestProc{
		{pid: 901, containerID: cidA, cmdline: []byte("/usr/bin/python3\x00")},
	}, device)
	detailCalls := 0
	mc.bridge = &fakeNvmlBridge{
		getConfComputeStateFn: func() (nvmlapi.ConfComputeSystemState, nvmlapi.Return) {
			return nvmlapi.ConfComputeSystemState{CcFeature: 0}, nvmlapi.SUCCESS
		},
		getConfComputeSettingsFn: func() (nvmlapi.SystemConfComputeSettings, nvmlapi.Return) {
			return nvmlapi.SystemConfComputeSettings{
				CcFeature:    0,
				MultiGpuMode: 1, // NVML_CC_SYSTEM_MULTIGPU_PROTECTED_PCIE
			}, nvmlapi.SUCCESS
		},
		getDetailFn: func(string, uint32) ([]nvmlapi.ProcessDetail_v1, nvmlapi.Return) {
			detailCalls++
			return []nvmlapi.ProcessDetail_v1{{Pid: 901, UsedGpuCcProtectedMemory: 2048}}, nvmlapi.SUCCESS
		},
	}

	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
	)
	if detailCalls == 0 {
		t.Fatal("expected GetRunningProcessDetailList to remain enabled when MultiGpuMode=PROTECTED_PCIE")
	}
	if got := gatherSeriesByContainer(t, gmp.ProtectedMemoryBytes)[cidA]; got != 2048 {
		t.Fatalf("ProtectedMemoryBytes with MultiGpuMode=PROTECTED_PCIE = %v, want 2048", got)
	}
}

func TestRunningProcessScanInvalidatingErrorInvalidatesDeviceAndSkipsMetrics(t *testing.T) {
	const cidA = "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
	procRet := nvmlapi.SUCCESS
	utilCalls := 0
	device := &nvmlmock.Device{
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			if procRet != nvmlapi.SUCCESS {
				return nil, procRet
			}
			return []nvmlapi.ProcessInfo{{Pid: 951, UsedGpuMemory: 4096}}, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			utilCalls++
			return nil, nvmlapi.ERROR_NOT_FOUND
		},
	}

	mc, gmp := newMpsAttributionTest(t, []mpsTestProc{
		{pid: 951, containerID: cidA, cmdline: []byte("/usr/bin/python3\x00")},
	}, device)
	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return device, nvmlapi.SUCCESS },
		)
	}

	// Healthy poll publishes device capacity and container memory.
	run()
	if got := gatherSeriesByContainer(t, gmp.MemoryBytes)[cidA]; got != 4096 {
		t.Fatalf("healthy MemoryBytes = %v, want 4096", got)
	}
	if _, ok := gatherDeviceFamilies(t, gmp.DeviceCollector)[gpuprom.MetricDeviceMemoryTotalBytesName]; !ok {
		t.Fatal("expected device MemoryTotalBytes on healthy poll")
	}

	// Running-process query returning ERROR_RESET_REQUIRED must invalidate state immediately,
	// skip utilization queries on this tick, omit device capacity, and clear container memory gauges.
	utilBefore := utilCalls
	procRet = nvmlapi.ERROR_RESET_REQUIRED
	run()
	if utilCalls != utilBefore {
		t.Fatalf("GetProcessUtilization calls after process-scan ERROR_RESET_REQUIRED = %d, want 0",
			utilCalls-utilBefore)
	}
	if _, ok := gatherDeviceFamilies(t, gmp.DeviceCollector)[gpuprom.MetricDeviceMemoryTotalBytesName]; ok {
		t.Fatal("device MemoryTotalBytes must be omitted when running-process scan returns ERROR_RESET_REQUIRED")
	}
	if got := gatherSeriesByContainer(t, gmp.MemoryBytes); len(got) != 0 {
		t.Fatalf("container MemoryBytes after process-scan invalidation = %+v, want empty", got)
	}
	if got := gatherSeriesByContainer(t, gmp.MemoryTotalBytes); len(got) != 0 {
		t.Fatalf("container MemoryTotalBytes after process-scan invalidation = %+v, want empty", got)
	}
}
