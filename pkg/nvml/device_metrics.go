// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"encoding/binary"
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"time"
	"unsafe"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/densify-dev/gpu-process-exporter/pkg/model"
	"github.com/densify-dev/gpu-process-exporter/pkg/prometheus"
)

const (
	mhzToHz                    = 1e6
	milliToUnit                = 1e3
	kibToBytes                 = 1024.0
	kbToBytes                  = 1000.0
	nanoToSeconds              = 1e9
	nvlinkScopeAll             = math.MaxUint32
	maxUtilPercent             = 100.0
	minValidSampleDeltaUs      = uint64(1000) // >= 1ms filters duplicate/flush sub-ms artifacts
	minNoEvictionHorizonSec    = 5.0          // well within NVML's ~14s GetSamples ring buffer
	maxNoEvictionHorizonSec    = 10.0         // strictly below NVML's ~14s GetSamples ring buffer even for poll >= 5s
	noEvictionPollMultiplier   = 3.0
	minUtilStalenessTicks      = uint64(3)
	gpmStalenessSlowMult       = uint64(2)
	unknownArchName            = "unknown"
	detailProcessModeSlotCount = 3
)

type nvlinkCounterSource int

const (
	nvlinkSourceUnknown nvlinkCounterSource = iota
	nvlinkSourceNone
	nvlinkSourceThroughputData
	nvlinkSourcePerLinkCount
)

type deviceCapabilities struct {
	memoryV2Unsupported      bool
	memoryV1Unsupported      bool
	smClockUnsupported       bool
	memClockUnsupported      bool
	tempVUnsupported         bool
	tempLegacyUnsupported    bool
	powerLegacyUnsupported   bool
	energyLegacyUnsupported  bool
	pcieTxUnsupported        bool
	pcieRxUnsupported        bool
	clockEventUnsupported    bool
	clockThrottleUnsupported bool
	migCheckUnsupported      bool
	xidEventsUnsupported     bool
	violationUnsupported     map[nvml.PerfPolicyType]bool

	// Fast-tier (1s) per-device capability memoization.
	computeProcsUnsupported  bool
	graphicsProcsUnsupported bool
	mpsProcsUnsupported      bool
	detailModeUnsupported    [detailProcessModeSlotCount]bool
	legacyDetailUnsupported  bool
	gpuSamplesUnsupported    bool
	procUtilUnsupported      bool
	extProcUtilUnsupported   bool
}

type fieldKey struct {
	fieldID uint32
	scopeID uint32
}

type deviceUtilState struct {
	lastSeenTs          uint64
	accumulated         float64
	emitted             bool
	useFallback         bool
	unsupported         bool
	sawGap              bool
	samplePeriodSec     float64
	hasValidRead        bool
	lastValidTick       uint64
	emptyNotFoundStreak uint64
}

func (u *deviceUtilState) markValidRead(tick uint64) {
	u.hasValidRead = true
	u.lastValidTick = tick
}

type deviceState struct {
	info                  *model.DeviceInfo
	caps                  deviceCapabilities
	nvlinkSource          nvlinkCounterSource
	activeNvLinks         []uint32
	fieldsInit            bool
	nvlinkFieldsAdded     bool
	activeFields          []nvml.FieldValue
	prunedFields          map[fieldKey]bool
	fieldBatchScratch     []nvml.FieldValue
	fieldValuesScratch    map[fieldKey]float64
	primed                bool
	invalidated           bool
	invalidatedAt         time.Time
	hasSeenTick           bool
	lastSeenTick          uint64
	backoffUntilTick      uint64
	capacityLogged        bool
	gpuSamplesEmptyStreak uint64
	smUtil                deviceUtilState
	memUtil               deviceUtilState
	encUtil               deviceUtilState
	decUtil               deviceUtilState
	procUtilCursor        processUtilCursor
	extProcUtilCursor     processUtilCursor
	lastProcUtilSampled   bool
	lastExtUtilSampled    bool
	gpm                   deviceGpmState
	slowSnapshot          deviceSlowTelemetry
}

type deviceSlowTelemetry struct {
	memoryUsedBytes                  prometheus.OptionalFloat64
	memoryFreeBytes                  prometheus.OptionalFloat64
	memoryReservedBytes              prometheus.OptionalFloat64
	smClockHertz                     prometheus.OptionalFloat64
	memoryClockHertz                 prometheus.OptionalFloat64
	temperatureCelsius               prometheus.OptionalFloat64
	memoryTemperatureCelsius         prometheus.OptionalFloat64
	powerUsageWatts                  prometheus.OptionalFloat64
	energyConsumptionJoulesTotal     prometheus.OptionalFloat64
	pcieTxBytesPerSecond             prometheus.OptionalFloat64
	pcieRxBytesPerSecond             prometheus.OptionalFloat64
	nvlinkTxBytesTotal               prometheus.OptionalFloat64
	nvlinkRxBytesTotal               prometheus.OptionalFloat64
	pcieReplayTotal                  prometheus.OptionalFloat64
	powerViolationSecondsTotal       prometheus.OptionalFloat64
	thermalViolationSecondsTotal     prometheus.OptionalFloat64
	syncBoostViolationSecondsTotal   prometheus.OptionalFloat64
	boardLimitViolationSecondsTotal  prometheus.OptionalFloat64
	lowUtilViolationSecondsTotal     prometheus.OptionalFloat64
	reliabilityViolationSecondsTotal prometheus.OptionalFloat64
	clockThrottleReasonsBitmask      prometheus.OptionalFloat64
	rowRemapCorrectableTotal         prometheus.OptionalFloat64
	rowRemapUncorrectableTotal       prometheus.OptionalFloat64
	rowRemapFailed                   prometheus.OptionalFloat64
}

type violationMapping struct {
	fieldID uint32
	policy  nvml.PerfPolicyType
	set     func(*deviceSlowTelemetry, prometheus.OptionalFloat64)
}

var violationMappings = []violationMapping{
	{
		fieldID: nvml.FI_DEV_PERF_POLICY_POWER,
		policy:  nvml.PERF_POLICY_POWER,
		set:     func(s *deviceSlowTelemetry, v prometheus.OptionalFloat64) { s.powerViolationSecondsTotal = v },
	},
	{
		fieldID: nvml.FI_DEV_PERF_POLICY_THERMAL,
		policy:  nvml.PERF_POLICY_THERMAL,
		set:     func(s *deviceSlowTelemetry, v prometheus.OptionalFloat64) { s.thermalViolationSecondsTotal = v },
	},
	{
		fieldID: nvml.FI_DEV_PERF_POLICY_SYNC_BOOST,
		policy:  nvml.PERF_POLICY_SYNC_BOOST,
		set:     func(s *deviceSlowTelemetry, v prometheus.OptionalFloat64) { s.syncBoostViolationSecondsTotal = v },
	},
	{
		fieldID: nvml.FI_DEV_PERF_POLICY_BOARD_LIMIT,
		policy:  nvml.PERF_POLICY_BOARD_LIMIT,
		set:     func(s *deviceSlowTelemetry, v prometheus.OptionalFloat64) { s.boardLimitViolationSecondsTotal = v },
	},
	{
		fieldID: nvml.FI_DEV_PERF_POLICY_LOW_UTILIZATION,
		policy:  nvml.PERF_POLICY_LOW_UTILIZATION,
		set:     func(s *deviceSlowTelemetry, v prometheus.OptionalFloat64) { s.lowUtilViolationSecondsTotal = v },
	},
	{
		fieldID: nvml.FI_DEV_PERF_POLICY_RELIABILITY,
		policy:  nvml.PERF_POLICY_RELIABILITY,
		set:     func(s *deviceSlowTelemetry, v prometheus.OptionalFloat64) { s.reliabilityViolationSecondsTotal = v },
	},
}

func newDeviceState(info *model.DeviceInfo) *deviceState {
	return &deviceState{
		info:         info,
		prunedFields: make(map[fieldKey]bool),
		caps: deviceCapabilities{
			violationUnsupported: make(map[nvml.PerfPolicyType]bool),
		},
	}
}

func (s *deviceState) carryOverFrom(prev *deviceState) {
	if s == nil || prev == nil {
		return
	}
	s.capacityLogged = prev.capacityLogged
	resetCursors := prev.invalidated
	carryOverDeviceUtil(&s.smUtil, &prev.smUtil, resetCursors)
	carryOverDeviceUtil(&s.memUtil, &prev.memUtil, resetCursors)
	carryOverDeviceUtil(&s.encUtil, &prev.encUtil, resetCursors)
	carryOverDeviceUtil(&s.decUtil, &prev.decUtil, resetCursors)
	if !resetCursors {
		s.procUtilCursor.lastSeenTs = prev.procUtilCursor.lastSeenTs
		s.procUtilCursor.periodSec = prev.procUtilCursor.periodSec
		s.extProcUtilCursor.lastSeenTs = prev.extProcUtilCursor.lastSeenTs
		s.extProcUtilCursor.periodSec = prev.extProcUtilCursor.periodSec
	}
	s.gpm.grEngine = prev.gpm.grEngine
	s.gpm.tensor = prev.gpm.tensor
	s.gpm.dram = prev.gpm.dram
}

func carryOverDeviceUtil(dst, src *deviceUtilState, resetCursor bool) {
	if !resetCursor {
		dst.lastSeenTs = src.lastSeenTs
		dst.samplePeriodSec = src.samplePeriodSec
	}
	dst.accumulated = src.accumulated
	dst.emitted = src.emitted
	dst.hasValidRead = src.hasValidRead
	dst.lastValidTick = src.lastValidTick
	dst.sawGap = true
}

func (s *deviceState) markSeen(tick uint64) {
	if s == nil {
		return
	}
	s.hasSeenTick = true
	s.lastSeenTick = tick
	s.invalidatedAt = time.Time{}
}

func (s *deviceState) markInvalidated(mc *MetricsCollector) {
	if s == nil {
		return
	}
	if !s.invalidated && mc != nil {
		s.invalidatedAt = mc.now()
	}
	s.invalidated = true
	s.slowSnapshot = deviceSlowTelemetry{}
	if mc != nil {
		s.backoffUntilTick = mc.tickCount + mc.slowPollTicks()
	}
}

func isPermanentUnsupported(ret nvml.Return) bool {
	return ret == nvml.ERROR_NOT_SUPPORTED || ret == nvml.ERROR_FUNCTION_NOT_FOUND
}

func isMetricUnsupportedError(ret nvml.Return) bool {
	return isPermanentUnsupported(ret) || ret == nvml.ERROR_INVALID_ARGUMENT
}

func isDeviceInvalidatingError(ret nvml.Return) bool {
	return ret == nvml.ERROR_RESET_REQUIRED || ret == nvml.ERROR_GPU_IS_LOST
}

func (mc *MetricsCollector) collectDeviceMetricsEnabled() bool {
	return mc.cfg != nil && mc.cfg.CollectDeviceMetrics
}

func (mc *MetricsCollector) slowPollTicks() uint64 {
	if mc.cfg == nil || mc.cfg.DriverPollInterval <= 0 || mc.cfg.DeviceMetricsPollInterval <= 0 {
		return 1
	}
	d := mc.cfg.DriverPollInterval
	s := mc.cfg.DeviceMetricsPollInterval
	if s <= d {
		return 1
	}
	return uint64((s + d - 1) / d)
}

func (mc *MetricsCollector) shouldRunSlowTier(state *deviceState, gpuIndex int) bool {
	if state != nil && state.invalidated {
		return false
	}
	if !state.primed {
		return true
	}
	slowTicks := mc.slowPollTicks()
	return (mc.tickCount % slowTicks) == (uint64(gpuIndex) % slowTicks)
}

func (mc *MetricsCollector) ensureSystemVersions() {
	if !mc.collectDeviceMetricsEnabled() {
		return
	}
	if mc.driverVersion == "" && mc.systemDriverVersionFn != nil {
		if ver, ret := mc.systemDriverVersionFn(); ret == nvml.SUCCESS {
			mc.driverVersion = ver
		}
	}
	if mc.cudaDriverVersion == "" && mc.systemCudaDriverVersionFn != nil {
		if ver, ret := mc.systemCudaDriverVersionFn(); ret == nvml.SUCCESS {
			mc.cudaDriverVersion = formatCudaDriverVersion(ver)
		}
	}
}

func formatCudaDriverVersion(v int) string {
	if v <= 0 {
		return ""
	}
	return fmt.Sprintf("%d.%d", v/1000, (v%1000)/10)
}

func (mc *MetricsCollector) discoverDevice(
	index int,
	device nvml.Device,
	uuid string,
	prev *deviceState,
) (*deviceState, bool) {
	modelName, ret := device.GetName()
	if ret != nvml.SUCCESS {
		mc.logNameErrorRateLimited(index, uuid, ret)
		if isDeviceInvalidatingError(ret) {
			if prev != nil {
				prev.info.Index = index
				prev.markInvalidated(mc)
			}
			return nil, false
		}
		if prev == nil || prev.info == nil || prev.info.ModelName == "" {
			return nil, false
		}
		modelName = prev.info.ModelName
	} else {
		mc.clearLookupErrorLog(index, "name")
	}

	var accountingEnabled bool
	if mode, ret := device.GetAccountingMode(); ret == nvml.SUCCESS {
		accountingEnabled = mode == nvml.FEATURE_ENABLED
	}

	info := &model.DeviceInfo{
		Uuid:              uuid,
		ModelName:         modelName,
		Index:             index,
		DriverVersion:     mc.driverVersion,
		CudaDriverVersion: mc.cudaDriverVersion,
		AccountingEnabled: accountingEnabled,
	}
	state := newDeviceState(info)
	state.carryOverFrom(prev)
	// Always track MIG mode regardless of COLLECT_DEVICE_METRICS so MIG on -> off clears
	// memoized container process-utilization unsupported flags.
	mc.populateMigMode(device, state)
	if mc.collectDeviceMetricsEnabled() && !state.invalidated {
		mc.populateStaticMetadata(device, state)
	}

	if !state.invalidated {
		if total, _, _, _, ok := state.queryMemory(device, mc); ok && total > 0 {
			info.TotalMemory = total
		} else if !state.capacityLogged {
			log.Printf("nvml: memory capacity unavailable for device %s; will retry on slow tier", uuid)
			state.capacityLogged = true
		}
	}

	return state, true
}

func (mc *MetricsCollector) populateMigMode(device nvml.Device, state *deviceState) {
	if cur, _, ret := device.GetMigMode(); ret == nvml.SUCCESS {
		state.info.MigEnabled = cur == nvml.DEVICE_MIG_ENABLE
	} else if isMetricUnsupportedError(ret) {
		state.caps.migCheckUnsupported = true
	} else if isDeviceInvalidatingError(ret) {
		state.markInvalidated(mc)
	}
}

func (mc *MetricsCollector) populateStaticMetadata(device nvml.Device, state *deviceState) {
	if pciInfo, ret := device.GetPciInfo(); ret == nvml.SUCCESS {
		busID := cInt8SliceToString(pciInfo.BusId[:])
		if busID == "" {
			busID = cInt8SliceToString(pciInfo.BusIdLegacy[:])
		}
		state.info.PciBusId = busID
	}
	if serial, ret := device.GetSerial(); ret == nvml.SUCCESS {
		state.info.Serial = serial
	}
	if arch, ret := device.GetArchitecture(); ret == nvml.SUCCESS {
		state.info.Architecture = architectureName(arch)
	} else {
		state.info.Architecture = unknownArchName
	}
}

func (mc *MetricsCollector) checkDeviceStateValid(
	index int,
	device nvml.Device,
	state *deviceState,
	slowTick bool,
) bool {
	if state == nil || state.invalidated || state.info.Index != index {
		return false
	}
	if slowTick && !state.caps.migCheckUnsupported {
		if cur, _, ret := device.GetMigMode(); ret == nvml.SUCCESS {
			if (cur == nvml.DEVICE_MIG_ENABLE) != state.info.MigEnabled {
				return false
			}
		} else if isMetricUnsupportedError(ret) {
			state.caps.migCheckUnsupported = true
		} else if isDeviceInvalidatingError(ret) {
			state.markInvalidated(mc)
			return false
		}
	}
	return true
}

func (s *deviceState) queryMemory(device nvml.Device, mc *MetricsCollector) (
	total, used, free uint64,
	reserved prometheus.OptionalFloat64,
	ok bool,
) {
	if !s.caps.memoryV2Unsupported {
		mem2, ret := device.GetMemoryInfo_v2()
		if ret == nvml.SUCCESS && mem2.Total > 0 {
			// Pass GetMemoryInfo_v2 fields through verbatim (Memory_v2.Used matches DCGM_FI_DEV_FB_USED_BYTES;
			// observed R595/R620 drivers report Used + Free + Reserved == Total).
			return mem2.Total, mem2.Used, mem2.Free, prometheus.ValidFloat64(float64(mem2.Reserved)), true
		}
		if isMetricUnsupportedError(ret) {
			s.caps.memoryV2Unsupported = true
		} else if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
			return 0, 0, 0, prometheus.OptionalFloat64{}, false
		}
	}
	if !s.caps.memoryV1Unsupported {
		mem1, ret := device.GetMemoryInfo()
		if ret == nvml.SUCCESS && mem1.Total > 0 {
			return mem1.Total, mem1.Used, mem1.Free, prometheus.OptionalFloat64{}, true
		}
		if isMetricUnsupportedError(ret) {
			s.caps.memoryV1Unsupported = true
		} else if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
		}
	}
	return 0, 0, 0, prometheus.OptionalFloat64{}, false
}

func (mc *MetricsCollector) collectDeviceFastTier(
	device nvml.Device,
	state *deviceState,
	sharedSm sharedGpuSamples,
) {
	if !mc.collectDeviceMetricsEnabled() || state == nil || state.invalidated || state.info.MigEnabled {
		return
	}
	reportZeroMedia := mc.cfg != nil && mc.cfg.ReportZeroMediaUtilization
	mc.collectDeviceUtilEngineWithPrefetch(
		device,
		state,
		&state.smUtil,
		nvml.GPU_UTILIZATION_SAMPLES,
		true,
		sharedSm,
		func() (float64, nvml.Return) {
			rates, ret := device.GetUtilizationRates()
			return float64(rates.Gpu), ret
		},
	)
	mc.collectDeviceUtilEngine(
		device,
		state,
		&state.memUtil,
		nvml.MEMORY_UTILIZATION_SAMPLES,
		true,
		func() (float64, nvml.Return) {
			rates, ret := device.GetUtilizationRates()
			return float64(rates.Memory), ret
		},
	)
	mc.collectDeviceUtilEngine(
		device,
		state,
		&state.encUtil,
		nvml.ENC_UTILIZATION_SAMPLES,
		reportZeroMedia,
		func() (float64, nvml.Return) {
			util, _, ret := device.GetEncoderUtilization()
			return float64(util), ret
		},
	)
	mc.collectDeviceUtilEngine(
		device,
		state,
		&state.decUtil,
		nvml.DEC_UTILIZATION_SAMPLES,
		reportZeroMedia,
		func() (float64, nvml.Return) {
			util, _, ret := device.GetDecoderUtilization()
			return float64(util), ret
		},
	)
}

func (mc *MetricsCollector) collectDeviceUtilEngine(
	device nvml.Device,
	state *deviceState,
	us *deviceUtilState,
	sampleType nvml.SamplingType,
	emitZero bool,
	fallback func() (float64, nvml.Return),
) {
	mc.collectDeviceUtilEngineWithPrefetch(
		device,
		state,
		us,
		sampleType,
		emitZero,
		sharedGpuSamples{},
		fallback,
	)
}

func (mc *MetricsCollector) collectDeviceUtilEngineWithPrefetch(
	device nvml.Device,
	state *deviceState,
	us *deviceUtilState,
	sampleType nvml.SamplingType,
	emitZero bool,
	prefetched sharedGpuSamples,
	fallback func() (float64, nvml.Return),
) {
	if us.unsupported || state.invalidated {
		return
	}
	if !us.useFallback {
		var valType nvml.ValueType
		var samples []nvml.Sample
		var ret nvml.Return
		if prefetched.available && prefetched.querySince <= us.lastSeenTs {
			valType, samples, ret = prefetched.valType, prefetched.samples, prefetched.ret
		} else {
			valType, samples, ret = device.GetSamples(sampleType, us.lastSeenTs)
		}
		if ret == nvml.SUCCESS {
			us.emptyNotFoundStreak = 0
			mc.integrateDeviceSamples(us, valType, samples, emitZero)
			return
		}
		if ret == nvml.ERROR_NOT_FOUND {
			if us.lastSeenTs > 0 && !prefetched.regressed && !prefetched.notFoundHandled {
				us.emptyNotFoundStreak++
				if us.emptyNotFoundStreak >= mc.regressionProbeCadenceTicks() {
					us.emptyNotFoundStreak = 0
					if mc.probeDeviceUtilTimestampRegression(device, sampleType, us) {
						return
					}
				}
			}
			us.sawGap = true
			if emitZero {
				us.emitted = true
			}
			us.markValidRead(mc.tickCount)
			return
		}
		if isMetricUnsupportedError(ret) {
			us.useFallback = true
		} else if isDeviceInvalidatingError(ret) {
			state.markInvalidated(mc)
			return
		} else {
			us.sawGap = true
			return
		}
	}

	val, ret := fallback()
	if ret == nvml.SUCCESS {
		if val >= 0 && val <= maxUtilPercent {
			delta := val * mc.pollIntervalSeconds()
			us.accumulated += delta
			if emitZero || delta > 0 {
				us.emitted = true
			}
			us.markValidRead(mc.tickCount)
		}
		return
	}
	if isMetricUnsupportedError(ret) {
		us.unsupported = true
	} else if isDeviceInvalidatingError(ret) {
		state.markInvalidated(mc)
	}
}

func (mc *MetricsCollector) probeDeviceUtilTimestampRegression(
	device nvml.Device,
	sampleType nvml.SamplingType,
	us *deviceUtilState,
) bool {
	_, probeSamples, probeRet := device.GetSamples(sampleType, 0)
	if probeRet != nvml.SUCCESS {
		return false
	}
	var rawMax0 uint64
	for _, s := range probeSamples {
		if s.TimeStamp > rawMax0 {
			rawMax0 = s.TimeStamp
		}
	}
	if rawMax0 == 0 || rawMax0 >= us.lastSeenTs {
		return false
	}
	// Backwards driver timestamp epoch: re-prime cursor without replaying history.
	us.lastSeenTs = rawMax0
	us.samplePeriodSec = 0
	us.sawGap = false
	us.markValidRead(mc.tickCount)
	return true
}

func (mc *MetricsCollector) pollIntervalSeconds() float64 {
	if mc.defaultUtilSampleInterval > 0 {
		return mc.defaultUtilSampleInterval
	}
	if mc.cfg != nil && mc.cfg.DriverPollInterval > 0 {
		return mc.cfg.DriverPollInterval.Seconds()
	}
	return 1.0
}

func noEvictionHorizonForPollSeconds(pollIntervalSec float64) float64 {
	return min(maxNoEvictionHorizonSec, max(minNoEvictionHorizonSec, noEvictionPollMultiplier*pollIntervalSec))
}

func (mc *MetricsCollector) noEvictionHorizonSeconds() float64 {
	return noEvictionHorizonForPollSeconds(mc.pollIntervalSeconds())
}

type decodedSample struct {
	ts    uint64
	val   float64
	valid bool
}

func (mc *MetricsCollector) integrateDeviceSamples(
	us *deviceUtilState,
	valType nvml.ValueType,
	samples []nvml.Sample,
	emitZero bool,
) {
	if len(samples) == 0 {
		if emitZero {
			us.emitted = true
		}
		us.markValidRead(mc.tickCount)
		return
	}

	decoded := make([]decodedSample, 0, len(samples))
	var newestAllTs uint64
	var newestValidTs uint64
	for _, s := range samples {
		if s.TimeStamp == 0 {
			continue
		}
		if s.TimeStamp > newestAllTs {
			newestAllTs = s.TimeStamp
		}
		val, ok := decodeNVMLValue(valType, s.SampleValue)
		valid := ok && val >= 0 && val <= maxUtilPercent
		if valid && s.TimeStamp > newestValidTs {
			newestValidTs = s.TimeStamp
		}
		decoded = append(decoded, decodedSample{ts: s.TimeStamp, val: val, valid: valid})
	}
	if newestAllTs == 0 {
		return
	}

	// Driver reset or timestamp regression: re-prime cursor without negative delta.
	if us.lastSeenTs > 0 && newestAllTs < us.lastSeenTs {
		us.lastSeenTs = newestAllTs
		us.sawGap = false
		if newestValidTs > 0 {
			if emitZero {
				us.emitted = true
			}
			us.markValidRead(mc.tickCount)
		}
		return
	}

	sort.Slice(decoded, func(i, j int) bool {
		return decoded[i].ts < decoded[j].ts
	})

	if period, ok := medianDecodedSamplePeriodSec(decoded); ok {
		us.samplePeriodSec = period
	}

	// If NVML returned non-empty samples that were all unavailable sentinels (e.g. MaxUint32),
	// consume their timestamps so a subsequent valid sample does not stretch across the unavailable
	// interval, while withholding emission if never emitted.
	if newestValidTs == 0 {
		if newestAllTs > us.lastSeenTs {
			us.lastSeenTs = newestAllTs
			us.sawGap = false
		}
		return
	}

	// Prime cursor on first observation without injecting historical pre-startup utilization.
	if us.lastSeenTs == 0 {
		us.lastSeenTs = newestAllTs
		us.sawGap = false
		if emitZero {
			us.emitted = true
		}
		us.markValidRead(mc.tickCount)
		return
	}

	added, anyValidAfterCursor := mc.accumulateDecodedSamples(us, decoded, newestAllTs)
	us.accumulated += added
	if newestAllTs > us.lastSeenTs {
		us.lastSeenTs = newestAllTs
	}
	us.sawGap = false
	if (anyValidAfterCursor && emitZero) || added > 0 {
		us.emitted = true
	}
	if anyValidAfterCursor || newestValidTs > 0 {
		us.markValidRead(mc.tickCount)
	}
}

func (mc *MetricsCollector) accumulateDecodedSamples(
	us *deviceUtilState,
	decoded []decodedSample,
	newestAllTs uint64,
) (float64, bool) {
	totalSpanSec := float64(newestAllTs-us.lastSeenTs) / microSecondsInSecond
	horizonSec := mc.noEvictionHorizonSeconds()
	hasGapOrEviction := us.sawGap || totalSpanSec > horizonSec

	prevTs := us.lastSeenTs
	firstAfterCursor := true
	var added float64
	anyValid := false
	for _, s := range decoded {
		if s.ts <= us.lastSeenTs {
			continue
		}
		if !s.valid {
			// Consume unavailable time slice without attributing it to the next valid sample.
			prevTs = s.ts
			firstAfterCursor = false
			continue
		}
		anyValid = true
		dt := float64(s.ts-prevTs) / microSecondsInSecond
		if (firstAfterCursor && hasGapOrEviction) || dt > horizonSec {
			dt = mc.boundPostGapDelta(dt, us.samplePeriodSec)
		}
		firstAfterCursor = false
		added += s.val * dt
		prevTs = s.ts
	}
	return added, anyValid
}

func (mc *MetricsCollector) boundPostGapDelta(dt, samplePeriodSec float64) float64 {
	if samplePeriodSec > 0 && dt > samplePeriodSec {
		return samplePeriodSec
	}
	pollSec := mc.pollIntervalSeconds()
	if samplePeriodSec == 0 && dt > pollSec {
		return pollSec
	}
	return dt
}

func medianDecodedSamplePeriodSec(decoded []decodedSample) (float64, bool) {
	if len(decoded) < 2 {
		return 0, false
	}
	var stackBuf [16]uint64
	deltas := stackBuf[:0]
	if len(decoded)-1 > len(stackBuf) {
		deltas = make([]uint64, 0, len(decoded)-1)
	}
	for i := 1; i < len(decoded); i++ {
		if decoded[i].ts > decoded[i-1].ts {
			dt := decoded[i].ts - decoded[i-1].ts
			if dt >= minValidSampleDeltaUs {
				deltas = append(deltas, dt)
			}
		}
	}
	return medianDeltaMicrosecondsToSec(deltas)
}

func medianDeltaMicrosecondsToSec(deltas []uint64) (float64, bool) {
	if len(deltas) == 0 {
		return 0, false
	}
	sort.Slice(deltas, func(i, j int) bool { return deltas[i] < deltas[j] })
	mid := len(deltas) / 2
	if len(deltas)%2 == 1 {
		return float64(deltas[mid]) / microSecondsInSecond, true
	}
	avg := float64(deltas[mid-1]+deltas[mid]) / 2.0
	return avg / microSecondsInSecond, true
}

func (mc *MetricsCollector) collectDeviceSlowTier(device nvml.Device, state *deviceState) {
	if state == nil || state.invalidated {
		return
	}
	if !mc.collectDeviceMetricsEnabled() {
		// Re-validate TotalMemory on every slow-tier tick so known -> restricted -> recovered
		// transitions stay accurate even when full device metrics are disabled.
		if total, _, _, _, ok := state.queryMemory(device, mc); ok && total > 0 {
			state.info.TotalMemory = total
		} else {
			state.info.TotalMemory = 0
		}
		if !state.invalidated {
			state.primed = true
		}
		return
	}

	// Reset slow-tier readings each slow pass so failed gauges omit rather than serve stale values.
	var snap deviceSlowTelemetry

	if total, used, free, reserved, ok := state.queryMemory(device, mc); ok {
		state.info.TotalMemory = total
		snap.memoryUsedBytes = prometheus.ValidFloat64(float64(used))
		snap.memoryFreeBytes = prometheus.ValidFloat64(float64(free))
		snap.memoryReservedBytes = reserved
	} else {
		state.info.TotalMemory = 0
	}
	if state.invalidated {
		return
	}

	state.collectClocks(device, mc, &snap)
	state.collectClockThrottleReasons(device, mc, &snap)
	pcieTxFromGpm, pcieRxFromGpm := mc.collectDeviceGpm(device, state, &snap)
	state.collectPcieThroughputFallback(device, mc, &snap, !pcieTxFromGpm, !pcieRxFromGpm)
	mc.collectFieldValues(device, state, &snap)
	if state.invalidated {
		return
	}

	state.slowSnapshot = snap
	state.primed = true
}

func (s *deviceState) collectClocks(device nvml.Device, mc *MetricsCollector, snap *deviceSlowTelemetry) {
	if !s.caps.smClockUnsupported {
		if mhz, ret := device.GetClockInfo(nvml.CLOCK_SM); ret == nvml.SUCCESS {
			snap.smClockHertz = prometheus.ValidFloat64(float64(mhz) * mhzToHz)
		} else if isMetricUnsupportedError(ret) {
			s.caps.smClockUnsupported = true
		} else if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
			return
		}
	}
	if !s.caps.memClockUnsupported {
		if mhz, ret := device.GetClockInfo(nvml.CLOCK_MEM); ret == nvml.SUCCESS {
			snap.memoryClockHertz = prometheus.ValidFloat64(float64(mhz) * mhzToHz)
		} else if isMetricUnsupportedError(ret) {
			s.caps.memClockUnsupported = true
		} else if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
		}
	}
}

func (s *deviceState) collectClockThrottleReasons(
	device nvml.Device,
	mc *MetricsCollector,
	snap *deviceSlowTelemetry,
) {
	if !s.caps.clockEventUnsupported {
		if reasons, ret := device.GetCurrentClocksEventReasons(); ret == nvml.SUCCESS {
			snap.clockThrottleReasonsBitmask = prometheus.ValidFloat64(float64(reasons))
			return
		} else if isMetricUnsupportedError(ret) {
			s.caps.clockEventUnsupported = true
		} else if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
			return
		}
	}
	if !s.caps.clockThrottleUnsupported {
		if reasons, ret := device.GetCurrentClocksThrottleReasons(); ret == nvml.SUCCESS {
			snap.clockThrottleReasonsBitmask = prometheus.ValidFloat64(float64(reasons))
		} else if isMetricUnsupportedError(ret) {
			s.caps.clockThrottleUnsupported = true
		} else if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
		}
	}
}

func (s *deviceState) collectPcieThroughputFallback(
	device nvml.Device,
	mc *MetricsCollector,
	snap *deviceSlowTelemetry,
	needTx, needRx bool,
) {
	if s.invalidated {
		return
	}
	if needTx && !s.caps.pcieTxUnsupported {
		if kbps, ret := device.GetPcieThroughput(nvml.PCIE_UTIL_TX_BYTES); ret == nvml.SUCCESS {
			snap.pcieTxBytesPerSecond = prometheus.ValidFloat64(float64(kbps) * kbToBytes)
		} else if isMetricUnsupportedError(ret) {
			s.caps.pcieTxUnsupported = true
		} else if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
			return
		}
	}
	if needRx && !s.caps.pcieRxUnsupported {
		if kbps, ret := device.GetPcieThroughput(nvml.PCIE_UTIL_RX_BYTES); ret == nvml.SUCCESS {
			snap.pcieRxBytesPerSecond = prometheus.ValidFloat64(float64(kbps) * kbToBytes)
		} else if isMetricUnsupportedError(ret) {
			s.caps.pcieRxUnsupported = true
		} else if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
		}
	}
}

func (s *deviceState) initFieldBatch(device nvml.Device, mc *MetricsCollector) {
	if !s.fieldsInit {
		s.fieldsInit = true
		s.activeFields = []nvml.FieldValue{
			{FieldId: nvml.FI_DEV_GPU_TEMP},
			{FieldId: nvml.FI_DEV_MEMORY_TEMP},
			{FieldId: nvml.FI_DEV_POWER_AVERAGE, ScopeId: nvml.POWER_SCOPE_GPU},
			{FieldId: nvml.FI_DEV_TOTAL_ENERGY_CONSUMPTION},
			{FieldId: nvml.FI_DEV_PCIE_REPLAY_COUNTER},
			{FieldId: nvml.FI_DEV_PERF_POLICY_POWER},
			{FieldId: nvml.FI_DEV_PERF_POLICY_THERMAL},
			{FieldId: nvml.FI_DEV_PERF_POLICY_SYNC_BOOST},
			{FieldId: nvml.FI_DEV_PERF_POLICY_BOARD_LIMIT},
			{FieldId: nvml.FI_DEV_PERF_POLICY_LOW_UTILIZATION},
			{FieldId: nvml.FI_DEV_PERF_POLICY_RELIABILITY},
			{FieldId: nvml.FI_DEV_REMAPPED_COR},
			{FieldId: nvml.FI_DEV_REMAPPED_UNC},
			{FieldId: nvml.FI_DEV_REMAPPED_FAILURE},
		}
	}

	if s.nvlinkSource == nvlinkSourceUnknown {
		s.detectNvlinkSourceOnce(device, mc)
	}
	if !s.nvlinkFieldsAdded && s.nvlinkSource != nvlinkSourceUnknown {
		s.nvlinkFieldsAdded = true
		switch s.nvlinkSource {
		case nvlinkSourceThroughputData:
			s.activeFields = append(s.activeFields,
				nvml.FieldValue{FieldId: nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_TX, ScopeId: nvlinkScopeAll},
				nvml.FieldValue{FieldId: nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_RX, ScopeId: nvlinkScopeAll},
			)
		case nvlinkSourcePerLinkCount:
			for _, link := range s.activeNvLinks {
				s.activeFields = append(s.activeFields,
					nvml.FieldValue{FieldId: nvml.FI_DEV_NVLINK_COUNT_XMIT_BYTES, ScopeId: link},
					nvml.FieldValue{FieldId: nvml.FI_DEV_NVLINK_COUNT_RCV_BYTES, ScopeId: link},
				)
			}
		}
	}
}

// detectNvlinkSourceOnce locks one NVLink byte-counter source per device lifetime so
// Prometheus rate() never sees a mid-lifetime source switch. Transient driver errors leave
// nvlinkSourceUnknown so the next slow-tier tick retries instead of disabling NVLink forever.
func (s *deviceState) detectNvlinkSourceOnce(device nvml.Device, mc *MetricsCollector) {
	if s.nvlinkSource != nvlinkSourceUnknown {
		return
	}

	activeLinks, linksComplete := s.probeActiveNvLinks(device, mc)
	if s.invalidated {
		return
	}
	if len(activeLinks) == 0 {
		if linksComplete {
			s.nvlinkSource = nvlinkSourceNone
		}
		return
	}

	dataOK, dataPermanentUnsupported := s.probeThroughputDataNvlink(device, mc)
	if s.invalidated {
		return
	}
	if dataOK {
		s.nvlinkSource = nvlinkSourceThroughputData
		if linksComplete {
			s.activeNvLinks = activeLinks
		}
		return
	}

	if !linksComplete {
		// Do not lock per-link counters onto an incomplete active-link set after a transient
		// GetNvLinkState failure; leave nvlinkSourceUnknown so the next slow-tier poll retries.
		return
	}

	perLinkOK, perLinkPermanentUnsupported := s.probePerLinkCountNvlink(device, mc, activeLinks)
	if s.invalidated {
		return
	}
	if perLinkOK {
		s.nvlinkSource = nvlinkSourcePerLinkCount
		s.activeNvLinks = activeLinks
		return
	}

	if dataPermanentUnsupported && perLinkPermanentUnsupported {
		s.nvlinkSource = nvlinkSourceNone
	}
}

func (s *deviceState) probeActiveNvLinks(device nvml.Device, mc *MetricsCollector) ([]uint32, bool) {
	activeLinks := make([]uint32, 0, nvml.NVLINK_MAX_LINKS)
	complete := true
	for link := 0; link < nvml.NVLINK_MAX_LINKS; link++ {
		state, ret := device.GetNvLinkState(link)
		if isMetricUnsupportedError(ret) {
			break
		}
		if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
			return nil, false
		}
		if ret != nvml.SUCCESS {
			complete = false
			continue
		}
		if state == nvml.FEATURE_ENABLED {
			activeLinks = append(activeLinks, uint32(link))
		}
	}
	return activeLinks, complete
}

func (s *deviceState) probeThroughputDataNvlink(
	device nvml.Device,
	mc *MetricsCollector,
) (ok, permanentUnsupported bool) {
	probe := []nvml.FieldValue{
		{FieldId: nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_TX, ScopeId: nvlinkScopeAll},
		{FieldId: nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_RX, ScopeId: nvlinkScopeAll},
	}
	ret := device.GetFieldValues(probe)
	if isDeviceInvalidatingError(ret) {
		s.markInvalidated(mc)
		return false, false
	}
	if isMetricUnsupportedError(ret) {
		return false, true
	}
	if ret != nvml.SUCCESS {
		return false, false
	}
	r0 := nvml.Return(probe[0].NvmlReturn)
	r1 := nvml.Return(probe[1].NvmlReturn)
	if isDeviceInvalidatingError(r0) || isDeviceInvalidatingError(r1) {
		s.markInvalidated(mc)
		return false, false
	}
	if r0 == nvml.SUCCESS && r1 == nvml.SUCCESS {
		return true, false
	}
	return false, isMetricUnsupportedError(r0) || isMetricUnsupportedError(r1)
}

func (s *deviceState) probePerLinkCountNvlink(
	device nvml.Device,
	mc *MetricsCollector,
	activeLinks []uint32,
) (ok, permanentUnsupported bool) {
	perLinkProbe := make([]nvml.FieldValue, 0, len(activeLinks)*2)
	for _, link := range activeLinks {
		perLinkProbe = append(perLinkProbe,
			nvml.FieldValue{FieldId: nvml.FI_DEV_NVLINK_COUNT_XMIT_BYTES, ScopeId: link},
			nvml.FieldValue{FieldId: nvml.FI_DEV_NVLINK_COUNT_RCV_BYTES, ScopeId: link},
		)
	}
	ret := device.GetFieldValues(perLinkProbe)
	if isDeviceInvalidatingError(ret) {
		s.markInvalidated(mc)
		return false, false
	}
	if isMetricUnsupportedError(ret) {
		return false, true
	}
	if ret != nvml.SUCCESS {
		return false, false
	}
	allOK := true
	anyPermanent := false
	for _, fv := range perLinkProbe {
		fRet := nvml.Return(fv.NvmlReturn)
		if isDeviceInvalidatingError(fRet) {
			s.markInvalidated(mc)
			return false, false
		}
		if fRet != nvml.SUCCESS {
			allOK = false
			if isMetricUnsupportedError(fRet) {
				anyPermanent = true
			}
		}
	}
	return allOK, anyPermanent
}

func (mc *MetricsCollector) collectFieldValues(device nvml.Device, s *deviceState, snap *deviceSlowTelemetry) {
	if s.invalidated {
		return
	}
	s.initFieldBatch(device, mc)
	if s.invalidated {
		return
	}

	if s.fieldValuesScratch == nil {
		s.fieldValuesScratch = make(map[fieldKey]float64, len(s.activeFields))
	} else {
		clear(s.fieldValuesScratch)
	}
	values := s.fieldValuesScratch

	if n := len(s.activeFields); n > 0 {
		if cap(s.fieldBatchScratch) < n {
			s.fieldBatchScratch = make([]nvml.FieldValue, n)
		}
		batch := s.fieldBatchScratch[:n]
		for i, f := range s.activeFields {
			batch[i] = nvml.FieldValue{FieldId: f.FieldId, ScopeId: f.ScopeId}
		}
		ret := device.GetFieldValues(batch)
		if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
			return
		}
		if ret == nvml.SUCCESS {
			if s.processFieldBatch(batch, values) {
				s.markInvalidated(mc)
				return
			}
		}
	}

	mc.applyFieldValuesAndFallbacks(device, s, values, snap)
}

func (s *deviceState) processFieldBatch(batch []nvml.FieldValue, values map[fieldKey]float64) bool {
	for _, fv := range batch {
		if isDeviceInvalidatingError(nvml.Return(fv.NvmlReturn)) {
			return true
		}
	}
	kept := s.activeFields[:0]
	for _, fv := range batch {
		key := fieldKey{fieldID: fv.FieldId, scopeID: fv.ScopeId}
		fRet := nvml.Return(fv.NvmlReturn)
		if isMetricUnsupportedError(fRet) && !isNvlinkField(fv.FieldId) {
			s.prunedFields[key] = true
			continue
		}
		kept = append(kept, nvml.FieldValue{FieldId: fv.FieldId, ScopeId: fv.ScopeId})
		if fRet == nvml.SUCCESS {
			if v, ok := decodeNVMLValue(nvml.ValueType(fv.ValueType), fv.Value); ok {
				values[key] = v
			}
		}
	}
	s.activeFields = kept
	return false
}

func isNvlinkField(fieldID uint32) bool {
	return fieldID == nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_TX ||
		fieldID == nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_RX ||
		fieldID == nvml.FI_DEV_NVLINK_COUNT_XMIT_BYTES ||
		fieldID == nvml.FI_DEV_NVLINK_COUNT_RCV_BYTES
}

func (mc *MetricsCollector) applyFieldValuesAndFallbacks(
	device nvml.Device,
	s *deviceState,
	values map[fieldKey]float64,
	snap *deviceSlowTelemetry,
) {
	// Temperature (FI_DEV_GPU_TEMP -> GetTemperatureV().V1() -> GetTemperature(TEMPERATURE_GPU))
	if v, ok := values[fieldKey{fieldID: nvml.FI_DEV_GPU_TEMP}]; ok {
		snap.temperatureCelsius = prometheus.ValidFloat64(v)
	} else {
		mc.collectTemperatureFallback(device, s, snap)
		if s.invalidated {
			return
		}
	}

	if v, ok := values[fieldKey{fieldID: nvml.FI_DEV_MEMORY_TEMP}]; ok {
		snap.memoryTemperatureCelsius = prometheus.ValidFloat64(v)
	}

	if !s.applyPowerAndEnergyFallbacks(device, mc, values, snap) {
		return
	}

	if v, ok := values[fieldKey{fieldID: nvml.FI_DEV_PCIE_REPLAY_COUNTER}]; ok {
		snap.pcieReplayTotal = prometheus.ValidFloat64(v)
	}

	if !s.applyViolationFallbacks(device, mc, values, snap) {
		return
	}

	// Row remapper
	if v, ok := values[fieldKey{fieldID: nvml.FI_DEV_REMAPPED_COR}]; ok {
		snap.rowRemapCorrectableTotal = prometheus.ValidFloat64(v)
	}
	if v, ok := values[fieldKey{fieldID: nvml.FI_DEV_REMAPPED_UNC}]; ok {
		snap.rowRemapUncorrectableTotal = prometheus.ValidFloat64(v)
	}
	if v, ok := values[fieldKey{fieldID: nvml.FI_DEV_REMAPPED_FAILURE}]; ok {
		snap.rowRemapFailed = prometheus.ValidFloat64(v)
	}

	s.applyNvlinkValues(values, snap)
}

func (s *deviceState) applyPowerAndEnergyFallbacks(
	device nvml.Device,
	mc *MetricsCollector,
	values map[fieldKey]float64,
	snap *deviceSlowTelemetry,
) bool {
	// Power usage (FI_DEV_POWER_AVERAGE -> GetPowerUsage)
	if v, ok := values[fieldKey{fieldID: nvml.FI_DEV_POWER_AVERAGE, scopeID: nvml.POWER_SCOPE_GPU}]; ok {
		snap.powerUsageWatts = prometheus.ValidFloat64(v / milliToUnit)
	} else if !s.caps.powerLegacyUnsupported {
		if mw, ret := device.GetPowerUsage(); ret == nvml.SUCCESS {
			snap.powerUsageWatts = prometheus.ValidFloat64(float64(mw) / milliToUnit)
		} else if isMetricUnsupportedError(ret) {
			s.caps.powerLegacyUnsupported = true
		} else if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
			return false
		}
	}

	// Total energy consumption (FI_DEV_TOTAL_ENERGY_CONSUMPTION -> GetTotalEnergyConsumption)
	if v, ok := values[fieldKey{fieldID: nvml.FI_DEV_TOTAL_ENERGY_CONSUMPTION}]; ok {
		snap.energyConsumptionJoulesTotal = prometheus.ValidFloat64(v / milliToUnit)
	} else if !s.caps.energyLegacyUnsupported {
		if mj, ret := device.GetTotalEnergyConsumption(); ret == nvml.SUCCESS {
			snap.energyConsumptionJoulesTotal = prometheus.ValidFloat64(float64(mj) / milliToUnit)
		} else if isMetricUnsupportedError(ret) {
			s.caps.energyLegacyUnsupported = true
		} else if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
			return false
		}
	}
	return true
}

func (s *deviceState) applyViolationFallbacks(
	device nvml.Device,
	mc *MetricsCollector,
	values map[fieldKey]float64,
	snap *deviceSlowTelemetry,
) bool {
	// Violations (FI_DEV_PERF_POLICY_* -> GetViolationStatus)
	for _, vm := range violationMappings {
		if v, ok := values[fieldKey{fieldID: vm.fieldID}]; ok {
			vm.set(snap, prometheus.ValidFloat64(v/nanoToSeconds))
			continue
		}
		if s.caps.violationUnsupported[vm.policy] {
			continue
		}
		if vt, ret := device.GetViolationStatus(vm.policy); ret == nvml.SUCCESS {
			vm.set(snap, prometheus.ValidFloat64(float64(vt.ViolationTime)/nanoToSeconds))
		} else if isMetricUnsupportedError(ret) {
			// GetViolationStatus is deprecated in CUDA 13.0 and may return ERROR_INVALID_ARGUMENT
			// for unsupported policies on healthy GPUs; treat as metric-unsupported, never invalidating.
			s.caps.violationUnsupported[vm.policy] = true
		} else if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
			return false
		}
	}
	return true
}

func (mc *MetricsCollector) collectTemperatureFallback(
	device nvml.Device,
	s *deviceState,
	snap *deviceSlowTelemetry,
) {
	if !s.caps.tempVUnsupported && mc.getTemperatureVFn != nil {
		if tv, ret := mc.getTemperatureVFn(device); ret == nvml.SUCCESS {
			snap.temperatureCelsius = prometheus.ValidFloat64(float64(tv.Temperature))
			return
		} else if isMetricUnsupportedError(ret) {
			s.caps.tempVUnsupported = true
		} else if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
			return
		}
	}
	if !s.caps.tempLegacyUnsupported {
		if temp, ret := device.GetTemperature(nvml.TEMPERATURE_GPU); ret == nvml.SUCCESS {
			snap.temperatureCelsius = prometheus.ValidFloat64(float64(temp))
		} else if isMetricUnsupportedError(ret) {
			s.caps.tempLegacyUnsupported = true
		} else if isDeviceInvalidatingError(ret) {
			s.markInvalidated(mc)
		}
	}
}

func (s *deviceState) applyNvlinkValues(values map[fieldKey]float64, snap *deviceSlowTelemetry) {
	switch s.nvlinkSource {
	case nvlinkSourceThroughputData:
		if tx, ok := values[fieldKey{fieldID: nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_TX, scopeID: nvlinkScopeAll}]; ok {
			snap.nvlinkTxBytesTotal = prometheus.ValidFloat64(tx * kibToBytes)
		}
		if rx, ok := values[fieldKey{fieldID: nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_RX, scopeID: nvlinkScopeAll}]; ok {
			snap.nvlinkRxBytesTotal = prometheus.ValidFloat64(rx * kibToBytes)
		}
	case nvlinkSourcePerLinkCount:
		// Guard against incomplete lane sums: omit the aggregate if any active link failed.
		var txSum, rxSum float64
		txComplete, rxComplete := len(s.activeNvLinks) > 0, len(s.activeNvLinks) > 0
		for _, link := range s.activeNvLinks {
			if tx, ok := values[fieldKey{fieldID: nvml.FI_DEV_NVLINK_COUNT_XMIT_BYTES, scopeID: link}]; ok {
				txSum += tx
			} else {
				txComplete = false
			}
			if rx, ok := values[fieldKey{fieldID: nvml.FI_DEV_NVLINK_COUNT_RCV_BYTES, scopeID: link}]; ok {
				rxSum += rx
			} else {
				rxComplete = false
			}
		}
		if txComplete {
			snap.nvlinkTxBytesTotal = prometheus.ValidFloat64(txSum)
		}
		if rxComplete {
			snap.nvlinkRxBytesTotal = prometheus.ValidFloat64(rxSum)
		}
	}
}

func (mc *MetricsCollector) publishDeviceSnapshot() {
	if mc.gmp == nil || mc.gmp.DeviceCollector == nil {
		return
	}
	states := make([]*deviceState, 0, len(mc.deviceStates))
	for _, st := range mc.deviceStates {
		states = append(states, st)
	}
	sort.Slice(states, func(i, j int) bool {
		if states[i].info.Index != states[j].info.Index {
			return states[i].info.Index < states[j].info.Index
		}
		return states[i].info.Uuid < states[j].info.Uuid
	})

	devices := make([]prometheus.DeviceTelemetry, 0, len(states))
	collectAll := mc.collectDeviceMetricsEnabled()
	nodeName := ""
	if mc.cfg != nil {
		nodeName = mc.cfg.NodeName
	}

	for _, st := range states {
		devices = append(devices, mc.buildDeviceTelemetry(nodeName, st, collectAll))
	}

	if collectAll && mc.xid != nil {
		mc.pruneExpiredRetainedXids()
		retainedUUIDs := make([]string, 0, len(mc.xid.retainedByUID))
		for uuid := range mc.xid.retainedByUID {
			if _, active := mc.deviceStates[uuid]; !active {
				retainedUUIDs = append(retainedUUIDs, uuid)
			}
		}
		sort.Strings(retainedUUIDs)
		for _, uuid := range retainedUUIDs {
			entry := mc.xid.retainedByUID[uuid]
			devices = append(devices, prometheus.DeviceTelemetry{
				Node:      nodeName,
				GpuUuid:   entry.uuid,
				GpuModel:  entry.modelName,
				XidErrors: buildXidErrorCounts(entry.counts),
			})
		}
	}

	mc.gmp.DeviceCollector.Update(&prometheus.DeviceSnapshot{Devices: devices})
}

func (mc *MetricsCollector) utilStalenessTicks() uint64 {
	return max(minUtilStalenessTicks, mc.slowPollTicks())
}

func (mc *MetricsCollector) gpmStalenessTicks() uint64 {
	return gpmStalenessSlowMult * mc.utilStalenessTicks()
}

func (mc *MetricsCollector) isDeviceStatePublishable(st *deviceState) bool {
	if st == nil || st.info == nil || mc.countFailed || st.invalidated || !st.hasSeenTick {
		return false
	}
	return mc.tickCount <= st.lastSeenTick || mc.tickCount-st.lastSeenTick <= mc.utilStalenessTicks()
}

func (mc *MetricsCollector) isUtilCounterPublishable(us *deviceUtilState) bool {
	if us == nil || !us.emitted || us.unsupported || !us.hasValidRead {
		return false
	}
	return mc.tickCount <= us.lastValidTick || mc.tickCount-us.lastValidTick <= mc.utilStalenessTicks()
}

func (mc *MetricsCollector) isGpmCounterPublishable(c *gpmCounterState) bool {
	if c == nil || !c.emitted || !c.hasValidRead {
		return false
	}
	return mc.tickCount <= c.lastValidTick || mc.tickCount-c.lastValidTick <= mc.gpmStalenessTicks()
}

func (mc *MetricsCollector) isUnhealthyXidWithinRetention(st *deviceState) bool {
	since := st.invalidatedAt
	if mc.countFailed && (since.IsZero() || (!mc.countFailedAt.IsZero() && mc.countFailedAt.Before(since))) {
		since = mc.countFailedAt
	}
	if since.IsZero() {
		return true
	}
	return !mc.now().After(since.Add(mc.xidRetentionDuration()))
}

func (mc *MetricsCollector) buildDeviceTelemetry(
	nodeName string,
	st *deviceState,
	collectAll bool,
) prometheus.DeviceTelemetry {
	dt := prometheus.DeviceTelemetry{
		Node:     nodeName,
		GpuUuid:  st.info.Uuid,
		GpuModel: st.info.ModelName,
	}
	if !mc.isDeviceStatePublishable(st) {
		if collectAll && mc.isUnhealthyXidWithinRetention(st) {
			dt.XidErrors = mc.xidErrorsForDevice(st.info.Uuid)
		}
		return dt
	}

	if st.info.TotalMemory > 0 {
		dt.MemoryTotalBytes = prometheus.ValidFloat64(float64(st.info.TotalMemory))
	}
	if !collectAll {
		return dt
	}

	dt.InfoPresent = true
	dt.Info = prometheus.DeviceInfoLabels{
		GpuIndex:          strconv.Itoa(st.info.Index),
		DriverVersion:     st.info.DriverVersion,
		CudaDriverVersion: st.info.CudaDriverVersion,
		PciBusId:          st.info.PciBusId,
		Serial:            st.info.Serial,
		Architecture:      st.info.Architecture,
		MigEnabled:        strconv.FormatBool(st.info.MigEnabled),
	}
	if !st.info.MigEnabled {
		if mc.isUtilCounterPublishable(&st.smUtil) {
			dt.SmUtilPercentSecondsTotal = prometheus.ValidFloat64(st.smUtil.accumulated)
		}
		if mc.isUtilCounterPublishable(&st.memUtil) {
			dt.MemoryUtilPercentSecondsTotal = prometheus.ValidFloat64(st.memUtil.accumulated)
		}
		if mc.isUtilCounterPublishable(&st.encUtil) {
			dt.EncUtilPercentSecondsTotal = prometheus.ValidFloat64(st.encUtil.accumulated)
		}
		if mc.isUtilCounterPublishable(&st.decUtil) {
			dt.DecUtilPercentSecondsTotal = prometheus.ValidFloat64(st.decUtil.accumulated)
		}
	}

	s := &st.slowSnapshot
	dt.MemoryUsedBytes = s.memoryUsedBytes
	dt.MemoryFreeBytes = s.memoryFreeBytes
	dt.MemoryReservedBytes = s.memoryReservedBytes
	dt.SmClockHertz = s.smClockHertz
	dt.MemoryClockHertz = s.memoryClockHertz
	dt.TemperatureCelsius = s.temperatureCelsius
	dt.MemoryTemperatureCelsius = s.memoryTemperatureCelsius
	dt.PowerUsageWatts = s.powerUsageWatts
	dt.EnergyConsumptionJoulesTotal = s.energyConsumptionJoulesTotal
	dt.PcieTxBytesPerSecond = s.pcieTxBytesPerSecond
	dt.PcieRxBytesPerSecond = s.pcieRxBytesPerSecond
	dt.NvlinkTxBytesTotal = s.nvlinkTxBytesTotal
	dt.NvlinkRxBytesTotal = s.nvlinkRxBytesTotal
	dt.PcieReplayTotal = s.pcieReplayTotal
	dt.PowerViolationSecondsTotal = s.powerViolationSecondsTotal
	dt.ThermalViolationSecondsTotal = s.thermalViolationSecondsTotal
	dt.SyncBoostViolationSecondsTotal = s.syncBoostViolationSecondsTotal
	dt.BoardLimitViolationSecondsTotal = s.boardLimitViolationSecondsTotal
	dt.LowUtilViolationSecondsTotal = s.lowUtilViolationSecondsTotal
	dt.ReliabilityViolationSecondsTotal = s.reliabilityViolationSecondsTotal
	dt.ClockThrottleReasonsBitmask = s.clockThrottleReasonsBitmask
	dt.RowRemapCorrectableTotal = s.rowRemapCorrectableTotal
	dt.RowRemapUncorrectableTotal = s.rowRemapUncorrectableTotal
	dt.RowRemapFailed = s.rowRemapFailed

	if !st.info.MigEnabled && (!st.gpm.probed || st.gpm.supported) {
		if mc.isGpmCounterPublishable(&st.gpm.grEngine) {
			dt.GrEngineActivePercentSecondsTotal = prometheus.ValidFloat64(st.gpm.grEngine.accumulated)
		}
		if mc.isGpmCounterPublishable(&st.gpm.tensor) {
			dt.TensorActivePercentSecondsTotal = prometheus.ValidFloat64(st.gpm.tensor.accumulated)
		}
		if mc.isGpmCounterPublishable(&st.gpm.dram) {
			dt.DramActivePercentSecondsTotal = prometheus.ValidFloat64(st.gpm.dram.accumulated)
		}
	}

	dt.XidErrors = mc.xidErrorsForDevice(st.info.Uuid)
	return dt
}

func decodeNVMLValue(valueType nvml.ValueType, raw [8]byte) (float64, bool) {
	switch valueType {
	case nvml.VALUE_TYPE_DOUBLE:
		v := math.Float64frombits(binary.NativeEndian.Uint64(raw[:]))
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	case nvml.VALUE_TYPE_UNSIGNED_INT:
		return float64(binary.NativeEndian.Uint32(raw[:4])), true
	case nvml.VALUE_TYPE_UNSIGNED_LONG:
		if unsafe.Sizeof(uintptr(0)) == 8 {
			return float64(binary.NativeEndian.Uint64(raw[:])), true
		}
		return float64(binary.NativeEndian.Uint32(raw[:4])), true
	case nvml.VALUE_TYPE_UNSIGNED_LONG_LONG:
		return float64(binary.NativeEndian.Uint64(raw[:])), true
	case nvml.VALUE_TYPE_SIGNED_LONG_LONG:
		return float64(int64(binary.NativeEndian.Uint64(raw[:]))), true
	case nvml.VALUE_TYPE_SIGNED_INT:
		return float64(int32(binary.NativeEndian.Uint32(raw[:4]))), true
	case nvml.VALUE_TYPE_UNSIGNED_SHORT:
		return float64(binary.NativeEndian.Uint16(raw[:2])), true
	default:
		return 0, false
	}
}

func cInt8SliceToString(buf []int8) string {
	out := make([]byte, 0, len(buf))
	for _, b := range buf {
		if b == 0 {
			break
		}
		out = append(out, byte(b))
	}
	return string(out)
}

func architectureName(arch nvml.DeviceArchitecture) string {
	switch arch {
	case nvml.DEVICE_ARCH_KEPLER:
		return "kepler"
	case nvml.DEVICE_ARCH_MAXWELL:
		return "maxwell"
	case nvml.DEVICE_ARCH_PASCAL:
		return "pascal"
	case nvml.DEVICE_ARCH_VOLTA:
		return "volta"
	case nvml.DEVICE_ARCH_TURING:
		return "turing"
	case nvml.DEVICE_ARCH_AMPERE:
		return "ampere"
	case nvml.DEVICE_ARCH_ADA:
		return "ada"
	case nvml.DEVICE_ARCH_HOPPER:
		return "hopper"
	case nvml.DEVICE_ARCH_BLACKWELL:
		return "blackwell"
	case nvml.DEVICE_ARCH_RUBIN:
		return "rubin"
	default:
		return unknownArchName
	}
}
