// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

func TestCgoBridgeAbiLayoutsAndVersionsMatchGoNvml(t *testing.T) {
	layout := getBridgeAbiLayout()

	var sample nvml.ProcessUtilizationSample
	if layout.processUtilSampleSize != unsafe.Sizeof(sample) {
		t.Fatalf("ProcessUtilizationSample size = %d, want %d", layout.processUtilSampleSize, unsafe.Sizeof(sample))
	}

	var utilInfo nvml.ProcessUtilizationInfo_v1
	if layout.processUtilInfoSize != unsafe.Sizeof(utilInfo) {
		t.Fatalf("ProcessUtilizationInfo_v1 size = %d, want %d", layout.processUtilInfoSize, unsafe.Sizeof(utilInfo))
	}

	var utilInfos nvml.ProcessesUtilizationInfo
	if layout.processesUtilInfoSize != unsafe.Sizeof(utilInfos) {
		t.Fatalf("ProcessesUtilizationInfo size = %d, want %d", layout.processesUtilInfoSize, unsafe.Sizeof(utilInfos))
	}
	wantUtilVer := nvml.STRUCT_VERSION(utilInfos, 1)
	if layout.processesUtilInfoVersion != wantUtilVer {
		t.Fatalf("ProcessesUtilizationInfo version = 0x%x, want 0x%x", layout.processesUtilInfoVersion, wantUtilVer)
	}
	if layout.processesUtilInfoOffsetCount != unsafe.Offsetof(utilInfos.ProcessSamplesCount) ||
		layout.processesUtilInfoOffsetLastSeen != unsafe.Offsetof(utilInfos.LastSeenTimeStamp) ||
		layout.processesUtilInfoOffsetArray != unsafe.Offsetof(utilInfos.ProcUtilArray) {
		t.Fatalf("ProcessesUtilizationInfo field offsets mismatch: %+v", layout)
	}

	var detail nvml.ProcessDetail_v1
	if layout.processDetailSize != unsafe.Sizeof(detail) {
		t.Fatalf("ProcessDetail_v1 size = %d, want %d", layout.processDetailSize, unsafe.Sizeof(detail))
	}

	var detailList nvml.ProcessDetailList
	if layout.processDetailListSize != unsafe.Sizeof(detailList) {
		t.Fatalf("ProcessDetailList size = %d, want %d", layout.processDetailListSize, unsafe.Sizeof(detailList))
	}
	wantDetailVer := nvml.STRUCT_VERSION(detailList, 1)
	if layout.processDetailListVersion != wantDetailVer {
		t.Fatalf("ProcessDetailList version = 0x%x, want 0x%x", layout.processDetailListVersion, wantDetailVer)
	}
	if layout.processDetailListOffsetMode != unsafe.Offsetof(detailList.Mode) ||
		layout.processDetailListOffsetCount != unsafe.Offsetof(detailList.NumProcArrayEntries) ||
		layout.processDetailListOffsetArray != unsafe.Offsetof(detailList.ProcArray) {
		t.Fatalf("ProcessDetailList field offsets mismatch: %+v", layout)
	}

	var ccState nvml.ConfComputeSystemState
	if layout.confComputeStateSize != unsafe.Sizeof(ccState) {
		t.Fatalf("ConfComputeSystemState size = %d, want %d", layout.confComputeStateSize, unsafe.Sizeof(ccState))
	}
	if layout.confComputeStateOffsetEnv != unsafe.Offsetof(ccState.Environment) ||
		layout.confComputeStateOffsetFeature != unsafe.Offsetof(ccState.CcFeature) ||
		layout.confComputeStateOffsetDevTools != unsafe.Offsetof(ccState.DevToolsMode) {
		t.Fatalf("ConfComputeSystemState field offsets mismatch: %+v", layout)
	}
}

func TestCgoBridgeCompiledMockSharedLibrary(t *testing.T) {
	ccName := os.Getenv("CC")
	if ccName == "" {
		ccName = "gcc"
	}
	cc, err := exec.LookPath(ccName)
	if err != nil {
		t.Skipf("%s not available to compile mock libnvidia-ml shared library", ccName)
	}

	const mockSource = `
#include <stdint.h>
#include <string.h>

typedef void *nvmlDevice_t;
typedef uint32_t nvmlReturn_t;

#define NVML_SUCCESS 0U
#define NVML_ERROR_INVALID_ARGUMENT 2U
#define NVML_ERROR_INSUFFICIENT_SIZE 7U

typedef struct {
	uint32_t pid;
	uint64_t timeStamp;
	uint32_t smUtil;
	uint32_t memUtil;
	uint32_t encUtil;
	uint32_t decUtil;
} nvmlProcessUtilizationSample_t;

typedef struct {
	uint64_t timeStamp;
	uint32_t pid;
	uint32_t smUtil;
	uint32_t memUtil;
	uint32_t encUtil;
	uint32_t decUtil;
	uint32_t jpgUtil;
	uint32_t ofaUtil;
} nvmlProcessUtilizationInfo_v1_t;

typedef struct {
	uint32_t version;
	uint32_t processSamplesCount;
	uint64_t lastSeenTimeStamp;
	nvmlProcessUtilizationInfo_v1_t *procUtilArray;
} nvmlProcessesUtilizationInfo_v1_t;

typedef struct {
	uint32_t pid;
	uint64_t usedGpuMemory;
	uint32_t gpuInstanceId;
	uint32_t computeInstanceId;
	uint64_t usedGpuCcProtectedMemory;
} nvmlProcessDetail_v1_t;

typedef struct {
	uint32_t version;
	uint32_t mode;
	uint32_t numProcArrayEntries;
	nvmlProcessDetail_v1_t *procArray;
} nvmlProcessDetailList_v1_t;

typedef struct {
	uint32_t environment;
	uint32_t ccFeature;
	uint32_t devToolsMode;
} nvmlConfComputeSystemState_t;

typedef struct {
	uint32_t version;
	uint32_t environment;
	uint32_t ccFeature;
	uint32_t devToolsMode;
	uint32_t multiGpuMode;
} nvmlSystemConfComputeSettings_v1_t;

static int fake_device_sentinel = 42;
static int inline_boundary_device = 43;
static int heap_spill_device = 44;
static int util_resize_triggered = 0;
static int ext_resize_triggered = 0;

nvmlReturn_t nvmlSystemGetConfComputeState(nvmlConfComputeSystemState_t *state) {
	if (state == NULL) {
		return NVML_ERROR_INVALID_ARGUMENT;
	}
	state->environment = 2U;
	state->ccFeature = 1U;
	state->devToolsMode = 0U;
	return NVML_SUCCESS;
}

nvmlReturn_t nvmlSystemGetConfComputeSettings(nvmlSystemConfComputeSettings_v1_t *settings) {
	uint32_t expected_ver = (uint32_t)(sizeof(nvmlSystemConfComputeSettings_v1_t) | (1U << 24U));
	if (settings == NULL || settings->version != expected_ver) {
		return NVML_ERROR_INVALID_ARGUMENT;
	}
	settings->environment = 2U;
	settings->ccFeature = 1U;
	settings->devToolsMode = 0U;
	settings->multiGpuMode = 1U;
	return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetHandleByUUID(const char *uuid, nvmlDevice_t *device) {
	if (uuid == NULL) {
		return NVML_ERROR_INVALID_ARGUMENT;
	}
	if (strcmp(uuid, "GPU-MOCK-UUID") == 0) {
		*device = &fake_device_sentinel;
		return NVML_SUCCESS;
	}
	if (strcmp(uuid, "GPU-INLINE-24") == 0) {
		*device = &inline_boundary_device;
		return NVML_SUCCESS;
	}
	if (strcmp(uuid, "GPU-HEAP-40") == 0) {
		*device = &heap_spill_device;
		return NVML_SUCCESS;
	}
	return NVML_ERROR_INVALID_ARGUMENT;
}

nvmlReturn_t nvmlDeviceGetProcessUtilization(
	nvmlDevice_t device,
	nvmlProcessUtilizationSample_t *utilization,
	uint32_t *processSamplesCount,
	uint64_t lastSeenTimeStamp
) {
	if (processSamplesCount == NULL) {
		return NVML_ERROR_INVALID_ARGUMENT;
	}
	if (device == &inline_boundary_device || device == &heap_spill_device) {
		uint32_t n = (device == &inline_boundary_device) ? 24U : 40U;
		if (utilization == NULL || *processSamplesCount < n) {
			*processSamplesCount = n;
			return NVML_ERROR_INSUFFICIENT_SIZE;
		}
		for (uint32_t i = 0; i < n; i++) {
			utilization[i].pid = 1000U + i;
			utilization[i].timeStamp = lastSeenTimeStamp + 1000000ULL;
			utilization[i].smUtil = 50U;
		}
		*processSamplesCount = n;
		return NVML_SUCCESS;
	}
	if (device != &fake_device_sentinel) {
		return NVML_ERROR_INVALID_ARGUMENT;
	}
	if (utilization == NULL) {
		*processSamplesCount = 1;
		return NVML_ERROR_INSUFFICIENT_SIZE;
	}
	// Simulate a mid-read growth forcing the single bounded resize retry beyond inline capacity.
	if (!util_resize_triggered) {
		util_resize_triggered = 1;
		*processSamplesCount = 36;
		return NVML_ERROR_INSUFFICIENT_SIZE;
	}
	if (*processSamplesCount < 36) {
		*processSamplesCount = 36;
		return NVML_ERROR_INSUFFICIENT_SIZE;
	}
	utilization[0].pid = 101;
	utilization[0].timeStamp = lastSeenTimeStamp + 1000000ULL;
	utilization[0].smUtil = 44;
	utilization[0].memUtil = 22;
	utilization[0].encUtil = 11;
	utilization[0].decUtil = 5;
	*processSamplesCount = 1;
	return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetProcessesUtilizationInfo(
	nvmlDevice_t device,
	nvmlProcessesUtilizationInfo_v1_t *info
) {
	uint32_t expected_ver = (uint32_t)(sizeof(nvmlProcessesUtilizationInfo_v1_t) | (1U << 24U));
	if (info == NULL || info->version != expected_ver) {
		return NVML_ERROR_INVALID_ARGUMENT;
	}
	if (device == &inline_boundary_device || device == &heap_spill_device) {
		uint32_t n = (device == &inline_boundary_device) ? 24U : 40U;
		if (info->procUtilArray == NULL || info->processSamplesCount < n) {
			info->processSamplesCount = n;
			return NVML_ERROR_INSUFFICIENT_SIZE;
		}
		for (uint32_t i = 0; i < n; i++) {
			info->procUtilArray[i].pid = 2000U + i;
			info->procUtilArray[i].timeStamp = info->lastSeenTimeStamp + 500000ULL;
			info->procUtilArray[i].ofaUtil = 12U;
		}
		info->processSamplesCount = n;
		return NVML_SUCCESS;
	}
	if (device != &fake_device_sentinel) {
		return NVML_ERROR_INVALID_ARGUMENT;
	}
	if (info->procUtilArray == NULL) {
		info->processSamplesCount = 1;
		return NVML_ERROR_INSUFFICIENT_SIZE;
	}
	if (!ext_resize_triggered) {
		ext_resize_triggered = 1;
		info->processSamplesCount = 36;
		return NVML_ERROR_INSUFFICIENT_SIZE;
	}
	if (info->processSamplesCount < 36) {
		info->processSamplesCount = 36;
		return NVML_ERROR_INSUFFICIENT_SIZE;
	}
	info->procUtilArray[0].timeStamp = info->lastSeenTimeStamp + 500000ULL;
	info->procUtilArray[0].pid = 202;
	info->procUtilArray[0].smUtil = 33;
	info->procUtilArray[0].ofaUtil = 17;
	info->procUtilArray[0].jpgUtil = 9;
	info->processSamplesCount = 1;
	return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetRunningProcessDetailList(
	nvmlDevice_t device,
	nvmlProcessDetailList_v1_t *plist
) {
	uint32_t expected_ver = (uint32_t)(sizeof(nvmlProcessDetailList_v1_t) | (1U << 24U));
	if (plist == NULL || plist->version != expected_ver || plist->procArray == NULL) {
		return NVML_ERROR_INVALID_ARGUMENT;
	}
	if (device == &inline_boundary_device || device == &heap_spill_device) {
		uint32_t n = (device == &inline_boundary_device) ? 24U : 40U;
		if (plist->numProcArrayEntries < n) {
			plist->numProcArrayEntries = n;
			return NVML_ERROR_INSUFFICIENT_SIZE;
		}
		for (uint32_t i = 0; i < n; i++) {
			plist->procArray[i].pid = 3000U + i;
			plist->procArray[i].usedGpuMemory = 4096ULL;
			plist->procArray[i].usedGpuCcProtectedMemory = 2048ULL;
		}
		plist->numProcArrayEntries = n;
		return NVML_SUCCESS;
	}
	if (device != &fake_device_sentinel) {
		return NVML_ERROR_INVALID_ARGUMENT;
	}
	// Require resize retry on mode == 2 (MPS) when initial inline cap (32) is exceeded.
	if (plist->mode == 2 && plist->numProcArrayEntries < 36) {
		plist->numProcArrayEntries = 36;
		return NVML_ERROR_INSUFFICIENT_SIZE;
	}
	plist->procArray[0].pid = 300 + plist->mode;
	plist->procArray[0].usedGpuMemory = 4096;
	plist->procArray[0].usedGpuCcProtectedMemory = 1024 * (uint64_t)(plist->mode + 1);
	plist->numProcArrayEntries = 1;
	return NVML_SUCCESS;
}
`
	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "mock_nvml.c")
	soPath := filepath.Join(tmpDir, "libmock_nvml.so")
	if err := os.WriteFile(srcPath, []byte(mockSource), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(cc, "-shared", "-fPIC", "-O2", "-o", soPath, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile mock .so: %v\n%s", err, string(out))
	}

	dlHandle := openSharedLibraryLocal(soPath)
	if dlHandle == nil {
		t.Fatalf("dlopen(%s) failed", soPath)
	}
	defer closeSharedLibrary(dlHandle)

	bridge := newNvmlBridgeFromHandle(dlHandle)

	// 1. GetProcessUtilization: verifies handle resolution, lastSeenTs forwarding, and resize retry.
	samples, ret := bridge.GetProcessUtilization("GPU-MOCK-UUID", 5_000_000)
	if ret != nvml.SUCCESS {
		t.Fatalf("GetProcessUtilization ret = %v, want SUCCESS", ret)
	}
	if len(samples) != 1 || samples[0].Pid != 101 || samples[0].TimeStamp != 6_000_000 || samples[0].SmUtil != 44 {
		t.Fatalf("unexpected ProcessUtilization samples: %+v", samples)
	}

	// 2. GetProcessesUtilizationInfo: verifies version macro, lastSeenTimeStamp forwarding, and resize retry.
	infos, ret := bridge.GetProcessesUtilizationInfo("GPU-MOCK-UUID", 7_000_000)
	if ret != nvml.SUCCESS {
		t.Fatalf("GetProcessesUtilizationInfo ret = %v, want SUCCESS", ret)
	}
	if len(infos) != 1 || infos[0].Pid != 202 || infos[0].TimeStamp != 7_500_000 ||
		infos[0].OfaUtil != 17 || infos[0].JpgUtil != 9 {
		t.Fatalf("unexpected ProcessesUtilizationInfo: %+v", infos)
	}

	// 3. GetRunningProcessDetailList: verifies mode propagation (MPS=2) and resize retry.
	details, ret := bridge.GetRunningProcessDetailList("GPU-MOCK-UUID", uint32(nvml.PROCESS_MODE_MPS))
	if ret != nvml.SUCCESS {
		t.Fatalf("GetRunningProcessDetailList ret = %v, want SUCCESS", ret)
	}
	if len(details) != 1 || details[0].Pid != 302 || details[0].UsedGpuCcProtectedMemory != 3072 {
		t.Fatalf("unexpected ProcessDetailList: %+v", details)
	}

	// 4. Verify 17..32 inline boundary (zero C-heap allocs), >32 heap spill, and SystemGetConfComputeState.
	verifyBridgeInlineHeapAndConfCompute(t, bridge)

	// 5. Reset clears cached handles and resolved symbol pointers, and subsequent calls re-resolve cleanly.
	verifyBridgeReset(t, bridge)

	// 6. Unknown UUID returns NVML error cleanly.
	if _, ret := bridge.GetProcessUtilization("GPU-MISSING", 0); ret != nvml.ERROR_INVALID_ARGUMENT {
		t.Fatalf("missing UUID ret = %v, want ERROR_INVALID_ARGUMENT", ret)
	}
}

func verifyBridgeReset(t *testing.T, bridge *cgoNvmlBridge) {
	t.Helper()
	bridge.Reset()
	bridge.mu.Lock()
	cleared := len(bridge.handlesByUUID) == 0 &&
		!bridge.symbolsResolved &&
		bridge.fnGetHandleByUUID == nil &&
		bridge.fnGetProcessUtil == nil &&
		bridge.fnGetProcessesUtilInfo == nil &&
		bridge.fnGetRunningProcDetails == nil &&
		bridge.fnGetConfComputeState == nil &&
		bridge.fnGetConfComputeSettings == nil
	bridge.mu.Unlock()
	if !cleared {
		t.Fatalf("bridge.Reset() did not clear cached handles and symbol pointers")
	}

	samples, ret := bridge.GetProcessUtilization("GPU-MOCK-UUID", 5_000_000)
	if ret != nvml.SUCCESS || len(samples) != 1 || samples[0].Pid != 101 {
		t.Fatalf("post-Reset GetProcessUtilization = (%+v, %v), want pid 101 SUCCESS", samples, ret)
	}
	verifyBridgeConfCompute(t, bridge)
}

func verifyBridgeInlineHeapAndConfCompute(t *testing.T, bridge *cgoNvmlBridge) {
	t.Helper()
	// Boundary count = 24 (in 17..32) MUST stay entirely in inlineBuf (usedHeap == false, zero C-heap allocs).
	s24, usedHeap, ret := bridge.getProcessUtilizationInternal("GPU-INLINE-24", 1_000_000)
	if ret != nvml.SUCCESS || usedHeap || len(s24) != 24 || s24[23].Pid != 1023 {
		t.Fatalf("count=24 GetProcessUtilization: ret=%v usedHeap=%v len=%d", ret, usedHeap, len(s24))
	}
	i24, usedHeap, ret := bridge.getProcessesUtilizationInfoInternal("GPU-INLINE-24", 1_000_000)
	if ret != nvml.SUCCESS || usedHeap || len(i24) != 24 || i24[23].Pid != 2023 {
		t.Fatalf("count=24 GetProcessesUtilizationInfo: ret=%v usedHeap=%v len=%d", ret, usedHeap, len(i24))
	}
	d24, usedHeap, ret := bridge.getRunningProcessDetailListInternal("GPU-INLINE-24", 0)
	if ret != nvml.SUCCESS || usedHeap || len(d24) != 24 || d24[23].Pid != 3023 {
		t.Fatalf("count=24 GetRunningProcessDetailList: ret=%v usedHeap=%v len=%d", ret, usedHeap, len(d24))
	}

	// Count = 40 (> 32) spills cleanly to C heap (usedHeap == true) and frees properly.
	s40, usedHeap, ret := bridge.getProcessUtilizationInternal("GPU-HEAP-40", 1_000_000)
	if ret != nvml.SUCCESS || !usedHeap || len(s40) != 40 || s40[39].Pid != 1039 {
		t.Fatalf("count=40 GetProcessUtilization: ret=%v usedHeap=%v len=%d", ret, usedHeap, len(s40))
	}
	i40, usedHeap, ret := bridge.getProcessesUtilizationInfoInternal("GPU-HEAP-40", 1_000_000)
	if ret != nvml.SUCCESS || !usedHeap || len(i40) != 40 || i40[39].Pid != 2039 {
		t.Fatalf("count=40 GetProcessesUtilizationInfo: ret=%v usedHeap=%v len=%d", ret, usedHeap, len(i40))
	}
	d40, usedHeap, ret := bridge.getRunningProcessDetailListInternal("GPU-HEAP-40", 0)
	if ret != nvml.SUCCESS || !usedHeap || len(d40) != 40 || d40[39].Pid != 3039 {
		t.Fatalf("count=40 GetRunningProcessDetailList: ret=%v usedHeap=%v len=%d", ret, usedHeap, len(d40))
	}

	verifyBridgeConfCompute(t, bridge)
}

func verifyBridgeConfCompute(t *testing.T, bridge *cgoNvmlBridge) {
	t.Helper()
	ccState, ret := bridge.GetSystemConfComputeState()
	if ret != nvml.SUCCESS || ccState.Environment != 2 || ccState.CcFeature != 1 || ccState.DevToolsMode != 0 {
		t.Fatalf("GetSystemConfComputeState = (%+v, %v), want ({2 1 0}, SUCCESS)", ccState, ret)
	}
	ccSettings, ret := bridge.GetSystemConfComputeSettings()
	if ret != nvml.SUCCESS || ccSettings.Environment != 2 || ccSettings.CcFeature != 1 || ccSettings.MultiGpuMode != 1 {
		t.Fatalf("GetSystemConfComputeSettings = (%+v, %v), want MultiGpuMode=1 SUCCESS", ccSettings, ret)
	}
}

func TestCgoBridgeMissingSymbolsReturnFunctionNotFound(t *testing.T) {
	// Default handle in test process has no libnvidia-ml loaded -> clean ERROR_FUNCTION_NOT_FOUND fallback.
	bridge := newDefaultNvmlBridge()
	if _, ret := bridge.GetProcessUtilization("GPU-NONE", 0); ret != nvml.ERROR_FUNCTION_NOT_FOUND {
		t.Fatalf("GetProcessUtilization without libnvidia-ml = %v, want ERROR_FUNCTION_NOT_FOUND", ret)
	}
	if _, ret := bridge.GetProcessesUtilizationInfo("GPU-NONE", 0); ret != nvml.ERROR_FUNCTION_NOT_FOUND {
		t.Fatalf("GetProcessesUtilizationInfo without libnvidia-ml = %v, want ERROR_FUNCTION_NOT_FOUND", ret)
	}
	if _, ret := bridge.GetRunningProcessDetailList("GPU-NONE", 0); ret != nvml.ERROR_FUNCTION_NOT_FOUND {
		t.Fatalf("GetRunningProcessDetailList without libnvidia-ml = %v, want ERROR_FUNCTION_NOT_FOUND", ret)
	}
	if _, ret := bridge.GetSystemConfComputeState(); ret != nvml.ERROR_FUNCTION_NOT_FOUND {
		t.Fatalf("GetSystemConfComputeState without libnvidia-ml = %v, want ERROR_FUNCTION_NOT_FOUND", ret)
	}
	if _, ret := bridge.GetSystemConfComputeSettings(); ret != nvml.ERROR_FUNCTION_NOT_FOUND {
		t.Fatalf("GetSystemConfComputeSettings without libnvidia-ml = %v, want ERROR_FUNCTION_NOT_FOUND", ret)
	}
}
