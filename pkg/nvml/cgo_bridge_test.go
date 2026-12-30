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

static int fake_device_sentinel = 42;
static int util_resize_triggered = 0;
static int ext_resize_triggered = 0;

nvmlReturn_t nvmlDeviceGetHandleByUUID(const char *uuid, nvmlDevice_t *device) {
	if (uuid == NULL || strcmp(uuid, "GPU-MOCK-UUID") != 0) {
		return NVML_ERROR_INVALID_ARGUMENT;
	}
	*device = &fake_device_sentinel;
	return NVML_SUCCESS;
}

nvmlReturn_t nvmlDeviceGetProcessUtilization(
	nvmlDevice_t device,
	nvmlProcessUtilizationSample_t *utilization,
	uint32_t *processSamplesCount,
	uint64_t lastSeenTimeStamp
) {
	if (device != &fake_device_sentinel || processSamplesCount == NULL) {
		return NVML_ERROR_INVALID_ARGUMENT;
	}
	if (utilization == NULL) {
		*processSamplesCount = 1;
		return NVML_ERROR_INSUFFICIENT_SIZE;
	}
	// Simulate a mid-read growth forcing the single bounded resize retry.
	if (!util_resize_triggered) {
		util_resize_triggered = 1;
		*processSamplesCount = 20;
		return NVML_ERROR_INSUFFICIENT_SIZE;
	}
	if (*processSamplesCount < 20) {
		*processSamplesCount = 20;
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
	if (device != &fake_device_sentinel || info == NULL || info->version != expected_ver) {
		return NVML_ERROR_INVALID_ARGUMENT;
	}
	if (info->procUtilArray == NULL) {
		info->processSamplesCount = 1;
		return NVML_ERROR_INSUFFICIENT_SIZE;
	}
	if (!ext_resize_triggered) {
		ext_resize_triggered = 1;
		info->processSamplesCount = 24;
		return NVML_ERROR_INSUFFICIENT_SIZE;
	}
	if (info->processSamplesCount < 24) {
		info->processSamplesCount = 24;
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
	if (device != &fake_device_sentinel || plist == NULL || plist->version != expected_ver || plist->procArray == NULL) {
		return NVML_ERROR_INVALID_ARGUMENT;
	}
	// Require resize retry on mode == 2 (MPS) when initial cap is 16.
	if (plist->mode == 2 && plist->numProcArrayEntries < 18) {
		plist->numProcArrayEntries = 18;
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

	// 4. Unknown UUID returns NVML error cleanly.
	if _, ret := bridge.GetProcessUtilization("GPU-MISSING", 0); ret != nvml.ERROR_INVALID_ARGUMENT {
		t.Fatalf("missing UUID ret = %v, want ERROR_INVALID_ARGUMENT", ret)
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
}
