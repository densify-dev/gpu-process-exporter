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
)

const (
	pidCachePruneCadenceTicks = uint64(64)
	pidCacheMaxIdlePolls      = uint64(64)
	pidCacheImmediatePruneCap = 256
	defaultHandleErrLogWindow = 10 * time.Second
)

type handleErrorLogState struct {
	op      string
	lastRet nvml.Return
	lastLog time.Time
}

type resolvedPid struct {
	gck      *model.GpuContainerKey
	identity process.ProcessIdentity
	ok       bool
}

type MetricsCollector struct {
	store                            *kube.Store
	gmp                              *prometheus.GpuMetricsProvider
	cfg                              *config.Config
	devices                          map[string]*model.DeviceInfo
	deviceStates                     map[string]*deviceState
	handleErrLog                     map[int]handleErrorLogState
	reportedMemory                   map[uint64][]string
	reportedProtectedMemory          map[uint64][]string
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
		handleErrLog:                     make(map[int]handleErrorLogState),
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
		}
	}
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

func (mc *MetricsCollector) logHandleErrorRateLimited(index int, ret nvml.Return) {
	mc.logLookupErrorRateLimited(index, "handle", ret, "nvml: get device handle for index %d failed: %s")
}

func (mc *MetricsCollector) logUuidErrorRateLimited(index int, ret nvml.Return) {
	mc.logLookupErrorRateLimited(index, "uuid", ret, "nvml: get uuid for device index %d failed: %s")
}

func (mc *MetricsCollector) logLookupErrorRateLimited(index int, op string, ret nvml.Return, format string) {
	if mc.handleErrLog == nil {
		mc.handleErrLog = make(map[int]handleErrorLogState)
	}
	now := mc.now()
	window := defaultHandleErrLogWindow
	if mc.cfg != nil {
		if mc.cfg.ScrapeInterval > window {
			window = mc.cfg.ScrapeInterval
		}
		if d := 10 * mc.cfg.DriverPollInterval; d > window {
			window = d
		}
	}
	prev, exists := mc.handleErrLog[index]
	if !exists || prev.op != op || prev.lastRet != ret || now.Sub(prev.lastLog) >= window {
		mc.handleErrLog[index] = handleErrorLogState{op: op, lastRet: ret, lastLog: now}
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
		log.Printf("nvml: get device count failed: %s", nvml.ErrorString(ret))
		mc.reportMetrics(nil)
		return
	}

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
		delete(mc.handleErrLog, i)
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

func (mc *MetricsCollector) expireSlowTelemetryForIndex(index int) {
	for _, st := range mc.deviceStates {
		if st == nil || st.info == nil || st.info.Index != index {
			continue
		}
		st.slowSnapshot = deviceSlowTelemetry{}
		st.primed = false
	}
}

func (mc *MetricsCollector) resolveDeviceState(index int, device nvml.Device, uuid string) *deviceState {
	state, ok := mc.deviceStates[uuid]
	if !ok {
		if info, exists := mc.devices[uuid]; exists && info != nil {
			info.Index = index
			state = newDeviceState(info)
			state.syntheticCapacity = info.TotalMemory > 0
			state.procUtilCursor.lastSeenTs = mc.utilizationLastSeenByGpu[uuid]
			state.extProcUtilCursor.lastSeenTs = mc.extendedUtilizationLastSeenByGpu[uuid]
			mc.deviceStates[uuid] = state
		}
	}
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
			return state
		}
		// Invalidate cached handles/capabilities on reset, MIG mode change, or index change
		// while preserving monotonic device counters and log rate-limit flags via carryOverFrom.
		prev = state
		if state.invalidated {
			delete(mc.utilizationLastSeenByGpu, uuid)
			delete(mc.extendedUtilizationLastSeenByGpu, uuid)
		}
		state.gpm.freeSamples()
		delete(mc.deviceStates, uuid)
		delete(mc.devices, uuid)
		if mc.bridge != nil {
			mc.bridge.InvalidateHandle(uuid)
		}
	}

	discovered, ok := mc.discoverDevice(index, device, uuid, prev)
	if !ok {
		return nil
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
	info := state.info
	accountingStatsMap := make(map[uint32]nvml.AccountingStats)
	accountingStatsKnown := make(map[uint32]bool)
	enrichedPids := make(map[uint32]bool)

	regularScan := scanRunningProcessMemoryWithState(device, state)
	protectedScan := mc.scanProtectedProcessMemoryWithState(
		info.Uuid,
		device,
		state,
		regularScan.hasMpsClients(),
	)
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
	idleKnownContainers := mc.collectIdleKnownContainers(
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
	)
}

func (mc *MetricsCollector) collectIdleKnownContainers(
	regularScan processMemoryScan,
	protectedScan processMemoryScan,
	mpsClientPids map[uint32]uint64,
	mpsActiveOnGpu bool,
	soleMpsOwner *model.GpuContainerKey,
	pidCache map[uint32]resolvedPid,
) map[model.GpuContainerKey]bool {
	idleKnown := make(map[model.GpuContainerKey]bool)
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
	return idleKnown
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
) sharedGpuSamples {
	res := mc.readUnifiedProcessUtilization(uuid, device, state)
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
	for gck, perContainerMetrics := range currentMetrics {
		for uuid, perDeviceMetrics := range perContainerMetrics {
			mc.reportContainerDeviceMetrics(
				&gck,
				uuid,
				perDeviceMetrics,
				reportedMemory,
				reportedProtectedMemory,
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
}

func (mc *MetricsCollector) reportContainerDeviceMetrics(
	gck *model.GpuContainerKey,
	uuid string,
	perDeviceMetrics *model.GpuContainerMetrics,
	reportedMemory map[uint64][]string,
	reportedProtectedMemory map[uint64][]string,
) {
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
		mc.reportUtilizationMetrics(perDeviceLabels, perDeviceMetrics)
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
		memoryFootprint = 100.0 * memory / totalMemory
		footprintKnown = true
	} else {
		mc.gmp.MemoryTotalBytes.DeleteLabelValues(perDeviceLabels...)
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
	mc.reportUtilizationMetrics(perDeviceLabels, perDeviceMetrics)
	if devInfo.AccountingEnabled {
		mc.reportAccountingMetrics(perDeviceLabels, perDeviceMetrics)
	}
}

func (mc *MetricsCollector) reportUtilizationMetrics(
	perDeviceLabels []string,
	perDeviceMetrics *model.GpuContainerMetrics,
) {
	var mediaUtilCond prometheus.ValueCondition = prometheus.PositiveValue
	if mc.cfg != nil && mc.cfg.ReportZeroMediaUtilization {
		mediaUtilCond = nil
	}
	smKnown := (perDeviceMetrics.SmUtilKnown || perDeviceMetrics.UtilSampled) && !perDeviceMetrics.SmUtilInvalid
	memKnown := (perDeviceMetrics.MemUtilKnown || perDeviceMetrics.UtilSampled) && !perDeviceMetrics.MemUtilInvalid
	encKnown := (perDeviceMetrics.EncUtilKnown || perDeviceMetrics.UtilSampled) && !perDeviceMetrics.EncUtilInvalid
	decKnown := (perDeviceMetrics.DecUtilKnown || perDeviceMetrics.UtilSampled) && !perDeviceMetrics.DecUtilInvalid
	ofaKnown := (perDeviceMetrics.OfaUtilKnown || perDeviceMetrics.ExtUtilSampled) && !perDeviceMetrics.OfaUtilInvalid
	jpgKnown := (perDeviceMetrics.JpgUtilKnown || perDeviceMetrics.ExtUtilSampled) && !perDeviceMetrics.JpgUtilInvalid

	if smKnown {
		prometheus.AddValue(mc.gmp.SmUtil, perDeviceLabels, perDeviceMetrics.SmUtil)
	}
	if memKnown {
		prometheus.AddValue(mc.gmp.MemoryUtil, perDeviceLabels, perDeviceMetrics.MemUtil)
	}
	if encKnown {
		_ = prometheus.AddValueConditional(mc.gmp.EncUtil, perDeviceLabels, perDeviceMetrics.EncUtil, mediaUtilCond)
	}
	if decKnown {
		_ = prometheus.AddValueConditional(mc.gmp.DecUtil, perDeviceLabels, perDeviceMetrics.DecUtil, mediaUtilCond)
	}
	if ofaKnown {
		_ = prometheus.AddValueConditional(mc.gmp.OfaUtil, perDeviceLabels, perDeviceMetrics.OfaUtil, mediaUtilCond)
	}
	if jpgKnown {
		_ = prometheus.AddValueConditional(mc.gmp.JpgUtil, perDeviceLabels, perDeviceMetrics.JpgUtil, mediaUtilCond)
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
