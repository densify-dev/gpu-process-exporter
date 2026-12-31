// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"slices"
	"sort"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/densify-dev/gpu-process-exporter/pkg/model"
	"github.com/densify-dev/gpu-process-exporter/pkg/process"
)

const (
	maxUtilPercentUint32           = uint32(100)
	defaultDriverBufferHorizonSec  = 14.0
	minRegressionProbeCadenceTicks = uint64(5)
)

type processUtilCursor struct {
	lastSeenTs          uint64
	periodSec           float64
	samplesUnsupported  bool
	sawIdleNotFound     bool
	emptyNotFoundStreak uint64
}

type sharedGpuSamples struct {
	available       bool
	querySince      uint64
	valType         nvml.ValueType
	samples         []nvml.Sample
	ret             nvml.Return
	regressed       bool
	notFoundHandled bool
}

type unifiedProcessUtilResult struct {
	procByPid     map[uint32]nvml.ProcessUtilizationSample
	procWindowSec float64
	procSampled   bool
	extByPid      map[uint32]nvml.ProcessUtilizationInfo_v1
	extWindowSec  float64
	extSampled    bool
	sharedSm      sharedGpuSamples
}

func (mc *MetricsCollector) getProcessUtilCursor(uuid string, extended bool) *processUtilCursor {
	if st, ok := mc.deviceStates[uuid]; ok && st != nil {
		if extended {
			st.extProcUtilCursor.lastSeenTs = mc.extendedUtilizationLastSeenByGpu[uuid]
			return &st.extProcUtilCursor
		}
		st.procUtilCursor.lastSeenTs = mc.utilizationLastSeenByGpu[uuid]
		return &st.procUtilCursor
	}
	if extended {
		return &processUtilCursor{lastSeenTs: mc.extendedUtilizationLastSeenByGpu[uuid]}
	}
	return &processUtilCursor{lastSeenTs: mc.utilizationLastSeenByGpu[uuid]}
}

func (mc *MetricsCollector) readProcessUtilizationWithFallback(
	uuid string,
	device nvml.Device,
	since uint64,
) ([]nvml.ProcessUtilizationSample, nvml.Return) {
	if mc.bridge != nil && !mc.bridgeProcUtilUnsupported {
		samples, ret := mc.bridge.GetProcessUtilization(uuid, since)
		if ret != nvml.ERROR_FUNCTION_NOT_FOUND {
			return samples, ret
		}
		mc.bridgeProcUtilUnsupported = true
	}
	return device.GetProcessUtilization(since)
}

func (mc *MetricsCollector) readProcessesUtilizationInfoWithFallback(
	uuid string,
	device nvml.Device,
	since uint64,
) ([]nvml.ProcessUtilizationInfo_v1, nvml.Return) {
	if mc.bridge != nil && !mc.bridgeExtUtilUnsupported {
		infos, ret := mc.bridge.GetProcessesUtilizationInfo(uuid, since)
		if ret != nvml.ERROR_FUNCTION_NOT_FOUND {
			return infos, ret
		}
		mc.bridgeExtUtilUnsupported = true
	}
	utilizationInfos, ret := device.GetProcessesUtilizationInfo()
	if ret != nvml.SUCCESS || utilizationInfos.ProcessSamplesCount == 0 || utilizationInfos.ProcUtilArray == nil {
		return nil, ret
	}
	src := unsafe.Slice(utilizationInfos.ProcUtilArray, int(utilizationInfos.ProcessSamplesCount))
	out := make([]nvml.ProcessUtilizationInfo_v1, len(src))
	copy(out, src)
	return out, nvml.SUCCESS
}

func extractSortedSampleTimestamps(samples []nvml.Sample, since uint64) (filtered []uint64, rawMax uint64) {
	filtered = make([]uint64, 0, len(samples))
	for _, s := range samples {
		if s.TimeStamp == 0 {
			continue
		}
		if s.TimeStamp > rawMax {
			rawMax = s.TimeStamp
		}
		if s.TimeStamp > since {
			filtered = append(filtered, s.TimeStamp)
		}
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i] < filtered[j] })
	filtered = slices.Compact(filtered)
	return filtered, rawMax
}

func filterTimestampsAfter(sortedTs []uint64, since uint64) []uint64 {
	for i, ts := range sortedTs {
		if ts > since {
			return sortedTs[i:]
		}
	}
	return nil
}

func updateSamplePeriod(cursor *processUtilCursor, timestamps []uint64, since uint64, pollIntervalSec float64) {
	if len(timestamps) >= 2 {
		var stackBuf [16]uint64
		deltas := stackBuf[:0]
		if len(timestamps)-1 > len(stackBuf) {
			deltas = make([]uint64, 0, len(timestamps)-1)
		}
		for i := 1; i < len(timestamps); i++ {
			delta := timestamps[i] - timestamps[i-1]
			if delta >= minValidSampleDeltaUs {
				deltas = append(deltas, delta)
			}
		}
		if period, ok := medianDeltaMicrosecondsToSec(deltas); ok {
			cursor.periodSec = period
			return
		}
	}
	if len(timestamps) == 1 && since > 0 && timestamps[0] > since {
		dt := float64(timestamps[0]-since) / microSecondsInSecond
		if dt > 0 && dt <= 2*pollIntervalSec {
			cursor.periodSec = dt
		}
	}
}

func computeBracketWindowSeconds(
	timestamps []uint64,
	since uint64,
	periodSec float64,
	pollIntervalSec float64,
	sawIdleGap bool,
) float64 {
	if len(timestamps) == 0 {
		return 0
	}
	oldestTs := timestamps[0]
	newestTs := timestamps[len(timestamps)-1]

	// When GetSamples ran continuously without an unadvanced idle gap and newestTs - since is well
	// within NVML's ~14s ring-buffer retention horizon, zero ring-buffer eviction occurred:
	// exact newestTs - since is immune to adaptive P-state cadence and driver timer jitter.
	horizonSec := noEvictionHorizonForPollSeconds(pollIntervalSec)
	if since > 0 && newestTs > since && !sawIdleGap {
		totalSpanSec := float64(newestTs-since) / microSecondsInSecond
		if totalSpanSec <= horizonSec {
			return totalSpanSec
		}
	}

	if periodSec > 0 {
		return float64(newestTs-oldestTs)/microSecondsInSecond + periodSec
	}
	if len(timestamps) >= 2 {
		return float64(newestTs-oldestTs) / microSecondsInSecond
	}
	return pollIntervalSec
}

func (mc *MetricsCollector) boundedFallbackWindowSeconds(since, maxRecTs uint64, afterIdle bool) float64 {
	pollSec := mc.pollIntervalSeconds()
	if since == 0 || afterIdle {
		return pollSec
	}
	if maxRecTs <= since {
		return 0
	}
	elapsed := float64(maxRecTs-since) / microSecondsInSecond
	horizon := max(defaultDriverBufferHorizonSec, pollSec)
	if elapsed > horizon {
		return horizon
	}
	return elapsed
}

func (mc *MetricsCollector) computeUnifiedSampleQuerySince(
	state *deviceState,
	procActive bool,
	procSince uint64,
	extActive bool,
	extSince uint64,
) uint64 {
	hasMin := false
	var minSince uint64
	addCandidate := func(v uint64) {
		if !hasMin || v < minSince {
			minSince = v
			hasMin = true
		}
	}
	if procActive {
		addCandidate(procSince)
	}
	if extActive {
		addCandidate(extSince)
	}
	if mc.collectDeviceMetricsEnabled() && state != nil && !state.smUtil.unsupported && !state.smUtil.useFallback {
		addCandidate(state.smUtil.lastSeenTs)
	}
	return minSince
}

// readUnifiedProcessUtilization executes at most ONE shared GetSamples(GPU_UTILIZATION_SAMPLES)
// bracket across GetProcessUtilization, GetProcessesUtilizationInfo, and fast-tier device SM
// utilization, cutting steady-state GPU_UTILIZATION_SAMPLES driver calls by 60%.
func (mc *MetricsCollector) readUnifiedProcessUtilization(
	uuid string,
	device nvml.Device,
	state *deviceState,
) unifiedProcessUtilResult {
	var out unifiedProcessUtilResult
	procCursor := mc.getProcessUtilCursor(uuid, false)
	extCursor := mc.getProcessUtilCursor(uuid, true)

	procActive := state == nil || !state.caps.procUtilUnsupported
	extActive := state == nil || !state.caps.extProcUtilUnsupported
	if !procActive && !extActive {
		return out
	}

	samplesUnsupported := (state != nil && state.caps.gpuSamplesUnsupported) ||
		(procCursor.samplesUnsupported && extCursor.samplesUnsupported)
	if !samplesUnsupported {
		for attempt := 0; attempt < 2; attempt++ {
			done, retry := mc.tryUnifiedBracketAttempt(
				attempt,
				uuid,
				device,
				state,
				procCursor,
				&procActive,
				extCursor,
				&extActive,
				&samplesUnsupported,
				&out,
			)
			if done || samplesUnsupported {
				break
			}
			if !retry {
				break
			}
		}
		if !samplesUnsupported {
			mc.utilizationLastSeenByGpu[uuid] = procCursor.lastSeenTs
			mc.extendedUtilizationLastSeenByGpu[uuid] = extCursor.lastSeenTs
			return out
		}
	}

	if procActive {
		out.procByPid, out.procWindowSec, out.procSampled = readUnbracketedProcessUtilFallback(
			mc,
			state,
			procCursor,
			func(since uint64) ([]nvml.ProcessUtilizationSample, nvml.Return) {
				samples, ret := mc.readProcessUtilizationWithFallback(uuid, device, since)
				if state != nil && isPermanentUnsupported(ret) {
					state.caps.procUtilUnsupported = true
				}
				return samples, ret
			},
		)
	}
	if extActive {
		out.extByPid, out.extWindowSec, out.extSampled = readUnbracketedProcessUtilFallback(
			mc,
			state,
			extCursor,
			func(since uint64) ([]nvml.ProcessUtilizationInfo_v1, nvml.Return) {
				infos, ret := mc.readProcessesUtilizationInfoWithFallback(uuid, device, since)
				if state != nil && isPermanentUnsupported(ret) {
					state.caps.extProcUtilUnsupported = true
				}
				return infos, ret
			},
		)
	}
	mc.utilizationLastSeenByGpu[uuid] = procCursor.lastSeenTs
	mc.extendedUtilizationLastSeenByGpu[uuid] = extCursor.lastSeenTs
	return out
}

func (mc *MetricsCollector) regressionProbeCadenceTicks() uint64 {
	return max(minRegressionProbeCadenceTicks, mc.slowPollTicks())
}

func (mc *MetricsCollector) shouldRunGpuSamplesRegressionProbe(
	state *deviceState,
	procCursor *processUtilCursor,
) bool {
	cadence := mc.regressionProbeCadenceTicks()
	if state != nil {
		state.gpuSamplesEmptyStreak++
		if state.gpuSamplesEmptyStreak >= cadence {
			state.gpuSamplesEmptyStreak = 0
			return true
		}
		return false
	}
	procCursor.emptyNotFoundStreak++
	if procCursor.emptyNotFoundStreak >= cadence {
		procCursor.emptyNotFoundStreak = 0
		return true
	}
	return false
}

func resetGpuSamplesEmptyStreak(state *deviceState, procCursor *processUtilCursor) {
	if state != nil {
		state.gpuSamplesEmptyStreak = 0
	}
	if procCursor != nil {
		procCursor.emptyNotFoundStreak = 0
	}
}

func (mc *MetricsCollector) tryUnifiedBracketAttempt(
	attempt int,
	uuid string,
	device nvml.Device,
	state *deviceState,
	procCursor *processUtilCursor,
	procActive *bool,
	extCursor *processUtilCursor,
	extActive *bool,
	samplesUnsupported *bool,
	out *unifiedProcessUtilResult,
) (done, retry bool) {
	querySince := mc.computeUnifiedSampleQuerySince(
		state,
		*procActive,
		procCursor.lastSeenTs,
		*extActive,
		extCursor.lastSeenTs,
	)
	valType, beforeSamples, beforeRet := device.GetSamples(nvml.GPU_UTILIZATION_SAMPLES, querySince)
	if isMetricUnsupportedError(beforeRet) {
		*samplesUnsupported = true
		procCursor.samplesUnsupported = true
		extCursor.samplesUnsupported = true
		if state != nil {
			state.caps.gpuSamplesUnsupported = true
		}
		out.sharedSm = sharedGpuSamples{available: true, querySince: querySince, ret: beforeRet}
		return false, false
	}
	if isDeviceInvalidatingError(beforeRet) {
		if state != nil {
			state.markInvalidated(mc)
		}
		return true, false
	}
	if beforeRet != nvml.SUCCESS && beforeRet != nvml.ERROR_NOT_FOUND {
		return true, false
	}
	if beforeRet == nvml.SUCCESS {
		resetGpuSamplesEmptyStreak(state, procCursor)
	} else if querySince > 0 {
		if attempt == 0 && mc.shouldRunGpuSamplesRegressionProbe(state, procCursor) {
			if mc.recoverBracketTimestampRegression(
				device,
				state,
				querySince,
				procCursor,
				*procActive,
				extCursor,
				*extActive,
				out,
			) {
				return true, false
			}
		}
	}

	beforeAllTs, beforeRawMax := extractSortedSampleTimestamps(beforeSamples, querySince)

	var procRecs []nvml.ProcessUtilizationSample
	var extRecs []nvml.ProcessUtilizationInfo_v1
	var procRet, extRet nvml.Return
	var invalidated bool
	procRecs, procRet, extRecs, extRet, invalidated = mc.readBracketInnerProcessUtil(
		uuid,
		device,
		state,
		procCursor,
		procActive,
		extCursor,
		extActive,
	)
	if invalidated {
		return true, false
	}

	// If both process utilization APIs were just discovered unsupported, save beforeSamples for SM util
	// and skip the redundant second GetSamples call.
	if !*procActive && !*extActive {
		out.sharedSm = sharedGpuSamples{
			available:       true,
			querySince:      querySince,
			valType:         valType,
			samples:         beforeSamples,
			ret:             beforeRet,
			notFoundHandled: querySince > 0 && beforeRet == nvml.ERROR_NOT_FOUND,
		}
		return true, false
	}

	afterValType, afterSamples, afterRet := device.GetSamples(nvml.GPU_UTILIZATION_SAMPLES, querySince)
	if isDeviceInvalidatingError(afterRet) {
		if state != nil {
			state.markInvalidated(mc)
		}
		return true, false
	}
	if afterRet == nvml.SUCCESS {
		resetGpuSamplesEmptyStreak(state, procCursor)
	}
	if afterRet == nvml.SUCCESS || afterRet == nvml.ERROR_NOT_FOUND {
		out.sharedSm = sharedGpuSamples{
			available:       true,
			querySince:      querySince,
			valType:         afterValType,
			samples:         afterSamples,
			ret:             afterRet,
			notFoundHandled: querySince > 0 && afterRet == nvml.ERROR_NOT_FOUND,
		}
	}
	afterAllTs, _ := extractSortedSampleTimestamps(afterSamples, querySince)
	if afterRet != beforeRet || !slices.Equal(beforeAllTs, afterAllTs) {
		return false, true
	}

	if *procActive && (procRet == nvml.SUCCESS || procRet == nvml.ERROR_NOT_FOUND) {
		out.procByPid, out.procWindowSec = commitBracketedCursor(
			mc,
			procCursor,
			beforeRet,
			beforeAllTs,
			beforeRawMax,
			procRecs,
			procRet,
		)
		out.procSampled = true
	}
	if *extActive && (extRet == nvml.SUCCESS || extRet == nvml.ERROR_NOT_FOUND) {
		out.extByPid, out.extWindowSec = commitBracketedCursor(
			mc,
			extCursor,
			beforeRet,
			beforeAllTs,
			beforeRawMax,
			extRecs,
			extRet,
		)
		out.extSampled = true
	}
	return true, false
}

func (mc *MetricsCollector) recoverBracketTimestampRegression(
	device nvml.Device,
	state *deviceState,
	querySince uint64,
	procCursor *processUtilCursor,
	procActive bool,
	extCursor *processUtilCursor,
	extActive bool,
	out *unifiedProcessUtilResult,
) bool {
	_, probeSamples, probeRet := device.GetSamples(nvml.GPU_UTILIZATION_SAMPLES, 0)
	if probeRet != nvml.SUCCESS {
		return false
	}
	_, rawMax0 := extractSortedSampleTimestamps(probeSamples, 0)
	maxCursorTs := querySince
	if procActive && procCursor.lastSeenTs > maxCursorTs {
		maxCursorTs = procCursor.lastSeenTs
	}
	if extActive && extCursor.lastSeenTs > maxCursorTs {
		maxCursorTs = extCursor.lastSeenTs
	}
	if state != nil && !state.smUtil.unsupported && !state.smUtil.useFallback && state.smUtil.lastSeenTs > maxCursorTs {
		maxCursorTs = state.smUtil.lastSeenTs
	}
	if rawMax0 == 0 || rawMax0 >= maxCursorTs {
		return false
	}
	if procActive && procCursor.lastSeenTs > rawMax0 {
		procCursor.lastSeenTs = rawMax0
		procCursor.periodSec = 0
		procCursor.sawIdleNotFound = false
		procCursor.emptyNotFoundStreak = 0
		out.procSampled = true
	}
	if extActive && extCursor.lastSeenTs > rawMax0 {
		extCursor.lastSeenTs = rawMax0
		extCursor.periodSec = 0
		extCursor.sawIdleNotFound = false
		extCursor.emptyNotFoundStreak = 0
		out.extSampled = true
	}
	if state != nil && state.smUtil.lastSeenTs > rawMax0 {
		state.smUtil.lastSeenTs = rawMax0
		state.smUtil.samplePeriodSec = 0
		state.smUtil.sawGap = false
		state.smUtil.emptyNotFoundStreak = 0
	}
	out.sharedSm = sharedGpuSamples{
		available:       true,
		querySince:      rawMax0,
		ret:             nvml.ERROR_NOT_FOUND,
		regressed:       true,
		notFoundHandled: true,
	}
	return true
}

func (mc *MetricsCollector) readBracketInnerProcessUtil(
	uuid string,
	device nvml.Device,
	state *deviceState,
	procCursor *processUtilCursor,
	procActive *bool,
	extCursor *processUtilCursor,
	extActive *bool,
) (
	procRecs []nvml.ProcessUtilizationSample,
	procRet nvml.Return,
	extRecs []nvml.ProcessUtilizationInfo_v1,
	extRet nvml.Return,
	invalidated bool,
) {
	procRet = nvml.ERROR_NOT_SUPPORTED
	if *procActive {
		procRecs, procRet = mc.readProcessUtilizationWithFallback(uuid, device, procCursor.lastSeenTs)
		if isPermanentUnsupported(procRet) {
			if state != nil {
				state.caps.procUtilUnsupported = true
			}
			*procActive = false
		} else if isDeviceInvalidatingError(procRet) {
			if state != nil {
				state.markInvalidated(mc)
			}
			return nil, procRet, nil, nvml.ERROR_NOT_SUPPORTED, true
		}
	}

	extRet = nvml.ERROR_NOT_SUPPORTED
	if *extActive {
		extRecs, extRet = mc.readProcessesUtilizationInfoWithFallback(uuid, device, extCursor.lastSeenTs)
		if isPermanentUnsupported(extRet) {
			if state != nil {
				state.caps.extProcUtilUnsupported = true
			}
			*extActive = false
		} else if isDeviceInvalidatingError(extRet) {
			if state != nil {
				state.markInvalidated(mc)
			}
			return procRecs, procRet, nil, extRet, true
		}
	}
	return procRecs, procRet, extRecs, extRet, false
}

func commitBracketedCursor[U Utilization](
	mc *MetricsCollector,
	cursor *processUtilCursor,
	beforeRet nvml.Return,
	beforeAllTs []uint64,
	beforeRawMax uint64,
	recs []U,
	procRet nvml.Return,
) (byPid map[uint32]U, windowSec float64) {
	since := cursor.lastSeenTs

	// Driver reset or timestamp regression: re-prime cursor cleanly.
	if beforeRet == nvml.SUCCESS && since > 0 && beforeRawMax > 0 && beforeRawMax < since {
		cursor.lastSeenTs = beforeRawMax
		cursor.periodSec = 0
		cursor.sawIdleNotFound = false
		return nil, 0
	}

	cursorTs := filterTimestampsAfter(beforeAllTs, since)
	pollSec := mc.pollIntervalSeconds()
	updateSamplePeriod(cursor, cursorTs, since, pollSec)

	// Prime cursor on first observation without injecting historical pre-startup ring-buffer utilization.
	if since == 0 && beforeRet == nvml.SUCCESS && len(cursorTs) > 0 {
		cursor.lastSeenTs = cursorTs[len(cursorTs)-1]
		cursor.sawIdleNotFound = false
		return nil, 0
	}

	if procRet == nvml.ERROR_NOT_FOUND {
		if beforeRet == nvml.SUCCESS && len(cursorTs) > 0 {
			cursor.lastSeenTs = cursorTs[len(cursorTs)-1]
			cursor.sawIdleNotFound = false
		} else {
			cursor.sawIdleNotFound = true
		}
		return nil, 0
	}

	dedup, maxRecTs, regressed := deduplicateProcessUtilizations(recs, since)
	if regressed {
		cursor.lastSeenTs = maxRecTs
		cursor.periodSec = 0
		cursor.sawIdleNotFound = false
		return nil, 0
	}
	if beforeRet == nvml.SUCCESS && len(cursorTs) > 0 {
		windowSec = computeBracketWindowSeconds(cursorTs, since, cursor.periodSec, pollSec, cursor.sawIdleNotFound)
		cursor.lastSeenTs = cursorTs[len(cursorTs)-1]
		cursor.sawIdleNotFound = false
	} else if maxRecTs > since {
		windowSec = mc.boundedFallbackWindowSeconds(since, maxRecTs, cursor.sawIdleNotFound)
		cursor.lastSeenTs = maxRecTs
		cursor.sawIdleNotFound = false
	}
	return dedup, windowSec
}

func readUnbracketedProcessUtilFallback[U Utilization](
	mc *MetricsCollector,
	state *deviceState,
	cursor *processUtilCursor,
	readFn func(since uint64) ([]U, nvml.Return),
) (byPid map[uint32]U, windowSec float64, sampled bool) {
	since := cursor.lastSeenTs
	recs, procRet := readFn(since)
	if isDeviceInvalidatingError(procRet) {
		if state != nil {
			state.markInvalidated(mc)
		}
		return nil, 0, false
	}
	if procRet == nvml.ERROR_NOT_FOUND {
		if since > 0 {
			cursor.emptyNotFoundStreak++
			if cursor.emptyNotFoundStreak >= mc.regressionProbeCadenceTicks() {
				cursor.emptyNotFoundStreak = 0
				if probeRecs, probeRet := readFn(0); probeRet == nvml.SUCCESS {
					var rawMax0 uint64
					for _, u := range probeRecs {
						if getUtilizationPid(u) == 0 {
							continue
						}
						if ts := getUtilizationTimestamp(u); ts > rawMax0 {
							rawMax0 = ts
						}
					}
					if rawMax0 > 0 && rawMax0 < since {
						cursor.lastSeenTs = rawMax0
						cursor.periodSec = 0
						cursor.sawIdleNotFound = false
						return nil, 0, true
					}
				}
			}
		}
		cursor.sawIdleNotFound = true
		return nil, 0, true
	}
	if procRet != nvml.SUCCESS {
		return nil, 0, false
	}
	cursor.emptyNotFoundStreak = 0

	dedup, maxRecTs, regressed := deduplicateProcessUtilizations(recs, since)
	if regressed {
		cursor.lastSeenTs = maxRecTs
		cursor.sawIdleNotFound = false
		return nil, 0, true
	}
	windowSec = mc.boundedFallbackWindowSeconds(since, maxRecTs, cursor.sawIdleNotFound)
	cursor.sawIdleNotFound = false
	if maxRecTs > since {
		cursor.lastSeenTs = maxRecTs
	}
	return dedup, windowSec, true
}

// deduplicateProcessUtilizations filters pid == 0 and stale timestamps (<= lastSeen),
// detects timestamp regression, and retains the latest entry per PID so each PID's
// window-averaged utilization is weighted by the full poll window rather than split
// across chained per-PID timestamps.
func deduplicateProcessUtilizations[U Utilization](
	utils []U,
	lastSeen uint64,
) (byPid map[uint32]U, maxSeenTs uint64, regressed bool) {
	var rawMaxTs uint64
	for _, u := range utils {
		if getUtilizationPid(u) == 0 {
			continue
		}
		ts := getUtilizationTimestamp(u)
		if ts > rawMaxTs {
			rawMaxTs = ts
		}
	}
	if lastSeen > 0 && rawMaxTs > 0 && rawMaxTs < lastSeen {
		return nil, rawMaxTs, true
	}

	byPid = make(map[uint32]U)
	maxSeenTs = lastSeen
	for _, u := range utils {
		pid := getUtilizationPid(u)
		if pid == 0 {
			continue
		}
		ts := getUtilizationTimestamp(u)
		if ts <= lastSeen {
			continue
		}
		if ts > maxSeenTs {
			maxSeenTs = ts
		}
		if existing, exists := byPid[pid]; !exists || ts >= getUtilizationTimestamp(existing) {
			byPid[pid] = u
		}
	}
	return byPid, maxSeenTs, false
}

func validProcessUtilPercent(v uint32) (float64, bool) {
	// Reject NVML_VALUE_NOT_AVAILABLE (math.MaxUint32) and any out-of-range value; never clamp to 100.
	if v > maxUtilPercentUint32 {
		return 0, false
	}
	return float64(v), true
}

func shouldSkipMpsServerUtilization[U Utilization](
	mc *MetricsCollector,
	res resolvedPid,
	soleMpsOwner *model.GpuContainerKey,
	mpsClientPids map[uint32]uint64,
	recordsByPid map[uint32]U,
	pidCache map[uint32]resolvedPid,
) bool {
	if res.identity != process.ProcessIdentityMpsServer {
		return false
	}
	// Shared MPS server pods or multi-tenant MPS: always skip nvidia-cuda-mps-server rollup.
	if soleMpsOwner == nil || res.gck == nil || *res.gck != *soleMpsOwner {
		return true
	}
	// Single-container intra-container MPS: skip daemon record only when an actual MPS client PID
	// in the same container also has an overlapping utilization record (preventing 200% double-counting
	// without erasing daemon utilization alongside unrelated regular CUDA processes).
	for otherPid := range recordsByPid {
		if _, isMpsClient := mpsClientPids[otherPid]; !isMpsClient {
			continue
		}
		other := mc.resolvePidCached(otherPid, pidCache)
		if other.ok && other.gck != nil && *other.gck == *res.gck &&
			other.identity != process.ProcessIdentityMpsServer {
			return true
		}
	}
	return false
}

func (mc *MetricsCollector) applyProcessUtilizationRecords(
	uuid string,
	device nvml.Device,
	info *model.DeviceInfo,
	currentMetrics map[model.GpuContainerKey]map[string]*model.GpuContainerMetrics,
	accountingStatsMap map[uint32]nvml.AccountingStats,
	enrichedPids map[uint32]bool,
	accountingStatsKnown map[uint32]bool,
	pidCache map[uint32]resolvedPid,
	soleMpsOwner *model.GpuContainerKey,
	mpsClientPids map[uint32]uint64,
	samplesByPid map[uint32]nvml.ProcessUtilizationSample,
	weight float64,
) {
	if weight <= 0 {
		return
	}
	for pid, sample := range samplesByPid {
		res := mc.resolvePidCached(pid, pidCache)
		if !res.ok || res.gck == nil ||
			shouldSkipMpsServerUtilization(mc, res, soleMpsOwner, mpsClientPids, samplesByPid, pidCache) {
			continue
		}
		gpuMetrics := mc.getOrCreateGpuMetricsForKey(currentMetrics, uuid, res.gck)
		if v, valid := validProcessUtilPercent(sample.SmUtil); valid {
			gpuMetrics.SmUtil += v * weight
			gpuMetrics.SmUtilKnown = true
		} else {
			gpuMetrics.SmUtilInvalid = true
		}
		if v, valid := validProcessUtilPercent(sample.MemUtil); valid {
			gpuMetrics.MemUtil += v * weight
			gpuMetrics.MemUtilKnown = true
		} else {
			gpuMetrics.MemUtilInvalid = true
		}
		if v, valid := validProcessUtilPercent(sample.EncUtil); valid {
			gpuMetrics.EncUtil += v * weight
			gpuMetrics.EncUtilKnown = true
		} else {
			gpuMetrics.EncUtilInvalid = true
		}
		if v, valid := validProcessUtilPercent(sample.DecUtil); valid {
			gpuMetrics.DecUtil += v * weight
			gpuMetrics.DecUtilKnown = true
		} else {
			gpuMetrics.DecUtilInvalid = true
		}
		if !enrichedPids[pid] {
			mc.enrichGpuMetrics(gpuMetrics, info, device, pid, accountingStatsMap, accountingStatsKnown)
			enrichedPids[pid] = true
		}
	}
}

func (mc *MetricsCollector) applyExtendedUtilizationRecords(
	uuid string,
	device nvml.Device,
	info *model.DeviceInfo,
	currentMetrics map[model.GpuContainerKey]map[string]*model.GpuContainerMetrics,
	accountingStatsMap map[uint32]nvml.AccountingStats,
	enrichedPids map[uint32]bool,
	accountingStatsKnown map[uint32]bool,
	pidCache map[uint32]resolvedPid,
	soleMpsOwner *model.GpuContainerKey,
	mpsClientPids map[uint32]uint64,
	infosByPid map[uint32]nvml.ProcessUtilizationInfo_v1,
	weight float64,
) {
	if weight <= 0 {
		return
	}
	for pid, utilInfo := range infosByPid {
		res := mc.resolvePidCached(pid, pidCache)
		if !res.ok || res.gck == nil ||
			shouldSkipMpsServerUtilization(mc, res, soleMpsOwner, mpsClientPids, infosByPid, pidCache) {
			continue
		}
		gpuMetrics := mc.getOrCreateGpuMetricsForKey(currentMetrics, uuid, res.gck)
		if v, valid := validProcessUtilPercent(utilInfo.OfaUtil); valid {
			gpuMetrics.OfaUtil += v * weight
			gpuMetrics.OfaUtilKnown = true
		} else {
			gpuMetrics.OfaUtilInvalid = true
		}
		if v, valid := validProcessUtilPercent(utilInfo.JpgUtil); valid {
			gpuMetrics.JpgUtil += v * weight
			gpuMetrics.JpgUtilKnown = true
		} else {
			gpuMetrics.JpgUtilInvalid = true
		}
		if !enrichedPids[pid] {
			mc.enrichGpuMetrics(gpuMetrics, info, device, pid, accountingStatsMap, accountingStatsKnown)
			enrichedPids[pid] = true
		}
	}
}
