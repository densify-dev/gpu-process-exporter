// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"math"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/densify-dev/gpu-process-exporter/pkg/model"
	"github.com/densify-dev/gpu-process-exporter/pkg/process"
)

const (
	nvmlCcSystemFeatureDisabled  = uint32(0)
	nvmlCcSystemMultiGpuModeNone = uint32(0)
)

type processMemoryScan struct {
	nonMpsByPid map[uint32]uint64
	mpsByPid    map[uint32]uint64
	complete    bool
	invalidated bool
}

func (mc *MetricsCollector) isConfComputeDisabled() bool {
	if mc == nil {
		return false
	}
	if mc.ccStateProbed {
		return mc.ccDisabled
	}
	var ccState nvml.ConfComputeSystemState
	ret := nvml.ERROR_FUNCTION_NOT_FOUND
	if mc.systemConfComputeStateFn != nil {
		ccState, ret = mc.systemConfComputeStateFn()
	} else if mc.bridge != nil {
		ccState, ret = mc.bridge.GetSystemConfComputeState()
	}
	if ret == nvml.SUCCESS {
		if ccState.CcFeature != nvmlCcSystemFeatureDisabled {
			mc.ccStateProbed = true
			mc.ccDisabled = false
			return false
		}
		// Also check nvmlSystemGetConfComputeSettings.multiGpuMode (PROTECTED_PCIE / NVLE)
		// when supported so multi-GPU protected transport never skips protected-memory queries.
		settings, sRet := mc.queryConfComputeSettings()
		if sRet == nvml.SUCCESS {
			mc.ccStateProbed = true
			mc.ccDisabled = settings.CcFeature == nvmlCcSystemFeatureDisabled &&
				settings.MultiGpuMode == nvmlCcSystemMultiGpuModeNone
			return mc.ccDisabled
		}
		if isMetricUnsupportedError(sRet) {
			mc.ccStateProbed = true
			mc.ccDisabled = true
			return true
		}
		return false
	}
	if isPermanentUnsupported(ret) {
		mc.ccStateProbed = true
		mc.ccDisabled = false
	}
	return false
}

func (mc *MetricsCollector) queryConfComputeSettings() (nvml.SystemConfComputeSettings, nvml.Return) {
	if mc.systemConfComputeSettingsFn != nil {
		return mc.systemConfComputeSettingsFn()
	}
	if mc.bridge != nil {
		return mc.bridge.GetSystemConfComputeSettings()
	}
	return nvml.SystemConfComputeSettings{}, nvml.ERROR_FUNCTION_NOT_FOUND
}

func (s *processMemoryScan) hasMpsClients() bool {
	return len(s.mpsByPid) > 0
}

func scanRunningProcessMemory(device nvml.Device) processMemoryScan {
	return scanRunningProcessMemoryWithState(device, nil)
}

func scanRunningProcessMemoryWithState(device nvml.Device, state *deviceState) processMemoryScan {
	scan := processMemoryScan{
		nonMpsByPid: make(map[uint32]uint64),
		mpsByPid:    make(map[uint32]uint64),
	}

	computeStatus := nvml.ERROR_NOT_SUPPORTED
	if state == nil || !state.caps.computeProcsUnsupported {
		var compute []nvml.ProcessInfo
		compute, computeStatus = device.GetComputeRunningProcesses()
		if computeStatus == nvml.SUCCESS {
			addRunningProcessMemory(scan.nonMpsByPid, compute)
		} else if isDeviceInvalidatingError(computeStatus) {
			scan.invalidated = true
			return scan
		} else if state != nil && isPermanentUnsupported(computeStatus) {
			state.caps.computeProcsUnsupported = true
		}
	}

	graphicsStatus := nvml.ERROR_NOT_SUPPORTED
	if state == nil || !state.caps.graphicsProcsUnsupported {
		var graphics []nvml.ProcessInfo
		graphics, graphicsStatus = device.GetGraphicsRunningProcesses()
		if graphicsStatus == nvml.SUCCESS {
			addRunningProcessMemory(scan.nonMpsByPid, graphics)
		} else if isDeviceInvalidatingError(graphicsStatus) {
			scan.invalidated = true
			return scan
		} else if state != nil && isPermanentUnsupported(graphicsStatus) {
			state.caps.graphicsProcsUnsupported = true
		}
	}

	mpsStatus := nvml.ERROR_NOT_SUPPORTED
	if state == nil || !state.caps.mpsProcsUnsupported {
		var mps []nvml.ProcessInfo
		mps, mpsStatus = device.GetMPSComputeRunningProcesses()
		if mpsStatus == nvml.SUCCESS {
			addRunningProcessMemory(scan.mpsByPid, mps)
		} else if isDeviceInvalidatingError(mpsStatus) {
			scan.invalidated = true
			return scan
		} else if state != nil && isPermanentUnsupported(mpsStatus) {
			state.caps.mpsProcsUnsupported = true
		}
	}

	statuses := [3]nvml.Return{computeStatus, graphicsStatus, mpsStatus}
	anySuccess := false
	allOkOrUnsupported := true
	for _, st := range statuses {
		if st == nvml.SUCCESS {
			anySuccess = true
			continue
		}
		if !isPermanentUnsupported(st) {
			allOkOrUnsupported = false
		}
	}
	scan.complete = anySuccess && allOkOrUnsupported
	return scan
}

func (mc *MetricsCollector) scanProtectedProcessMemory(uuid string, device nvml.Device) processMemoryScan {
	return mc.scanProtectedProcessMemoryWithState(uuid, device, nil, false)
}

func (mc *MetricsCollector) scanProtectedProcessMemoryWithState(
	uuid string,
	device nvml.Device,
	state *deviceState,
	hasMpsClients bool,
) processMemoryScan {
	scan := processMemoryScan{
		nonMpsByPid: make(map[uint32]uint64),
		mpsByPid:    make(map[uint32]uint64),
	}
	if mc.isConfComputeDisabled() {
		return scan
	}

	if mc.bridge != nil && !mc.bridgeDetailUnsupported {
		if done := mc.scanProtectedViaBridge(uuid, state, hasMpsClients, &scan); done {
			return scan
		}
	}

	if state != nil && state.caps.legacyDetailUnsupported {
		return scan
	}

	// Legacy go-nvml fallback (hardcodes COMPUTE mode).
	processDetails, ret := device.GetRunningProcessDetailList()
	if ret != nvml.SUCCESS {
		if isDeviceInvalidatingError(ret) {
			scan.invalidated = true
		} else if state != nil && isPermanentUnsupported(ret) {
			state.caps.legacyDetailUnsupported = true
		}
		return scan
	}
	scan.complete = true
	if processDetails.NumProcArrayEntries == 0 || processDetails.ProcArray == nil {
		return scan
	}
	details := unsafe.Slice(processDetails.ProcArray, int(processDetails.NumProcArrayEntries))
	addProtectedDetailMemory(scan.nonMpsByPid, details)
	return scan
}

func (mc *MetricsCollector) scanProtectedViaBridge(
	uuid string,
	state *deviceState,
	hasMpsClients bool,
	scan *processMemoryScan,
) bool {
	modes := [detailProcessModeSlotCount]uint32{
		uint32(nvml.PROCESS_MODE_COMPUTE),
		uint32(nvml.PROCESS_MODE_GRAPHICS),
		uint32(nvml.PROCESS_MODE_MPS),
	}
	anySuccess := false
	computeSucceeded := false
	allOkOrUnsupported := true
	for idx, mode := range modes {
		if state != nil && state.caps.detailModeUnsupported[idx] {
			continue
		}
		details, ret := mc.bridge.GetRunningProcessDetailList(uuid, mode)
		if ret == nvml.ERROR_FUNCTION_NOT_FOUND {
			mc.bridgeDetailUnsupported = true
			return false
		}
		if ret == nvml.SUCCESS {
			anySuccess = true
			if mode == uint32(nvml.PROCESS_MODE_COMPUTE) {
				computeSucceeded = true
			}
			target := scan.nonMpsByPid
			if mode == uint32(nvml.PROCESS_MODE_MPS) {
				target = scan.mpsByPid
			}
			addProtectedDetailMemory(target, details)
			continue
		}
		if isDeviceInvalidatingError(ret) {
			scan.invalidated = true
			return true
		}
		if isProtectedDetailModeUnsupported(mode, ret, computeSucceeded, hasMpsClients) {
			if state != nil {
				state.caps.detailModeUnsupported[idx] = true
			}
			continue
		}
		allOkOrUnsupported = false
	}
	scan.complete = anySuccess && allOkOrUnsupported
	return true
}

// isProtectedDetailModeUnsupported accounts for Hopper+ Confidential Computing (CC), which
// prohibits Graphics and MPS modes and may return NVML_ERROR_INVALID_ARGUMENT or
// NVML_ERROR_NO_PERMISSION for those modes even when PROCESS_MODE_COMPUTE succeeds.
func isProtectedDetailModeUnsupported(
	mode uint32,
	ret nvml.Return,
	computeSucceeded bool,
	hasMpsClients bool,
) bool {
	if isPermanentUnsupported(ret) {
		return true
	}
	if !computeSucceeded || mode == uint32(nvml.PROCESS_MODE_COMPUTE) {
		return false
	}
	if mode == uint32(nvml.PROCESS_MODE_MPS) && hasMpsClients {
		return false
	}
	return ret == nvml.ERROR_INVALID_ARGUMENT || ret == nvml.ERROR_NO_PERMISSION
}

func addProtectedDetailMemory(dst map[uint32]uint64, details []nvml.ProcessDetail_v1) {
	for _, detail := range details {
		previous, seen := dst[detail.Pid]
		if !seen || previous == math.MaxUint64 ||
			(detail.UsedGpuCcProtectedMemory != math.MaxUint64 && detail.UsedGpuCcProtectedMemory > previous) {
			dst[detail.Pid] = detail.UsedGpuCcProtectedMemory
		}
	}
}

type memoryApplyTarget func(gm *model.GpuContainerMetrics, bytes uint64, incomplete bool)

// aggregateSourcePreservingMemory attributes regular or protected GPU memory per container
// while keeping MPS client readings separate from Compute/Graphics readings and never adding
// an nvidia-cuda-mps-server rollup on top of client allocations or misattributing it to a
// shared server container.
func (mc *MetricsCollector) aggregateSourcePreservingMemory(
	device nvml.Device,
	info *model.DeviceInfo,
	scan processMemoryScan,
	mpsActiveOnGpu bool,
	currentMetrics map[model.GpuContainerKey]map[string]*model.GpuContainerMetrics,
	accountingStatsMap map[uint32]nvml.AccountingStats,
	enrichedPids map[uint32]bool,
	accountingStatsKnown map[uint32]bool,
	pidCache map[uint32]resolvedPid,
	apply memoryApplyTarget,
) {
	// 1. Attribute MPS client processes directly to their workload containers.
	for pid, memBytes := range scan.mpsByPid {
		res := mc.resolvePidCached(pid, pidCache)
		if !res.ok || res.gck == nil {
			continue
		}
		gpuMetrics := mc.getOrCreateGpuMetricsForKey(currentMetrics, info.Uuid, res.gck)
		incomplete := !scan.complete || memBytes == math.MaxUint64
		apply(gpuMetrics, memBytes, incomplete)
		if !enrichedPids[pid] {
			mc.enrichGpuMetrics(gpuMetrics, info, device, pid, accountingStatsMap, accountingStatsKnown)
			enrichedPids[pid] = true
		}
	}

	// 2. Attribute non-MPS Compute/Graphics processes while guarding against MPS server rollups.
	for pid, memBytes := range scan.nonMpsByPid {
		// Never double-count a PID already attributed via MPS client list.
		if _, isMpsClient := scan.mpsByPid[pid]; isMpsClient {
			continue
		}

		res := mc.resolvePidCached(pid, pidCache)
		// Never sum an nvidia-cuda-mps-server rollup with client readings or attribute it to a server container.
		if res.identity == process.ProcessIdentityMpsServer || !res.ok || res.gck == nil {
			continue
		}

		gpuMetrics := mc.getOrCreateGpuMetricsForKey(currentMetrics, info.Uuid, res.gck)

		// When MPS clients are active on this GPU and a compute/graphics PID's identity is
		// unreadable/unknown, we cannot assume whether it is an MPS server daemon or regular process.
		// Mark the container incomplete rather than risking double-counting or misattribution.
		incomplete := !scan.complete || memBytes == math.MaxUint64 ||
			(res.identity == process.ProcessIdentityUnknown && mpsActiveOnGpu)
		apply(gpuMetrics, memBytes, incomplete)
		if !enrichedPids[pid] {
			mc.enrichGpuMetrics(gpuMetrics, info, device, pid, accountingStatsMap, accountingStatsKnown)
			enrichedPids[pid] = true
		}
	}
}
