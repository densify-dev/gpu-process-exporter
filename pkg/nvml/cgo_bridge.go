// SPDX-License-Identifier: Apache-2.0

package nvml

/*
#cgo linux LDFLAGS: -ldl

#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>
#include <stddef.h>
#include <string.h>

typedef void *bridge_nvml_device_t;
typedef uint32_t bridge_nvml_return_t;

#define BRIDGE_NVML_SUCCESS                  0U
#define BRIDGE_NVML_ERROR_INSUFFICIENT_SIZE  7U
#define BRIDGE_NVML_ERROR_MEMORY             10U
#define BRIDGE_NVML_ERROR_FUNCTION_NOT_FOUND 13U
#define BRIDGE_MIN_HEADROOM                  16U
#define BRIDGE_INLINE_CAP                    32U
#define BRIDGE_MAX_PROCESS_ENTRIES           4096U

typedef struct {
	uint32_t pid;
	uint64_t timeStamp;
	uint32_t smUtil;
	uint32_t memUtil;
	uint32_t encUtil;
	uint32_t decUtil;
} bridge_nvml_process_util_sample_t;

typedef struct {
	uint64_t timeStamp;
	uint32_t pid;
	uint32_t smUtil;
	uint32_t memUtil;
	uint32_t encUtil;
	uint32_t decUtil;
	uint32_t jpgUtil;
	uint32_t ofaUtil;
} bridge_nvml_process_util_info_v1_t;

typedef struct {
	uint32_t version;
	uint32_t processSamplesCount;
	uint64_t lastSeenTimeStamp;
	bridge_nvml_process_util_info_v1_t *procUtilArray;
} bridge_nvml_processes_util_info_v1_t;

typedef struct {
	uint32_t pid;
	uint64_t usedGpuMemory;
	uint32_t gpuInstanceId;
	uint32_t computeInstanceId;
	uint64_t usedGpuCcProtectedMemory;
} bridge_nvml_process_detail_v1_t;

typedef struct {
	uint32_t version;
	uint32_t mode;
	uint32_t numProcArrayEntries;
	bridge_nvml_process_detail_v1_t *procArray;
} bridge_nvml_process_detail_list_v1_t;

typedef struct {
	uint32_t environment;
	uint32_t ccFeature;
	uint32_t devToolsMode;
} bridge_nvml_conf_compute_system_state_t;

typedef struct {
	uint32_t version;
	uint32_t environment;
	uint32_t ccFeature;
	uint32_t devToolsMode;
	uint32_t multiGpuMode;
} bridge_nvml_system_conf_compute_settings_v1_t;

typedef bridge_nvml_return_t (*fn_get_handle_by_uuid_t)(const char *, bridge_nvml_device_t *);
typedef bridge_nvml_return_t (*fn_get_system_conf_compute_state_t)(
	bridge_nvml_conf_compute_system_state_t *
);
typedef bridge_nvml_return_t (*fn_get_system_conf_compute_settings_t)(
	bridge_nvml_system_conf_compute_settings_v1_t *
);
typedef bridge_nvml_return_t (*fn_get_process_util_t)(
	bridge_nvml_device_t,
	bridge_nvml_process_util_sample_t *,
	uint32_t *,
	uint64_t
);
typedef bridge_nvml_return_t (*fn_get_processes_util_info_t)(
	bridge_nvml_device_t,
	bridge_nvml_processes_util_info_v1_t *
);
typedef bridge_nvml_return_t (*fn_get_running_process_detail_list_t)(
	bridge_nvml_device_t,
	bridge_nvml_process_detail_list_v1_t *
);

static uint32_t bridge_processes_util_info_v1_version(void) {
	return (uint32_t)(sizeof(bridge_nvml_processes_util_info_v1_t) | (1U << 24U));
}

static uint32_t bridge_process_detail_list_v1_version(void) {
	return (uint32_t)(sizeof(bridge_nvml_process_detail_list_v1_t) | (1U << 24U));
}

static uint32_t bridge_system_conf_compute_settings_v1_version(void) {
	return (uint32_t)(sizeof(bridge_nvml_system_conf_compute_settings_v1_t) | (1U << 24U));
}

static size_t bridge_offset_util_count(void) {
	return offsetof(bridge_nvml_processes_util_info_v1_t, processSamplesCount);
}
static size_t bridge_offset_util_last_seen(void) {
	return offsetof(bridge_nvml_processes_util_info_v1_t, lastSeenTimeStamp);
}
static size_t bridge_offset_util_array(void) {
	return offsetof(bridge_nvml_processes_util_info_v1_t, procUtilArray);
}
static size_t bridge_offset_detail_mode(void) {
	return offsetof(bridge_nvml_process_detail_list_v1_t, mode);
}
static size_t bridge_offset_detail_count(void) {
	return offsetof(bridge_nvml_process_detail_list_v1_t, numProcArrayEntries);
}
static size_t bridge_offset_detail_array(void) {
	return offsetof(bridge_nvml_process_detail_list_v1_t, procArray);
}
static size_t bridge_offset_cc_env(void) {
	return offsetof(bridge_nvml_conf_compute_system_state_t, environment);
}
static size_t bridge_offset_cc_feature(void) {
	return offsetof(bridge_nvml_conf_compute_system_state_t, ccFeature);
}
static size_t bridge_offset_cc_devtools(void) {
	return offsetof(bridge_nvml_conf_compute_system_state_t, devToolsMode);
}

static uint32_t bridge_cap_with_headroom(uint32_t needed) {
	uint64_t cap = (uint64_t)needed * 2ULL;
	if (cap < BRIDGE_MIN_HEADROOM) {
		cap = BRIDGE_MIN_HEADROOM;
	}
	if (cap > BRIDGE_MAX_PROCESS_ENTRIES) {
		cap = BRIDGE_MAX_PROCESS_ENTRIES;
	}
	return (uint32_t)cap;
}

static void *bridge_dlopen_local(const char *path) {
	return dlopen(path, RTLD_NOW | RTLD_LOCAL);
}

static void bridge_dlclose(void *handle) {
	if (handle != NULL) {
		dlclose(handle);
	}
}

static void *bridge_resolve_symbol(void *dl_handle, const char *name) {
	if (dl_handle == NULL) {
		return dlsym(RTLD_DEFAULT, name);
	}
	return dlsym(dl_handle, name);
}

static bridge_nvml_return_t bridge_get_handle_by_uuid(
	void *fn_ptr,
	const char *uuid,
	bridge_nvml_device_t *out_dev
) {
	if (fn_ptr == NULL) {
		return BRIDGE_NVML_ERROR_FUNCTION_NOT_FOUND;
	}
	fn_get_handle_by_uuid_t fn = (fn_get_handle_by_uuid_t)fn_ptr;
	return fn(uuid, out_dev);
}

static bridge_nvml_return_t bridge_get_system_conf_compute_state(
	void *fn_ptr,
	bridge_nvml_conf_compute_system_state_t *out_state
) {
	if (fn_ptr == NULL || out_state == NULL) {
		return BRIDGE_NVML_ERROR_FUNCTION_NOT_FOUND;
	}
	memset(out_state, 0, sizeof(*out_state));
	fn_get_system_conf_compute_state_t fn = (fn_get_system_conf_compute_state_t)fn_ptr;
	return fn(out_state);
}

static bridge_nvml_return_t bridge_get_system_conf_compute_settings(
	void *fn_ptr,
	bridge_nvml_system_conf_compute_settings_v1_t *out_settings
) {
	if (fn_ptr == NULL || out_settings == NULL) {
		return BRIDGE_NVML_ERROR_FUNCTION_NOT_FOUND;
	}
	memset(out_settings, 0, sizeof(*out_settings));
	out_settings->version = bridge_system_conf_compute_settings_v1_version();
	fn_get_system_conf_compute_settings_t fn = (fn_get_system_conf_compute_settings_t)fn_ptr;
	return fn(out_settings);
}

static bridge_nvml_return_t bridge_get_process_utilization(
	void *fn_ptr,
	bridge_nvml_device_t dev,
	uint64_t last_seen_ts,
	bridge_nvml_process_util_sample_t *inline_buf,
	uint32_t inline_cap,
	bridge_nvml_process_util_sample_t **out_heap,
	uint32_t *out_count
) {
	*out_heap = NULL;
	*out_count = 0;
	if (fn_ptr == NULL) {
		return BRIDGE_NVML_ERROR_FUNCTION_NOT_FOUND;
	}
	fn_get_process_util_t fn = (fn_get_process_util_t)fn_ptr;

	uint32_t count = 0;
	bridge_nvml_return_t ret = fn(dev, NULL, &count, last_seen_ts);
	if (ret != BRIDGE_NVML_ERROR_INSUFFICIENT_SIZE) {
		return ret;
	}
	if (count == 0) {
		return BRIDGE_NVML_SUCCESS;
	}

	uint32_t cap = (inline_buf != NULL && count <= inline_cap)
		? inline_cap
		: bridge_cap_with_headroom(count);
	for (int attempt = 0; attempt < 2; attempt++) {
		int use_inline = (inline_buf != NULL && cap <= inline_cap);
		bridge_nvml_process_util_sample_t *buf = inline_buf;
		if (use_inline) {
			memset(inline_buf, 0, (size_t)cap * sizeof(bridge_nvml_process_util_sample_t));
		} else {
			buf = (bridge_nvml_process_util_sample_t *)calloc(cap, sizeof(bridge_nvml_process_util_sample_t));
			if (buf == NULL) {
				return BRIDGE_NVML_ERROR_MEMORY;
			}
		}

		uint32_t req = cap;
		ret = fn(dev, buf, &req, last_seen_ts);
		if (ret == BRIDGE_NVML_SUCCESS) {
			uint32_t got = req > cap ? cap : req;
			if (!use_inline) {
				if (inline_buf != NULL && got <= inline_cap) {
					if (got > 0) {
						memcpy(inline_buf, buf, (size_t)got * sizeof(bridge_nvml_process_util_sample_t));
					}
					free(buf);
				} else {
					*out_heap = buf;
				}
			}
			*out_count = got;
			return BRIDGE_NVML_SUCCESS;
		}
		if (!use_inline) {
			free(buf);
		}
		if (ret != BRIDGE_NVML_ERROR_INSUFFICIENT_SIZE || cap >= BRIDGE_MAX_PROCESS_ENTRIES) {
			return ret;
		}
		uint32_t next_needed = req > cap ? req : cap;
		cap = bridge_cap_with_headroom(next_needed);
	}
	return ret;
}

static bridge_nvml_return_t bridge_get_processes_utilization_info(
	void *fn_ptr,
	bridge_nvml_device_t dev,
	uint64_t last_seen_ts,
	bridge_nvml_process_util_info_v1_t *inline_buf,
	uint32_t inline_cap,
	bridge_nvml_process_util_info_v1_t **out_heap,
	uint32_t *out_count
) {
	*out_heap = NULL;
	*out_count = 0;
	if (fn_ptr == NULL) {
		return BRIDGE_NVML_ERROR_FUNCTION_NOT_FOUND;
	}
	fn_get_processes_util_info_t fn = (fn_get_processes_util_info_t)fn_ptr;

	bridge_nvml_processes_util_info_v1_t probe;
	memset(&probe, 0, sizeof(probe));
	probe.version = bridge_processes_util_info_v1_version();
	probe.lastSeenTimeStamp = last_seen_ts;

	bridge_nvml_return_t ret = fn(dev, &probe);
	if (ret != BRIDGE_NVML_ERROR_INSUFFICIENT_SIZE) {
		return ret;
	}
	if (probe.processSamplesCount == 0) {
		return BRIDGE_NVML_SUCCESS;
	}

	uint32_t cap = (inline_buf != NULL && probe.processSamplesCount <= inline_cap)
		? inline_cap
		: bridge_cap_with_headroom(probe.processSamplesCount);
	for (int attempt = 0; attempt < 2; attempt++) {
		int use_inline = (inline_buf != NULL && cap <= inline_cap);
		bridge_nvml_process_util_info_v1_t *buf = inline_buf;
		if (use_inline) {
			memset(inline_buf, 0, (size_t)cap * sizeof(bridge_nvml_process_util_info_v1_t));
		} else {
			buf = (bridge_nvml_process_util_info_v1_t *)calloc(cap, sizeof(bridge_nvml_process_util_info_v1_t));
			if (buf == NULL) {
				return BRIDGE_NVML_ERROR_MEMORY;
			}
		}

		bridge_nvml_processes_util_info_v1_t req;
		memset(&req, 0, sizeof(req));
		req.version = bridge_processes_util_info_v1_version();
		req.processSamplesCount = cap;
		req.lastSeenTimeStamp = last_seen_ts;
		req.procUtilArray = buf;

		ret = fn(dev, &req);
		if (ret == BRIDGE_NVML_SUCCESS) {
			uint32_t got = req.processSamplesCount > cap ? cap : req.processSamplesCount;
			if (!use_inline) {
				if (inline_buf != NULL && got <= inline_cap) {
					if (got > 0) {
						memcpy(inline_buf, buf, (size_t)got * sizeof(bridge_nvml_process_util_info_v1_t));
					}
					free(buf);
				} else {
					*out_heap = buf;
				}
			}
			*out_count = got;
			return BRIDGE_NVML_SUCCESS;
		}
		if (!use_inline) {
			free(buf);
		}
		if (ret != BRIDGE_NVML_ERROR_INSUFFICIENT_SIZE || cap >= BRIDGE_MAX_PROCESS_ENTRIES) {
			return ret;
		}
		uint32_t next_needed = req.processSamplesCount > cap ? req.processSamplesCount : cap;
		cap = bridge_cap_with_headroom(next_needed);
	}
	return ret;
}

static bridge_nvml_return_t bridge_get_running_process_detail_list(
	void *fn_ptr,
	bridge_nvml_device_t dev,
	uint32_t mode,
	bridge_nvml_process_detail_v1_t *inline_buf,
	uint32_t inline_cap,
	bridge_nvml_process_detail_v1_t **out_heap,
	uint32_t *out_count
) {
	*out_heap = NULL;
	*out_count = 0;
	if (fn_ptr == NULL) {
		return BRIDGE_NVML_ERROR_FUNCTION_NOT_FOUND;
	}
	fn_get_running_process_detail_list_t fn = (fn_get_running_process_detail_list_t)fn_ptr;

	uint32_t cap = (inline_buf != NULL && inline_cap >= BRIDGE_MIN_HEADROOM)
		? inline_cap
		: BRIDGE_MIN_HEADROOM;
	bridge_nvml_return_t ret = BRIDGE_NVML_SUCCESS;
	for (int attempt = 0; attempt < 2; attempt++) {
		int use_inline = (inline_buf != NULL && cap <= inline_cap);
		bridge_nvml_process_detail_v1_t *buf = inline_buf;
		if (use_inline) {
			memset(inline_buf, 0, (size_t)cap * sizeof(bridge_nvml_process_detail_v1_t));
		} else {
			buf = (bridge_nvml_process_detail_v1_t *)calloc(cap, sizeof(bridge_nvml_process_detail_v1_t));
			if (buf == NULL) {
				return BRIDGE_NVML_ERROR_MEMORY;
			}
		}

		bridge_nvml_process_detail_list_v1_t plist;
		memset(&plist, 0, sizeof(plist));
		plist.version = bridge_process_detail_list_v1_version();
		plist.mode = mode;
		plist.numProcArrayEntries = cap;
		plist.procArray = buf;

		ret = fn(dev, &plist);
		if (ret == BRIDGE_NVML_SUCCESS) {
			uint32_t got = plist.numProcArrayEntries > cap ? cap : plist.numProcArrayEntries;
			if (!use_inline) {
				if (inline_buf != NULL && got <= inline_cap) {
					if (got > 0) {
						memcpy(inline_buf, buf, (size_t)got * sizeof(bridge_nvml_process_detail_v1_t));
					}
					free(buf);
				} else {
					*out_heap = buf;
				}
			}
			*out_count = got;
			return BRIDGE_NVML_SUCCESS;
		}
		if (!use_inline) {
			free(buf);
		}
		if (ret != BRIDGE_NVML_ERROR_INSUFFICIENT_SIZE || cap >= BRIDGE_MAX_PROCESS_ENTRIES) {
			return ret;
		}
		uint32_t next_needed = plist.numProcArrayEntries > cap ? plist.numProcArrayEntries : cap;
		cap = bridge_cap_with_headroom(next_needed);
	}
	return ret;
}
*/
import "C"

import (
	"sync"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

const bridgeInlineBufferCap = 32

type nvmlBridge interface {
	GetProcessUtilization(uuid string, lastSeenTs uint64) ([]nvml.ProcessUtilizationSample, nvml.Return)
	GetProcessesUtilizationInfo(uuid string, lastSeenTs uint64) ([]nvml.ProcessUtilizationInfo_v1, nvml.Return)
	GetRunningProcessDetailList(uuid string, mode uint32) ([]nvml.ProcessDetail_v1, nvml.Return)
	GetSystemConfComputeState() (nvml.ConfComputeSystemState, nvml.Return)
	GetSystemConfComputeSettings() (nvml.SystemConfComputeSettings, nvml.Return)
	InvalidateHandle(uuid string)
	Reset()
}

type cgoNvmlBridge struct {
	mu                       sync.Mutex
	dlHandle                 unsafe.Pointer
	symbolsResolved          bool
	fnGetHandleByUUID        unsafe.Pointer
	fnGetProcessUtil         unsafe.Pointer
	fnGetProcessesUtilInfo   unsafe.Pointer
	fnGetRunningProcDetails  unsafe.Pointer
	fnGetConfComputeState    unsafe.Pointer
	fnGetConfComputeSettings unsafe.Pointer
	handlesByUUID            map[string]C.bridge_nvml_device_t
}

func newDefaultNvmlBridge() *cgoNvmlBridge {
	return &cgoNvmlBridge{
		handlesByUUID: make(map[string]C.bridge_nvml_device_t),
	}
}

func newNvmlBridgeFromHandle(dlHandle unsafe.Pointer) *cgoNvmlBridge {
	return &cgoNvmlBridge{
		dlHandle:      dlHandle,
		handlesByUUID: make(map[string]C.bridge_nvml_device_t),
	}
}

func openSharedLibraryLocal(path string) unsafe.Pointer {
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))
	return C.bridge_dlopen_local(cPath)
}

func closeSharedLibrary(handle unsafe.Pointer) {
	if handle != nil {
		C.bridge_dlclose(handle)
	}
}

func (b *cgoNvmlBridge) resolveSymbolsLocked() {
	if b.symbolsResolved {
		return
	}
	b.symbolsResolved = true
	b.fnGetHandleByUUID = resolveCgoSymbol(b.dlHandle, "nvmlDeviceGetHandleByUUID")
	b.fnGetProcessUtil = resolveCgoSymbol(b.dlHandle, "nvmlDeviceGetProcessUtilization")
	b.fnGetProcessesUtilInfo = resolveCgoSymbol(b.dlHandle, "nvmlDeviceGetProcessesUtilizationInfo")
	b.fnGetRunningProcDetails = resolveCgoSymbol(b.dlHandle, "nvmlDeviceGetRunningProcessDetailList")
	b.fnGetConfComputeState = resolveCgoSymbol(b.dlHandle, "nvmlSystemGetConfComputeState")
	b.fnGetConfComputeSettings = resolveCgoSymbol(b.dlHandle, "nvmlSystemGetConfComputeSettings")
}

func resolveCgoSymbol(dlHandle unsafe.Pointer, name string) unsafe.Pointer {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	return C.bridge_resolve_symbol(dlHandle, cName)
}

func (b *cgoNvmlBridge) getDeviceHandleLocked(uuid string) (C.bridge_nvml_device_t, nvml.Return) {
	b.resolveSymbolsLocked()
	if b.fnGetHandleByUUID == nil {
		return nil, nvml.ERROR_FUNCTION_NOT_FOUND
	}
	if dev, ok := b.handlesByUUID[uuid]; ok && dev != nil {
		return dev, nvml.SUCCESS
	}
	cUUID := C.CString(uuid)
	defer C.free(unsafe.Pointer(cUUID))

	var dev C.bridge_nvml_device_t
	ret := nvml.Return(C.bridge_get_handle_by_uuid(b.fnGetHandleByUUID, cUUID, &dev))
	if ret != nvml.SUCCESS {
		return nil, ret
	}
	b.handlesByUUID[uuid] = dev
	return dev, nvml.SUCCESS
}

func (b *cgoNvmlBridge) InvalidateHandle(uuid string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.handlesByUUID, uuid)
}

func (b *cgoNvmlBridge) Reset() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	clear(b.handlesByUUID)
	b.symbolsResolved = false
	b.fnGetHandleByUUID = nil
	b.fnGetProcessUtil = nil
	b.fnGetProcessesUtilInfo = nil
	b.fnGetRunningProcDetails = nil
	b.fnGetConfComputeState = nil
	b.fnGetConfComputeSettings = nil
}

func (b *cgoNvmlBridge) GetProcessUtilization(
	uuid string,
	lastSeenTs uint64,
) ([]nvml.ProcessUtilizationSample, nvml.Return) {
	samples, _, ret := b.getProcessUtilizationInternal(uuid, lastSeenTs)
	return samples, ret
}

func (b *cgoNvmlBridge) getProcessUtilizationInternal(
	uuid string,
	lastSeenTs uint64,
) ([]nvml.ProcessUtilizationSample, bool, nvml.Return) {
	if b == nil {
		return nil, false, nvml.ERROR_FUNCTION_NOT_FOUND
	}
	b.mu.Lock()
	dev, ret := b.getDeviceHandleLocked(uuid)
	fn := b.fnGetProcessUtil
	b.mu.Unlock()
	if ret != nvml.SUCCESS {
		return nil, false, ret
	}
	if fn == nil {
		return nil, false, nvml.ERROR_FUNCTION_NOT_FOUND
	}

	var inlineBuf [bridgeInlineBufferCap]C.bridge_nvml_process_util_sample_t
	var heapBuf *C.bridge_nvml_process_util_sample_t
	var cCount C.uint32_t
	ret = nvml.Return(C.bridge_get_process_utilization(
		fn,
		dev,
		C.uint64_t(lastSeenTs),
		&inlineBuf[0],
		C.uint32_t(len(inlineBuf)),
		&heapBuf,
		&cCount,
	))
	usedHeap := heapBuf != nil
	if heapBuf != nil {
		defer C.free(unsafe.Pointer(heapBuf))
	}
	if ret != nvml.SUCCESS {
		if isDeviceInvalidatingError(ret) {
			b.InvalidateHandle(uuid)
		}
		return nil, usedHeap, ret
	}
	if cCount == 0 {
		return nil, usedHeap, nvml.SUCCESS
	}

	srcPtr := &inlineBuf[0]
	if heapBuf != nil {
		srcPtr = heapBuf
	}
	src := unsafe.Slice(srcPtr, int(cCount))
	out := make([]nvml.ProcessUtilizationSample, len(src))
	for i, s := range src {
		out[i] = nvml.ProcessUtilizationSample{
			Pid:       uint32(s.pid),
			TimeStamp: uint64(s.timeStamp),
			SmUtil:    uint32(s.smUtil),
			MemUtil:   uint32(s.memUtil),
			EncUtil:   uint32(s.encUtil),
			DecUtil:   uint32(s.decUtil),
		}
	}
	return out, usedHeap, nvml.SUCCESS
}

func (b *cgoNvmlBridge) GetProcessesUtilizationInfo(
	uuid string,
	lastSeenTs uint64,
) ([]nvml.ProcessUtilizationInfo_v1, nvml.Return) {
	infos, _, ret := b.getProcessesUtilizationInfoInternal(uuid, lastSeenTs)
	return infos, ret
}

func (b *cgoNvmlBridge) getProcessesUtilizationInfoInternal(
	uuid string,
	lastSeenTs uint64,
) ([]nvml.ProcessUtilizationInfo_v1, bool, nvml.Return) {
	if b == nil {
		return nil, false, nvml.ERROR_FUNCTION_NOT_FOUND
	}
	b.mu.Lock()
	dev, ret := b.getDeviceHandleLocked(uuid)
	fn := b.fnGetProcessesUtilInfo
	b.mu.Unlock()
	if ret != nvml.SUCCESS {
		return nil, false, ret
	}
	if fn == nil {
		return nil, false, nvml.ERROR_FUNCTION_NOT_FOUND
	}

	var inlineBuf [bridgeInlineBufferCap]C.bridge_nvml_process_util_info_v1_t
	var heapBuf *C.bridge_nvml_process_util_info_v1_t
	var cCount C.uint32_t
	ret = nvml.Return(C.bridge_get_processes_utilization_info(
		fn,
		dev,
		C.uint64_t(lastSeenTs),
		&inlineBuf[0],
		C.uint32_t(len(inlineBuf)),
		&heapBuf,
		&cCount,
	))
	usedHeap := heapBuf != nil
	if heapBuf != nil {
		defer C.free(unsafe.Pointer(heapBuf))
	}
	if ret != nvml.SUCCESS {
		if isDeviceInvalidatingError(ret) {
			b.InvalidateHandle(uuid)
		}
		return nil, usedHeap, ret
	}
	if cCount == 0 {
		return nil, usedHeap, nvml.SUCCESS
	}

	srcPtr := &inlineBuf[0]
	if heapBuf != nil {
		srcPtr = heapBuf
	}
	src := unsafe.Slice(srcPtr, int(cCount))
	out := make([]nvml.ProcessUtilizationInfo_v1, len(src))
	for i, s := range src {
		out[i] = nvml.ProcessUtilizationInfo_v1{
			TimeStamp: uint64(s.timeStamp),
			Pid:       uint32(s.pid),
			SmUtil:    uint32(s.smUtil),
			MemUtil:   uint32(s.memUtil),
			EncUtil:   uint32(s.encUtil),
			DecUtil:   uint32(s.decUtil),
			JpgUtil:   uint32(s.jpgUtil),
			OfaUtil:   uint32(s.ofaUtil),
		}
	}
	return out, usedHeap, nvml.SUCCESS
}

func (b *cgoNvmlBridge) GetRunningProcessDetailList(
	uuid string,
	mode uint32,
) ([]nvml.ProcessDetail_v1, nvml.Return) {
	details, _, ret := b.getRunningProcessDetailListInternal(uuid, mode)
	return details, ret
}

func (b *cgoNvmlBridge) getRunningProcessDetailListInternal(
	uuid string,
	mode uint32,
) ([]nvml.ProcessDetail_v1, bool, nvml.Return) {
	if b == nil {
		return nil, false, nvml.ERROR_FUNCTION_NOT_FOUND
	}
	b.mu.Lock()
	dev, ret := b.getDeviceHandleLocked(uuid)
	fn := b.fnGetRunningProcDetails
	b.mu.Unlock()
	if ret != nvml.SUCCESS {
		return nil, false, ret
	}
	if fn == nil {
		return nil, false, nvml.ERROR_FUNCTION_NOT_FOUND
	}

	var inlineBuf [bridgeInlineBufferCap]C.bridge_nvml_process_detail_v1_t
	var heapBuf *C.bridge_nvml_process_detail_v1_t
	var cCount C.uint32_t
	ret = nvml.Return(C.bridge_get_running_process_detail_list(
		fn,
		dev,
		C.uint32_t(mode),
		&inlineBuf[0],
		C.uint32_t(len(inlineBuf)),
		&heapBuf,
		&cCount,
	))
	usedHeap := heapBuf != nil
	if heapBuf != nil {
		defer C.free(unsafe.Pointer(heapBuf))
	}
	if ret != nvml.SUCCESS {
		if isDeviceInvalidatingError(ret) {
			b.InvalidateHandle(uuid)
		}
		return nil, usedHeap, ret
	}
	if cCount == 0 {
		return nil, usedHeap, nvml.SUCCESS
	}

	srcPtr := &inlineBuf[0]
	if heapBuf != nil {
		srcPtr = heapBuf
	}
	src := unsafe.Slice(srcPtr, int(cCount))
	out := make([]nvml.ProcessDetail_v1, len(src))
	for i, s := range src {
		out[i] = nvml.ProcessDetail_v1{
			Pid:                      uint32(s.pid),
			UsedGpuMemory:            uint64(s.usedGpuMemory),
			GpuInstanceId:            uint32(s.gpuInstanceId),
			ComputeInstanceId:        uint32(s.computeInstanceId),
			UsedGpuCcProtectedMemory: uint64(s.usedGpuCcProtectedMemory),
		}
	}
	return out, usedHeap, nvml.SUCCESS
}

func (b *cgoNvmlBridge) GetSystemConfComputeState() (nvml.ConfComputeSystemState, nvml.Return) {
	if b == nil {
		return nvml.ConfComputeSystemState{}, nvml.ERROR_FUNCTION_NOT_FOUND
	}
	b.mu.Lock()
	b.resolveSymbolsLocked()
	fn := b.fnGetConfComputeState
	b.mu.Unlock()
	if fn == nil {
		return nvml.ConfComputeSystemState{}, nvml.ERROR_FUNCTION_NOT_FOUND
	}

	var cState C.bridge_nvml_conf_compute_system_state_t
	ret := nvml.Return(C.bridge_get_system_conf_compute_state(fn, &cState))
	if ret != nvml.SUCCESS {
		return nvml.ConfComputeSystemState{}, ret
	}
	return nvml.ConfComputeSystemState{
		Environment:  uint32(cState.environment),
		CcFeature:    uint32(cState.ccFeature),
		DevToolsMode: uint32(cState.devToolsMode),
	}, nvml.SUCCESS
}

func (b *cgoNvmlBridge) GetSystemConfComputeSettings() (nvml.SystemConfComputeSettings, nvml.Return) {
	if b == nil {
		return nvml.SystemConfComputeSettings{}, nvml.ERROR_FUNCTION_NOT_FOUND
	}
	b.mu.Lock()
	b.resolveSymbolsLocked()
	fn := b.fnGetConfComputeSettings
	b.mu.Unlock()
	if fn == nil {
		return nvml.SystemConfComputeSettings{}, nvml.ERROR_FUNCTION_NOT_FOUND
	}

	var cSettings C.bridge_nvml_system_conf_compute_settings_v1_t
	ret := nvml.Return(C.bridge_get_system_conf_compute_settings(fn, &cSettings))
	if ret != nvml.SUCCESS {
		return nvml.SystemConfComputeSettings{}, ret
	}
	return nvml.SystemConfComputeSettings{
		Version:      uint32(cSettings.version),
		Environment:  uint32(cSettings.environment),
		CcFeature:    uint32(cSettings.ccFeature),
		DevToolsMode: uint32(cSettings.devToolsMode),
		MultiGpuMode: uint32(cSettings.multiGpuMode),
	}, nvml.SUCCESS
}

type bridgeAbiLayout struct {
	processUtilSampleSize           uintptr
	processUtilInfoSize             uintptr
	processesUtilInfoSize           uintptr
	processesUtilInfoVersion        uint32
	processesUtilInfoOffsetCount    uintptr
	processesUtilInfoOffsetLastSeen uintptr
	processesUtilInfoOffsetArray    uintptr
	processDetailSize               uintptr
	processDetailListSize           uintptr
	processDetailListVersion        uint32
	processDetailListOffsetMode     uintptr
	processDetailListOffsetCount    uintptr
	processDetailListOffsetArray    uintptr
	confComputeStateSize            uintptr
	confComputeStateOffsetEnv       uintptr
	confComputeStateOffsetFeature   uintptr
	confComputeStateOffsetDevTools  uintptr
}

func getBridgeAbiLayout() bridgeAbiLayout {
	return bridgeAbiLayout{
		processUtilSampleSize:           uintptr(C.sizeof_bridge_nvml_process_util_sample_t),
		processUtilInfoSize:             uintptr(C.sizeof_bridge_nvml_process_util_info_v1_t),
		processesUtilInfoSize:           uintptr(C.sizeof_bridge_nvml_processes_util_info_v1_t),
		processesUtilInfoVersion:        uint32(C.bridge_processes_util_info_v1_version()),
		processesUtilInfoOffsetCount:    uintptr(C.bridge_offset_util_count()),
		processesUtilInfoOffsetLastSeen: uintptr(C.bridge_offset_util_last_seen()),
		processesUtilInfoOffsetArray:    uintptr(C.bridge_offset_util_array()),
		processDetailSize:               uintptr(C.sizeof_bridge_nvml_process_detail_v1_t),
		processDetailListSize:           uintptr(C.sizeof_bridge_nvml_process_detail_list_v1_t),
		processDetailListVersion:        uint32(C.bridge_process_detail_list_v1_version()),
		processDetailListOffsetMode:     uintptr(C.bridge_offset_detail_mode()),
		processDetailListOffsetCount:    uintptr(C.bridge_offset_detail_count()),
		processDetailListOffsetArray:    uintptr(C.bridge_offset_detail_array()),
		confComputeStateSize:            uintptr(C.sizeof_bridge_nvml_conf_compute_system_state_t),
		confComputeStateOffsetEnv:       uintptr(C.bridge_offset_cc_env()),
		confComputeStateOffsetFeature:   uintptr(C.bridge_offset_cc_feature()),
		confComputeStateOffsetDevTools:  uintptr(C.bridge_offset_cc_devtools()),
	}
}
