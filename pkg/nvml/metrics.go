// SPDX-License-Identifier: Apache-2.0

// Package nvml implements the GPU metrics collection using NVML library
package nvml

import (
	"context"
	"fmt"
	"log"
	"math"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/densify-dev/gpu-process-exporter/pkg/config"
	"github.com/densify-dev/gpu-process-exporter/pkg/kube"
	"github.com/densify-dev/gpu-process-exporter/pkg/model"
	"github.com/densify-dev/gpu-process-exporter/pkg/process"
	"github.com/densify-dev/gpu-process-exporter/pkg/prometheus"
	"github.com/densify-dev/gpu-process-exporter/pkg/value"
	clientprom "github.com/prometheus/client_golang/prometheus"
)

const (
	pidCachePruneCadenceTicks        = uint64(64)
	pidCacheMaxIdlePolls             = uint64(64)
	pidCacheImmediatePruneCap        = 256
	defaultHandleErrLogWindow        = 10 * time.Second
	minMaxConsecutiveCountFailures   = uint64(30)
	consecutiveCountFailuresSlowMult = uint64(3)
)

type lookupErrKey struct {
	index int
	op    string
}

type handleErrorLogState struct {
	lastRet nvml.Return
	lastLog time.Time
}

type resolvedPid struct {
	gck      *model.GpuContainerKey
	identity process.ProcessIdentity
	ok       bool
}

type reportedDeviceLabel struct {
	gck    model.GpuContainerKey
	uuid   string
	labels []string
}

type containerUtilEngine int

const (
	containerUtilSm containerUtilEngine = iota
	containerUtilMem
	containerUtilEnc
	containerUtilDec
	containerUtilOfa
	containerUtilJpg
	containerUtilEngineCount
)

type containerEngineCounterState struct {
	accumulated       float64
	emitted           bool
	published         bool
	unavailableStreak uint64
}

type containerUtilState struct {
	gck     model.GpuContainerKey
	uuid    string
	labels  []string
	engines [containerUtilEngineCount]containerEngineCounterState
}

type MetricsCollector struct {
	store                            *kube.Store
	gmp                              *prometheus.GpuMetricsProvider
	cfg                              *config.Config
	devices                          map[string]*model.DeviceInfo
	deviceStates                     map[string]*deviceState
	lookupErrLog                     map[lookupErrKey]handleErrorLogState
	countFailed                      bool
	countFailedAt                    time.Time
	consecutiveCountFailures         uint64
	lastCountErrRet                  nvml.Return
	uninitRecoveryAttempted          bool
	nvmlReinitFn                     func() nvml.Return
	reportedMemory                   map[uint64][]string
	reportedProtectedMemory          map[uint64][]string
	reportedAccounting               map[uint64][]string
	reportedMemoryTotal              map[uint64]reportedDeviceLabel
	containerUtilStates              map[uint64]*containerUtilState
	utilizationLastSeenByGpu         map[string]uint64
	extendedUtilizationLastSeenByGpu map[string]uint64
	defaultUtilSampleInterval        float64
	tickCount                        uint64
	overduePolls                     uint64
	lastOverdueLog                   time.Time
	driverVersion                    string
	cudaDriverVersion                string
	systemDriverVersionFn            func() (string, nvml.Return)
	systemCudaDriverVersionFn        func() (int, nvml.Return)
	systemConfComputeStateFn         func() (nvml.ConfComputeSystemState, nvml.Return)
	systemConfComputeSettingsFn      func() (nvml.SystemConfComputeSettings, nvml.Return)
	ccStateProbed                    bool
	ccDisabled                       bool
	getTemperatureVFn                func(nvml.Device) (nvml.Temperature, nvml.Return)
	bridge                           nvmlBridge
	bridgeProcUtilUnsupported        bool
	bridgeExtUtilUnsupported         bool
	bridgeDetailUnsupported          bool
	gpmSampleAllocFn                 func() (nvml.GpmSample, nvml.Return)
	gpmMetricsGetFn                  func(*nvml.GpmMetricsGetType) nvml.Return
	eventSetCreateFn                 func() (nvml.EventSet, nvml.Return)
	nowFn                            func() time.Time
	xid                              *xidEventTracker
}

func NewMetricsCollector(
	store *kube.Store,
	cfg *config.Config,
	gmp *prometheus.GpuMetricsProvider,
) *MetricsCollector {
	pollIntervalSeconds := cfg.DriverPollInterval.Seconds()
	return &MetricsCollector{
		store:                            store,
		gmp:                              gmp,
		cfg:                              cfg,
		devices:                          make(map[string]*model.DeviceInfo),
		deviceStates:                     make(map[string]*deviceState),
		lookupErrLog:                     make(map[lookupErrKey]handleErrorLogState),
		nvmlReinitFn:                     func() nvml.Return { _ = nvml.Shutdown(); return nvml.Init() },
		utilizationLastSeenByGpu:         make(map[string]uint64),
		extendedUtilizationLastSeenByGpu: make(map[string]uint64),
		defaultUtilSampleInterval:        pollIntervalSeconds,
		systemDriverVersionFn:            nvml.SystemGetDriverVersion,
		systemCudaDriverVersionFn:        nvml.SystemGetCudaDriverVersion_v2,
		getTemperatureVFn: func(d nvml.Device) (nvml.Temperature, nvml.Return) {
			return d.GetTemperatureV().V1()
		},
		bridge:           newDefaultNvmlBridge(),
		gpmSampleAllocFn: nvml.GpmSampleAlloc,
		gpmMetricsGetFn:  nvml.GpmMetricsGet,
		eventSetCreateFn: nvml.EventSetCreate,
		nowFn:            time.Now,
		xid:              newXidEventTracker(),
	}
}

func (mc *MetricsCollector) cleanup() {
	for _, st := range mc.deviceStates {
		if st != nil {
			st.gpm.freeSamples()
		}
	}
	mc.freeXidEventSet()
}

func (mc *MetricsCollector) Run(ctx context.Context) (err error) {
	var ret nvml.Return
	if ret = nvml.Init(); ret != nvml.SUCCESS {
		err = fmt.Errorf("NVML init failed: %s", nvml.ErrorString(ret))
		return
	}
	defer func() {
		mc.cleanup()
		if ret := nvml.Shutdown(); ret != nvml.SUCCESS {
			shutdownErr := fmt.Errorf("NVML shutdown failed: %s", nvml.ErrorString(ret))
			if err == nil {
				err = shutdownErr
			} else {
				log.Printf("nvml: additionally, shutdown failed: %v", shutdownErr)
			}
		}
	}()
	ticker := time.NewTicker(mc.cfg.DriverPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pollStart := mc.now()
			mc.collect(nvml.DeviceGetCount, nvml.DeviceGetHandleByIndex)
			mc.recordPollDuration(mc.now().Sub(pollStart))
			if err = mc.checkFatalCollectorHealth(); err != nil {
				return
			}
		}
	}
}

func (mc *MetricsCollector) maxConsecutiveCountFailures() uint64 {
	return max(minMaxConsecutiveCountFailures, consecutiveCountFailuresSlowMult*mc.slowPollTicks())
}

func (mc *MetricsCollector) teardownSessionResources() {
	mc.cleanup()
	if mc.bridge != nil {
		mc.bridge.Reset()
	}
	for _, st := range mc.deviceStates {
		if st == nil {
			continue
		}
		st.gpm.probed = false
		st.gpm.supported = false
		st.invalidated = true
		st.backoffUntilTick = 0
		st.primed = false
		st.slowSnapshot = deviceSlowTelemetry{}
	}
}

func (mc *MetricsCollector) resetSessionStateAfterReinit() {
	mc.driverVersion = ""
	mc.cudaDriverVersion = ""
	mc.ccStateProbed = false
	mc.ccDisabled = false
	mc.bridgeProcUtilUnsupported = false
	mc.bridgeExtUtilUnsupported = false
	mc.bridgeDetailUnsupported = false
	clear(mc.utilizationLastSeenByGpu)
	clear(mc.extendedUtilizationLastSeenByGpu)
	if mc.xid != nil {
		mc.xid.unsupported = false
		mc.xid.needsRebuild = false
		mc.xid.rebuildBackoffUntilTick = 0
	}
}

func (mc *MetricsCollector) checkFatalCollectorHealth() error {
	if mc.consecutiveCountFailures < mc.maxConsecutiveCountFailures() {
		return nil
	}
	if mc.lastCountErrRet == nvml.ERROR_UNINITIALIZED && !mc.uninitRecoveryAttempted && mc.nvmlReinitFn != nil {
		mc.uninitRecoveryAttempted = true
		mc.teardownSessionResources()
		if ret := mc.nvmlReinitFn(); ret == nvml.SUCCESS {
			mc.resetSessionStateAfterReinit()
			log.Printf(
				"nvml: re-initialized NVML session after %d consecutive ERROR_UNINITIALIZED count failures",
				mc.consecutiveCountFailures,
			)
			mc.consecutiveCountFailures = 0
			return nil
		}
	}
	return fmt.Errorf(
		"nvml: get device count failed %d consecutive times (last error: %s); exiting for recovery",
		mc.consecutiveCountFailures,
		nvml.ErrorString(mc.lastCountErrRet),
	)
}

func (mc *MetricsCollector) recordPollDuration(d time.Duration) {
	if mc.cfg == nil || mc.cfg.DriverPollInterval <= 0 || d <= mc.cfg.DriverPollInterval {
		return
	}
	mc.overduePolls++
	now := mc.now()
	logInterval := 10 * mc.cfg.DriverPollInterval
	if mc.lastOverdueLog.IsZero() || now.Sub(mc.lastOverdueLog) >= logInterval {
		mc.lastOverdueLog = now
		log.Printf(
			"nvml: poll took %v exceeding %s (%v); overdue_polls=%d",
			d,
			config.DriverPollIntervalEnvVar,
			mc.cfg.DriverPollInterval,
			mc.overduePolls,
		)
	}
}

func (mc *MetricsCollector) errorLogWindow() time.Duration {
	window := defaultHandleErrLogWindow
	if mc.cfg != nil {
		if mc.cfg.ScrapeInterval > window {
			window = mc.cfg.ScrapeInterval
		}
		if d := 10 * mc.cfg.DriverPollInterval; d > window {
			window = d
		}
	}
	return window
}

func (mc *MetricsCollector) shouldEmitLookupErrorLog(index int, op string, ret nvml.Return) bool {
	if mc.lookupErrLog == nil {
		mc.lookupErrLog = make(map[lookupErrKey]handleErrorLogState)
	}
	now := mc.now()
	window := mc.errorLogWindow()
	key := lookupErrKey{index: index, op: op}
	prev, exists := mc.lookupErrLog[key]
	if !exists || prev.lastRet != ret || now.Sub(prev.lastLog) >= window {
		mc.lookupErrLog[key] = handleErrorLogState{lastRet: ret, lastLog: now}
		return true
	}
	return false
}

func (mc *MetricsCollector) clearLookupErrorLog(index int, op string) {
	if mc.lookupErrLog != nil {
		delete(mc.lookupErrLog, lookupErrKey{index: index, op: op})
	}
}

func (mc *MetricsCollector) logCountErrorRateLimited(ret nvml.Return) {
	if mc.shouldEmitLookupErrorLog(-1, "count", ret) {
		log.Printf("nvml: get device count failed: %s", nvml.ErrorString(ret))
	}
}

func (mc *MetricsCollector) logHandleErrorRateLimited(index int, ret nvml.Return) {
	mc.logLookupErrorRateLimited(index, "handle", ret, "nvml: get device handle for index %d failed: %s")
}

func (mc *MetricsCollector) logUuidErrorRateLimited(index int, ret nvml.Return) {
	mc.logLookupErrorRateLimited(index, "uuid", ret, "nvml: get uuid for device index %d failed: %s")
}

func (mc *MetricsCollector) logNameErrorRateLimited(index int, uuid string, ret nvml.Return) {
	if mc.shouldEmitLookupErrorLog(index, "name", ret) {
		log.Printf("nvml: get model name for device %s (index %d) failed: %s", uuid, index, nvml.ErrorString(ret))
	}
}

func (mc *MetricsCollector) logLookupErrorRateLimited(index int, op string, ret nvml.Return, format string) {
	if mc.shouldEmitLookupErrorLog(index, op, ret) {
		log.Printf(format, index, nvml.ErrorString(ret))
	}
}

type activeDeviceEntry struct {
	index  int
	device nvml.Device
	state  *deviceState
}

func (mc *MetricsCollector) collect(
	getDeviceCount func() (int, nvml.Return),
	getDeviceByIndex func(int) (nvml.Device, nvml.Return),
) {
	currentMetrics := make(map[model.GpuContainerKey]map[string]*model.GpuContainerMetrics)
	if mc.deviceStates == nil {
		mc.deviceStates = make(map[string]*deviceState)
	}
	if mc.devices == nil {
		mc.devices = make(map[string]*model.DeviceInfo)
	}
	if mc.utilizationLastSeenByGpu == nil {
		mc.utilizationLastSeenByGpu = make(map[string]uint64)
	}
	if mc.extendedUtilizationLastSeenByGpu == nil {
		mc.extendedUtilizationLastSeenByGpu = make(map[string]uint64)
	}

	deviceCount, ret := getDeviceCount()
	if ret != nvml.SUCCESS {
		mc.handleDeviceCountFailure(ret)
		return
	}
	mc.clearDeviceCountFailure()

	mc.ensureSystemVersions()

	seen := make(map[string]bool, deviceCount)
	active := make([]activeDeviceEntry, 0, deviceCount)
	var lostIndices []int
	enumerationComplete := true
	for i := 0; i < deviceCount; i++ {
		device, ret := getDeviceByIndex(i)
		if ret != nvml.SUCCESS {
			mc.logHandleErrorRateLimited(i, ret)
			if ret == nvml.ERROR_GPU_IS_LOST {
				lostIndices = append(lostIndices, i)
			} else if isDeviceInvalidatingError(ret) {
				mc.expireSlowTelemetryForIndex(i)
			}
			enumerationComplete = false
			continue
		}
		mc.clearLookupErrorLog(i, "handle")
		uuid, ret := device.GetUUID()
		if ret != nvml.SUCCESS || uuid == value.Empty {
			mc.logUuidErrorRateLimited(i, ret)
			if ret == nvml.ERROR_GPU_IS_LOST {
				lostIndices = append(lostIndices, i)
			} else if isDeviceInvalidatingError(ret) {
				mc.expireSlowTelemetryForIndex(i)
			}
			enumerationComplete = false
			continue
		}
		mc.clearLookupErrorLog(i, "uuid")
		seen[uuid] = true

		state := mc.resolveDeviceState(i, device, uuid)
		if state == nil {
			continue
		}
		active = append(active, activeDeviceEntry{index: i, device: device, state: state})
	}

	pidCache := make(map[uint32]resolvedPid, 64)

	// Fast tier always runs first for all GPUs (container metrics, 1s device utilization, bounded XID drain).
	for _, entry := range active {
		mc.registerDeviceForXidEvents(entry.device, entry.state)
		sharedSm := mc.collectDevice(entry.device, entry.state, currentMetrics, pidCache)
		mc.collectDeviceFastTier(entry.device, entry.state, sharedSm)
	}
	// Drain XID events BEFORE evicting lost indices so any queued XID 79 resolves handleToUUID first.
	mc.drainXidEvents()

	for _, lostIdx := range lostIndices {
		mc.removeLostDeviceByIndex(lostIdx)
	}

	// Slow tier runs second and is staggered across 1s ticks after initial priming.
	for _, entry := range active {
		if mc.shouldRunSlowTier(entry.state, entry.index) {
			mc.collectDeviceSlowTier(entry.device, entry.state)
		}
	}

	if enumerationComplete {
		for uuid, info := range mc.devices {
			if seen[uuid] {
				continue
			}
			mc.removeDeviceStateAndRetainXid(uuid, info.ModelName)
		}
	}

	mc.publishDeviceSnapshot()
	mc.reportMetrics(currentMetrics)
	mc.pruneMapperIfDue(len(pidCache))
	mc.tickCount++
}

func (mc *MetricsCollector) pruneMapperIfDue(activePids int) {
	if mc.store == nil {
		return
	}
	mapper := mc.store.GetMapper()
	if mapper == nil {
		return
	}
	if mc.tickCount%pidCachePruneCadenceTicks == pidCachePruneCadenceTicks-1 ||
		activePids > pidCacheImmediatePruneCap {
		mapper.PruneStalePids(mc.tickCount+1, pidCacheMaxIdlePolls)
	}
}

func (mc *MetricsCollector) removeLostDeviceByIndex(index int) {
	var lostUUIDs []string
	for uuid, st := range mc.deviceStates {
		if st != nil && st.info != nil && st.info.Index == index {
			lostUUIDs = append(lostUUIDs, uuid)
		}
	}
	for uuid, info := range mc.devices {
		if info != nil && info.Index == index {
			alreadyAdded := false
			for _, u := range lostUUIDs {
				if u == uuid {
					alreadyAdded = true
					break
				}
			}
			if !alreadyAdded {
				lostUUIDs = append(lostUUIDs, uuid)
			}
		}
	}
	for _, uuid := range lostUUIDs {
		var modelName string
		if info := mc.devices[uuid]; info != nil {
			modelName = info.ModelName
		} else if st := mc.deviceStates[uuid]; st != nil && st.info != nil {
			modelName = st.info.ModelName
		}
		mc.removeDeviceStateAndRetainXid(uuid, modelName)
	}
}

func (mc *MetricsCollector) removeDeviceStateAndRetainXid(uuid, modelName string) {
	if st := mc.deviceStates[uuid]; st != nil {
		st.gpm.freeSamples()
	}
	mc.retainXidOnDeviceRemoval(uuid, modelName)
	delete(mc.devices, uuid)
	delete(mc.deviceStates, uuid)
	delete(mc.utilizationLastSeenByGpu, uuid)
	delete(mc.extendedUtilizationLastSeenByGpu, uuid)
	if mc.bridge != nil {
		mc.bridge.InvalidateHandle(uuid)
	}
}

func (mc *MetricsCollector) handleDeviceCountFailure(ret nvml.Return) {
	if !mc.countFailed {
		mc.countFailed = true
		mc.countFailedAt = mc.now()
	}
	mc.consecutiveCountFailures++
	mc.lastCountErrRet = ret
	mc.logCountErrorRateLimited(ret)
	for _, st := range mc.deviceStates {
		if st != nil {
			st.slowSnapshot = deviceSlowTelemetry{}
			st.primed = false
		}
	}
	mc.publishDeviceSnapshot()
	mc.clearReportedMemoryTotals(nil)
	mc.hidePublishedContainerUtilCounters(nil)
	mc.reportMetrics(nil)
	mc.tickCount++
}

func (mc *MetricsCollector) clearDeviceCountFailure() {
	mc.countFailed = false
	mc.countFailedAt = time.Time{}
	mc.consecutiveCountFailures = 0
	mc.lastCountErrRet = nvml.SUCCESS
	mc.uninitRecoveryAttempted = false
	mc.clearLookupErrorLog(-1, "count")
}

func (mc *MetricsCollector) expireSlowTelemetryForIndex(index int) {
	for _, st := range mc.deviceStates {
		if st == nil || st.info == nil || st.info.Index != index {
			continue
		}
		st.markInvalidated(mc)
		st.primed = false
	}
}

func (mc *MetricsCollector) resolveDeviceState(index int, device nvml.Device, uuid string) *deviceState {
	state := mc.deviceStates[uuid]
	var prev *deviceState
	if state != nil {
		// Anti-thrash backoff: while a non-MIG/non-index-shifted device remains in reset-required state,
		// avoid re-running discovery/slow-tier every 1s tick.
		if state.invalidated && state.info.Index == index && mc.tickCount < state.backoffUntilTick {
			state.slowSnapshot = deviceSlowTelemetry{}
			return state
		}
		slowTick := mc.shouldRunSlowTier(state, index)
		if mc.checkDeviceStateValid(index, device, state, slowTick) {
			state.markSeen(mc.tickCount)
			return state
		}
		// Invalidate cached handles/capabilities on reset, MIG mode change, or index change
		// while preserving monotonic device counters and log rate-limit flags via carryOverFrom.
		// Keep prev in mc.deviceStates[uuid] until discoverDevice succeeds so a transient GetName
		// error never drops accumulated counters.
		prev = state
		if state.invalidated {
			delete(mc.utilizationLastSeenByGpu, uuid)
			delete(mc.extendedUtilizationLastSeenByGpu, uuid)
		}
		state.gpm.freeSamples()
		if mc.bridge != nil {
			mc.bridge.InvalidateHandle(uuid)
		}
	}

	discovered, ok := mc.discoverDevice(index, device, uuid, prev)
	if !ok {
		if prev != nil {
			prev.info.Index = index
		}
		return nil
	}
	if !discovered.invalidated {
		discovered.markSeen(mc.tickCount)
	}
	mc.devices[uuid] = discovered.info
	mc.deviceStates[uuid] = discovered
	return discovered
}

func (mc *MetricsCollector) resolvePidCached(pid uint32, pidCache map[uint32]resolvedPid) resolvedPid {
	if pidCache != nil {
		if cached, found := pidCache[pid]; found {
			return cached
		}
	}
	var res resolvedPid
	if mc.store != nil {
		if mapper := mc.store.GetMapper(); mapper != nil {
			gck, identity, err := mapper.ResolvePid(model.Pid(pid), mc.tickCount+1)
			if err != nil {
				log.Printf("nvml: get container key for pid %d: %v", pid, err)
				res = resolvedPid{identity: identity}
			} else {
				res = resolvedPid{gck: gck, identity: identity, ok: gck != nil}
			}
		}
	}
	if pidCache != nil {
		pidCache[pid] = res
	}
	return res
}

func (mc *MetricsCollector) collectDevice(
	device nvml.Device,
	state *deviceState,
	currentMetrics map[model.GpuContainerKey]map[string]*model.GpuContainerMetrics,
	pidCache map[uint32]resolvedPid,
) sharedGpuSamples {
	if state == nil || state.invalidated {
		return sharedGpuSamples{}
	}
	state.lastProcUtilSampled = false
	state.lastExtUtilSampled = false
	info := state.info
	accountingStatsMap := make(map[uint32]nvml.AccountingStats)
	accountingStatsKnown := make(map[uint32]bool)
	enrichedPids := make(map[uint32]bool)

	regularScan := scanRunningProcessMemoryWithState(device, state)
	if regularScan.invalidated {
		state.markInvalidated(mc)
		return sharedGpuSamples{}
	}
	protectedScan := mc.scanProtectedProcessMemoryWithState(
		info.Uuid,
		device,
		state,
		regularScan.hasMpsClients(),
	)
	if protectedScan.invalidated {
		state.markInvalidated(mc)
		return sharedGpuSamples{}
	}
	mpsActiveOnGpu := regularScan.hasMpsClients() || protectedScan.hasMpsClients()
	soleMpsOwner := mc.soleMpsClientOwner(regularScan.mpsByPid, pidCache)
	mpsClientPids := make(map[uint32]uint64, len(regularScan.mpsByPid)+len(protectedScan.mpsByPid))
	for pid, mem := range regularScan.mpsByPid {
		mpsClientPids[pid] = mem
	}
	for pid, mem := range protectedScan.mpsByPid {
		if _, exists := mpsClientPids[pid]; !exists {
			mpsClientPids[pid] = mem
		}
	}
	idleKnownContainers, intraContainerMps := mc.collectIdleKnownContainers(
		regularScan,
		protectedScan,
		mpsClientPids,
		mpsActiveOnGpu,
		soleMpsOwner,
		pidCache,
	)

	mc.aggregateSourcePreservingMemory(
		device,
		info,
		protectedScan,
		mpsActiveOnGpu,
		currentMetrics,
		accountingStatsMap,
		enrichedPids,
		accountingStatsKnown,
		pidCache,
		func(gm *model.GpuContainerMetrics, bytes uint64, incomplete bool) {
			gm.ProtectedMemorySampled = true
			if incomplete {
				gm.ProtectedMemoryIncomplete = true
			} else {
				gm.ProtectedMemoryBytes += bytes
			}
		},
	)

	mc.aggregateSourcePreservingMemory(
		device,
		info,
		regularScan,
		mpsActiveOnGpu,
		currentMetrics,
		accountingStatsMap,
		enrichedPids,
		accountingStatsKnown,
		pidCache,
		func(gm *model.GpuContainerMetrics, bytes uint64, incomplete bool) {
			gm.MemorySampled = true
			if incomplete {
				gm.MemoryIncomplete = true
			} else {
				gm.MemoryBytes += bytes
			}
		},
	)

	return mc.collectUtilization(
		info.Uuid,
		device,
		state,
		info,
		currentMetrics,
		accountingStatsMap,
		enrichedPids,
		accountingStatsKnown,
		pidCache,
		soleMpsOwner,
		mpsClientPids,
		idleKnownContainers,
		intraContainerMps,
	)
}

func (mc *MetricsCollector) collectIdleKnownContainers(
	regularScan processMemoryScan,
	protectedScan processMemoryScan,
	mpsClientPids map[uint32]uint64,
	mpsActiveOnGpu bool,
	soleMpsOwner *model.GpuContainerKey,
	pidCache map[uint32]resolvedPid,
) (idleKnown, intraContainerMps map[model.GpuContainerKey]bool) {
	idleKnown = make(map[model.GpuContainerKey]bool)
	intraContainerMps = make(map[model.GpuContainerKey]bool)
	recordNonMps := func(nonMps map[uint32]uint64) {
		for pid := range nonMps {
			if _, isMps := mpsClientPids[pid]; isMps {
				continue
			}
			res := mc.resolvePidCached(pid, pidCache)
			if !res.ok || res.gck == nil {
				continue
			}
			if res.identity == process.ProcessIdentityMpsServer {
				// Intra-container private MPS: when the daemon lives inside the sole MPS client owner,
				// absence of daemon+client utilization records means the container was genuinely 0% idle.
				if soleMpsOwner != nil && *res.gck == *soleMpsOwner {
					idleKnown[*res.gck] = true
					intraContainerMps[*res.gck] = true
				}
				continue
			}
			if res.identity == process.ProcessIdentityUnknown && mpsActiveOnGpu {
				continue
			}
			idleKnown[*res.gck] = true
		}
	}
	recordNonMps(regularScan.nonMpsByPid)
	recordNonMps(protectedScan.nonMpsByPid)
	return idleKnown, intraContainerMps
}

func (mc *MetricsCollector) soleMpsClientOwner(
	mpsByPid map[uint32]uint64,
	pidCache map[uint32]resolvedPid,
) *model.GpuContainerKey {
	if len(mpsByPid) == 0 {
		return nil
	}
	var owner *model.GpuContainerKey
	for pid := range mpsByPid {
		res := mc.resolvePidCached(pid, pidCache)
		if !res.ok || res.gck == nil {
			return nil
		}
		if owner == nil {
			keyCopy := *res.gck
			owner = &keyCopy
			continue
		}
		if *owner != *res.gck {
			return nil
		}
	}
	return owner
}

func (mc *MetricsCollector) getOrCreateGpuMetricsForKey(
	currentMetrics map[model.GpuContainerKey]map[string]*model.GpuContainerMetrics,
	uuid string,
	gck *model.GpuContainerKey,
) *model.GpuContainerMetrics {
	perContainerMetrics, ok := currentMetrics[*gck]
	if !ok {
		perContainerMetrics = make(map[string]*model.GpuContainerMetrics)
		currentMetrics[*gck] = perContainerMetrics
	}
	gpuMetrics, ok := perContainerMetrics[uuid]
	if !ok {
		gpuMetrics = &model.GpuContainerMetrics{}
		perContainerMetrics[uuid] = gpuMetrics
	}
	return gpuMetrics
}

func (mc *MetricsCollector) collectUtilization(
	uuid string,
	device nvml.Device,
	state *deviceState,
	info *model.DeviceInfo,
	currentMetrics map[model.GpuContainerKey]map[string]*model.GpuContainerMetrics,
	accountingStatsMap map[uint32]nvml.AccountingStats,
	enrichedPids map[uint32]bool,
	accountingStatsKnown map[uint32]bool,
	pidCache map[uint32]resolvedPid,
	soleMpsOwner *model.GpuContainerKey,
	mpsClientPids map[uint32]uint64,
	idleKnownContainers map[model.GpuContainerKey]bool,
	intraContainerMps map[model.GpuContainerKey]bool,
) sharedGpuSamples {
	res := mc.readUnifiedProcessUtilization(uuid, device, state)
	if state != nil {
		state.lastProcUtilSampled = res.procSampled
		state.lastExtUtilSampled = res.extSampled
	}
	if len(res.procByPid) > 0 {
		mc.applyProcessUtilizationRecords(
			uuid,
			device,
			info,
			currentMetrics,
			accountingStatsMap,
			enrichedPids,
			accountingStatsKnown,
			pidCache,
			soleMpsOwner,
			mpsClientPids,
			res.procByPid,
			res.procWindowSec,
		)
	}
	if len(res.extByPid) > 0 {
		mc.applyExtendedUtilizationRecords(
			uuid,
			device,
			info,
			currentMetrics,
			accountingStatsMap,
			enrichedPids,
			accountingStatsKnown,
			pidCache,
			soleMpsOwner,
			mpsClientPids,
			res.extByPid,
			res.extWindowSec,
		)
	}

	mc.invalidateUnattributableMpsContainers(
		uuid,
		currentMetrics,
		mpsClientPids,
		intraContainerMps,
		res.procByPid,
		res.extByPid,
		idleKnownContainers,
		pidCache,
	)

	if res.procSampled || res.extSampled {
		for gck := range idleKnownContainers {
			perContainerMetrics := currentMetrics[gck]
			if perContainerMetrics == nil {
				continue
			}
			gpuMetrics := perContainerMetrics[uuid]
			if gpuMetrics == nil {
				continue
			}
			if res.procSampled {
				if !gpuMetrics.SmUtilInvalid {
					gpuMetrics.SmUtilKnown = true
				}
				if !gpuMetrics.MemUtilInvalid {
					gpuMetrics.MemUtilKnown = true
				}
				if !gpuMetrics.EncUtilInvalid {
					gpuMetrics.EncUtilKnown = true
				}
				if !gpuMetrics.DecUtilInvalid {
					gpuMetrics.DecUtilKnown = true
				}
			}
			if res.extSampled {
				if !gpuMetrics.OfaUtilInvalid {
					gpuMetrics.OfaUtilKnown = true
				}
				if !gpuMetrics.JpgUtilInvalid {
					gpuMetrics.JpgUtilKnown = true
				}
			}
		}
	}
	return res.sharedSm
}

// invalidateUnattributableMpsContainers prevents inventing 0% (or undercounted partial)
// container utilization when a container owns a shared-MPS client PID whose share of a
// shared nvidia-cuda-mps-server daemon cannot be attributed, even if the same container
// also runs an idle or active regular CUDA process.
func (mc *MetricsCollector) invalidateUnattributableMpsContainers(
	uuid string,
	currentMetrics map[model.GpuContainerKey]map[string]*model.GpuContainerMetrics,
	mpsClientPids map[uint32]uint64,
	intraContainerMps map[model.GpuContainerKey]bool,
	procByPid map[uint32]nvml.ProcessUtilizationSample,
	extByPid map[uint32]nvml.ProcessUtilizationInfo_v1,
	idleKnownContainers map[model.GpuContainerKey]bool,
	pidCache map[uint32]resolvedPid,
) {
	for pid := range mpsClientPids {
		resClient := mc.resolvePidCached(pid, pidCache)
		if !resClient.ok || resClient.gck == nil {
			continue
		}
		gck := *resClient.gck
		if intraContainerMps[gck] {
			continue
		}
		gm := mc.getOrCreateGpuMetricsForKey(currentMetrics, uuid, resClient.gck)
		if _, directProc := procByPid[pid]; !directProc {
			delete(idleKnownContainers, gck)
			gm.SmUtilInvalid = true
			gm.MemUtilInvalid = true
			gm.EncUtilInvalid = true
			gm.DecUtilInvalid = true
		}
		if _, directExt := extByPid[pid]; !directExt {
			gm.OfaUtilInvalid = true
			gm.JpgUtilInvalid = true
		}
	}
}

func addRunningProcessMemory(processMemory map[uint32]uint64, processes []nvml.ProcessInfo) {
	for _, proc := range processes {
		previous, seen := processMemory[proc.Pid]
		// Keep unknown PIDs, but prefer a valid reading from either process list.
		if !seen || previous == math.MaxUint64 ||
			(proc.UsedGpuMemory != math.MaxUint64 && proc.UsedGpuMemory > previous) {
			processMemory[proc.Pid] = proc.UsedGpuMemory
		}
	}
}

type Utilization interface {
	nvml.ProcessUtilizationSample | nvml.ProcessUtilizationInfo_v1
}

func getUtilizationTimestamp[U Utilization](u U) (ts uint64) {
	switch ut := any(u).(type) {
	case nvml.ProcessUtilizationSample:
		ts = ut.TimeStamp
	case nvml.ProcessUtilizationInfo_v1:
		ts = ut.TimeStamp
	}
	return
}

func getUtilizationPid[U Utilization](u U) (pid uint32) {
	switch ut := any(u).(type) {
	case nvml.ProcessUtilizationSample:
		pid = ut.Pid
	case nvml.ProcessUtilizationInfo_v1:
		pid = ut.Pid
	}
	return
}

const (
	microSecondsInSecond = float64(time.Second / time.Microsecond)
)

func (mc *MetricsCollector) enrichGpuMetrics(
	gpuMetrics *model.GpuContainerMetrics,
	info *model.DeviceInfo,
	device nvml.Device,
	pid uint32,
	accountingStatsMap map[uint32]nvml.AccountingStats,
	accountingStatsKnown map[uint32]bool,
) {
	if gpuMetrics == nil || info == nil || !info.AccountingEnabled {
		return
	}
	stats, ok := accountingStatsMap[pid]
	if !ok && !accountingStatsKnown[pid] {
		accountingStatsKnown[pid] = true
		var ret nvml.Return
		stats, ret = device.GetAccountingStats(pid)
		if ret == nvml.SUCCESS {
			accountingStatsMap[pid] = stats
			ok = true
		}
	}
	if !ok {
		return
	}
	gpuMetrics.AccountingSampled = true
	gpuMetrics.AccountingGpuUtil = stats.GpuUtilization
	gpuMetrics.AccountingMemUtil = stats.MemoryUtilization
	gpuMetrics.AccountingMaxMemoryBytes = stats.MaxMemoryUsage
	gpuMetrics.AccountingTimeUs = stats.Time
	gpuMetrics.AccountingStartTimeUs = stats.StartTime
	gpuMetrics.AccountingIsRunning = stats.IsRunning
}

func (mc *MetricsCollector) reportMetrics(
	currentMetrics map[model.GpuContainerKey]map[string]*model.GpuContainerMetrics,
) {
	if mc.store != nil {
		mc.store.LockPurge()
		defer mc.store.UnlockPurge()
	}

	reportedMemory := make(map[uint64][]string, len(mc.reportedMemory))
	reportedProtectedMemory := make(map[uint64][]string, len(mc.reportedProtectedMemory))
	reportedAccounting := make(map[uint64][]string, len(mc.reportedAccounting))
	visitedUtil := make(map[uint64]bool, len(currentMetrics))
	for gck, perContainerMetrics := range currentMetrics {
		for uuid, perDeviceMetrics := range perContainerMetrics {
			mc.reportContainerDeviceMetrics(
				&gck,
				uuid,
				perDeviceMetrics,
				reportedMemory,
				reportedProtectedMemory,
				reportedAccounting,
				visitedUtil,
			)
		}
	}
	for fingerprint, labels := range mc.reportedMemory {
		mc.gmp.DeleteMemoryUsage(labels, fingerprint)
	}
	mc.reportedMemory = reportedMemory
	for fingerprint, labels := range mc.reportedProtectedMemory {
		mc.gmp.DeleteProtectedMemoryUsage(labels, fingerprint)
	}
	mc.reportedProtectedMemory = reportedProtectedMemory
	for _, labels := range mc.reportedAccounting {
		mc.gmp.DeleteAccountingValues(labels)
	}
	mc.reportedAccounting = reportedAccounting
	mc.reconcileUnavailableDeviceContainerSeries(visitedUtil)
}

func (mc *MetricsCollector) reconcileUnavailableDeviceContainerSeries(visitedUtil map[uint64]bool) {
	isUnavailableDevice := func(uuid string) bool {
		if mc.countFailed || mc.devices[uuid] == nil {
			return true
		}
		if st := mc.deviceStates[uuid]; st != nil {
			return !mc.isDeviceStatePublishable(st)
		}
		return false
	}
	mc.clearReportedMemoryTotals(isUnavailableDevice)
	mc.hidePublishedContainerUtilCounters(isUnavailableDevice)
	mc.ageUnvisitedContainerUtilCounters(visitedUtil)
	if mc.tickCount%pidCachePruneCadenceTicks == pidCachePruneCadenceTicks-1 {
		mc.pruneExitedContainerStates()
	}
}

func (mc *MetricsCollector) clearReportedMemoryTotals(shouldClear func(uuid string) bool) {
	for fp, entry := range mc.reportedMemoryTotal {
		if shouldClear == nil || shouldClear(entry.uuid) {
			mc.gmp.DeleteMemoryTotal(entry.labels, fp)
			delete(mc.reportedMemoryTotal, fp)
		}
	}
}

func (mc *MetricsCollector) hidePublishedContainerUtilCounters(shouldHide func(uuid string) bool) {
	for fp, st := range mc.containerUtilStates {
		if shouldHide != nil && !shouldHide(st.uuid) {
			continue
		}
		for eng := containerUtilEngine(0); eng < containerUtilEngineCount; eng++ {
			if st.engines[eng].published {
				if mc.gmp.DeleteCounterSeries(mc.containerUtilCounterVec(eng), st.labels, fp) {
					st.engines[eng].published = false
				}
			}
		}
	}
}

func (mc *MetricsCollector) ageUnvisitedContainerUtilCounters(visitedUtil map[uint64]bool) {
	if len(mc.containerUtilStates) == 0 {
		return
	}
	stalenessTicks := mc.utilStalenessTicks()
	for fp, st := range mc.containerUtilStates {
		if visitedUtil[fp] {
			continue
		}
		devState := mc.deviceStates[st.uuid]
		if devState == nil || !mc.isDeviceStatePublishable(devState) {
			continue
		}
		for eng := containerUtilEngine(0); eng < containerUtilEngineCount; eng++ {
			es := &st.engines[eng]
			if !es.published {
				continue
			}
			sampled := devState.lastProcUtilSampled
			if eng == containerUtilOfa || eng == containerUtilJpg {
				sampled = devState.lastExtUtilSampled
			}
			if sampled {
				es.unavailableStreak = 0
				continue
			}
			es.unavailableStreak++
			if es.unavailableStreak > stalenessTicks {
				if mc.gmp.DeleteCounterSeries(mc.containerUtilCounterVec(eng), st.labels, fp) {
					es.published = false
				}
			}
		}
	}
}

func (mc *MetricsCollector) pruneExitedContainerStates() {
	if mc.store == nil {
		return
	}
	for fp, st := range mc.containerUtilStates {
		if !mc.store.HasContainer(&st.gck) {
			delete(mc.containerUtilStates, fp)
		}
	}
	for fp, entry := range mc.reportedMemoryTotal {
		if !mc.store.HasContainer(&entry.gck) {
			delete(mc.reportedMemoryTotal, fp)
		}
	}
}

func (mc *MetricsCollector) reportContainerDeviceMetrics(
	gck *model.GpuContainerKey,
	uuid string,
	perDeviceMetrics *model.GpuContainerMetrics,
	reportedMemory map[uint64][]string,
	reportedProtectedMemory map[uint64][]string,
	reportedAccounting map[uint64][]string,
	visitedUtil map[uint64]bool,
) {
	if st := mc.deviceStates[uuid]; st != nil && st.invalidated {
		return
	}
	devInfo := mc.devices[uuid]
	if devInfo == nil || mc.store == nil {
		return
	}
	containerLabels, perDeviceLabels, fingerprint, calculatedValues, finished, ok :=
		mc.store.GetActiveMetricLabelsAndValues(gck, devInfo)
	if !ok {
		return
	}
	if finished {
		// Container has already been zeroed and staged for TTL purge: allow only final utilization
		// counter increments on already-registered series without resurrecting live gauges.
		visitedUtil[fingerprint] = true
		mc.reportUtilizationMetrics(gck, uuid, fingerprint, perDeviceLabels, perDeviceMetrics, true)
		return
	}

	var totalMemory float64
	if calculatedValues == nil {
		totalMemory = float64(devInfo.TotalMemory)
	} else {
		prometheus.SetValue(mc.gmp.Requests, containerLabels, calculatedValues.Requests)
		prometheus.SetValue(mc.gmp.Limits, containerLabels, calculatedValues.Limits)
		totalMemory = calculatedValues.TotalMemory
	}
	memory := float64(perDeviceMetrics.MemoryBytes)
	var memoryFootprint float64
	footprintKnown := false
	if totalMemory > 0 {
		prometheus.SetValue(mc.gmp.MemoryTotalBytes, perDeviceLabels, totalMemory)
		if mc.reportedMemoryTotal == nil {
			mc.reportedMemoryTotal = make(map[uint64]reportedDeviceLabel)
		}
		mc.reportedMemoryTotal[fingerprint] = reportedDeviceLabel{gck: *gck, uuid: uuid, labels: perDeviceLabels}
		memoryFootprint = 100.0 * memory / totalMemory
		footprintKnown = true
	} else {
		mc.gmp.MemoryTotalBytes.DeleteLabelValues(perDeviceLabels...)
		delete(mc.reportedMemoryTotal, fingerprint)
	}
	memoryKnown := perDeviceMetrics.MemorySampled && !perDeviceMetrics.MemoryIncomplete
	protectedMemoryKnown := perDeviceMetrics.ProtectedMemorySampled && !perDeviceMetrics.ProtectedMemoryIncomplete
	mc.gmp.SetMemoryValues(
		perDeviceLabels,
		fingerprint,
		memory,
		float64(perDeviceMetrics.ProtectedMemoryBytes),
		memoryFootprint,
		memoryKnown,
		memoryKnown && footprintKnown,
		protectedMemoryKnown,
	)
	delete(mc.reportedMemory, fingerprint)
	if memoryKnown {
		reportedMemory[fingerprint] = perDeviceLabels
	}
	delete(mc.reportedProtectedMemory, fingerprint)
	if protectedMemoryKnown {
		reportedProtectedMemory[fingerprint] = perDeviceLabels
	}
	visitedUtil[fingerprint] = true
	mc.reportUtilizationMetrics(gck, uuid, fingerprint, perDeviceLabels, perDeviceMetrics, false)
	if devInfo.AccountingEnabled {
		mc.reportAccountingMetrics(perDeviceLabels, perDeviceMetrics)
		delete(mc.reportedAccounting, fingerprint)
		if perDeviceMetrics.AccountingSampled {
			reportedAccounting[fingerprint] = perDeviceLabels
		}
	}
}

func (mc *MetricsCollector) containerUtilCounterVec(eng containerUtilEngine) *clientprom.CounterVec {
	if mc.gmp == nil {
		return nil
	}
	switch eng {
	case containerUtilSm:
		return mc.gmp.SmUtil
	case containerUtilMem:
		return mc.gmp.MemoryUtil
	case containerUtilEnc:
		return mc.gmp.EncUtil
	case containerUtilDec:
		return mc.gmp.DecUtil
	case containerUtilOfa:
		return mc.gmp.OfaUtil
	case containerUtilJpg:
		return mc.gmp.JpgUtil
	default:
		return nil
	}
}

func (mc *MetricsCollector) reportUtilizationMetrics(
	gck *model.GpuContainerKey,
	uuid string,
	fingerprint uint64,
	perDeviceLabels []string,
	perDeviceMetrics *model.GpuContainerMetrics,
	finished bool,
) {
	var mediaUtilCond prometheus.ValueCondition = prometheus.PositiveValue
	if mc.cfg != nil && mc.cfg.ReportZeroMediaUtilization {
		mediaUtilCond = nil
	}

	if mc.containerUtilStates == nil {
		mc.containerUtilStates = make(map[uint64]*containerUtilState)
	}
	st, ok := mc.containerUtilStates[fingerprint]
	if !ok {
		st = &containerUtilState{
			gck:    *gck,
			uuid:   uuid,
			labels: perDeviceLabels,
		}
		mc.containerUtilStates[fingerprint] = st
	} else {
		st.uuid = uuid
		st.labels = perDeviceLabels
	}

	type engineSample struct {
		eng     containerUtilEngine
		known   bool
		invalid bool
		delta   float64
		cond    prometheus.ValueCondition
	}
	samples := [containerUtilEngineCount]engineSample{
		{
			eng:     containerUtilSm,
			known:   perDeviceMetrics.SmUtilKnown,
			invalid: perDeviceMetrics.SmUtilInvalid,
			delta:   perDeviceMetrics.SmUtil,
		},
		{
			eng:     containerUtilMem,
			known:   perDeviceMetrics.MemUtilKnown,
			invalid: perDeviceMetrics.MemUtilInvalid,
			delta:   perDeviceMetrics.MemUtil,
		},
		{
			eng:     containerUtilEnc,
			known:   perDeviceMetrics.EncUtilKnown,
			invalid: perDeviceMetrics.EncUtilInvalid,
			delta:   perDeviceMetrics.EncUtil,
			cond:    mediaUtilCond,
		},
		{
			eng:     containerUtilDec,
			known:   perDeviceMetrics.DecUtilKnown,
			invalid: perDeviceMetrics.DecUtilInvalid,
			delta:   perDeviceMetrics.DecUtil,
			cond:    mediaUtilCond,
		},
		{
			eng:     containerUtilOfa,
			known:   perDeviceMetrics.OfaUtilKnown,
			invalid: perDeviceMetrics.OfaUtilInvalid,
			delta:   perDeviceMetrics.OfaUtil,
			cond:    mediaUtilCond,
		},
		{
			eng:     containerUtilJpg,
			known:   perDeviceMetrics.JpgUtilKnown,
			invalid: perDeviceMetrics.JpgUtilInvalid,
			delta:   perDeviceMetrics.JpgUtil,
			cond:    mediaUtilCond,
		},
	}

	stalenessTicks := mc.utilStalenessTicks()
	for _, s := range samples {
		cvec := mc.containerUtilCounterVec(s.eng)
		if cvec == nil {
			continue
		}
		es := &st.engines[s.eng]
		if s.known && !s.invalid {
			es.unavailableStreak = 0
			if es.emitted || s.cond == nil || s.cond(s.delta) {
				es.accumulated += s.delta
				es.emitted = true
				if !es.published {
					prometheus.AddValue(cvec, perDeviceLabels, es.accumulated)
					es.published = true
				} else {
					prometheus.AddValue(cvec, perDeviceLabels, s.delta)
				}
			}
			continue
		}
		if !finished && es.published {
			es.unavailableStreak++
			if es.unavailableStreak > stalenessTicks {
				if mc.gmp.DeleteCounterSeries(cvec, perDeviceLabels, fingerprint) {
					es.published = false
				}
			}
		}
	}
}

func (mc *MetricsCollector) reportAccountingMetrics(
	perDeviceLabels []string,
	perDeviceMetrics *model.GpuContainerMetrics,
) {
	if !perDeviceMetrics.AccountingSampled {
		mc.gmp.DeleteAccountingValues(perDeviceLabels)
		return
	}
	if perDeviceMetrics.AccountingGpuUtil != math.MaxUint32 {
		prometheus.SetValue(mc.gmp.AccountingGpuUtil, perDeviceLabels, float64(perDeviceMetrics.AccountingGpuUtil))
	} else {
		mc.gmp.AccountingGpuUtil.DeleteLabelValues(perDeviceLabels...)
	}
	if perDeviceMetrics.AccountingMemUtil != math.MaxUint32 {
		prometheus.SetValue(mc.gmp.AccountingMemUtil, perDeviceLabels, float64(perDeviceMetrics.AccountingMemUtil))
	} else {
		mc.gmp.AccountingMemUtil.DeleteLabelValues(perDeviceLabels...)
	}
	if perDeviceMetrics.AccountingMaxMemoryBytes != math.MaxUint64 {
		prometheus.SetValue(
			mc.gmp.AccountingMaxMemoryBytes,
			perDeviceLabels,
			float64(perDeviceMetrics.AccountingMaxMemoryBytes),
		)
	} else {
		mc.gmp.AccountingMaxMemoryBytes.DeleteLabelValues(perDeviceLabels...)
	}
	if !prometheus.SetValueConditional(
		mc.gmp.AccountingTimeUs,
		perDeviceLabels,
		float64(perDeviceMetrics.AccountingTimeUs),
		prometheus.PositiveValue,
	) {
		mc.gmp.AccountingTimeUs.DeleteLabelValues(perDeviceLabels...)
	}
	if !prometheus.SetValueConditional(
		mc.gmp.AccountingStartTimeUs,
		perDeviceLabels,
		float64(perDeviceMetrics.AccountingStartTimeUs),
		prometheus.PositiveValue,
	) {
		mc.gmp.AccountingStartTimeUs.DeleteLabelValues(perDeviceLabels...)
	}
	prometheus.SetValue(mc.gmp.AccountingIsRunning, perDeviceLabels, float64(perDeviceMetrics.AccountingIsRunning))
}
