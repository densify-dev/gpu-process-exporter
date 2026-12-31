// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"log"
	"sort"
	"strconv"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/densify-dev/gpu-process-exporter/pkg/prometheus"
)

const (
	maxXidEventsPerTick    = 1024
	xidRetentionMultiplier = 1.5
	defaultXidRetention    = 90 * time.Second
)

type xidDeviceIdentity struct {
	uuid         string
	modelName    string
	registeredAt time.Time
}

type xidCounterRecord struct {
	count            uint64
	createdTimestamp time.Time
}

type retainedXidEntry struct {
	uuid      string
	modelName string
	counts    map[uint64]xidCounterRecord
	expiresAt time.Time
}

type xidEventTracker struct {
	eventSet                nvml.EventSet
	unsupported             bool
	needsRebuild            bool
	rebuildBackoffUntilTick uint64
	lastRebuildLog          time.Time
	registered              map[string]xidDeviceIdentity
	handleToUUID            map[nvml.Device]string
	countsByUUID            map[string]map[uint64]xidCounterRecord
	retainedByUID           map[string]*retainedXidEntry
}

func newXidEventTracker() *xidEventTracker {
	return &xidEventTracker{
		registered:    make(map[string]xidDeviceIdentity),
		handleToUUID:  make(map[nvml.Device]string),
		countsByUUID:  make(map[string]map[uint64]xidCounterRecord),
		retainedByUID: make(map[string]*retainedXidEntry),
	}
}

func (mc *MetricsCollector) xidRetentionDuration() time.Duration {
	if mc.cfg != nil && mc.cfg.ScrapeInterval > 0 {
		return time.Duration(float64(mc.cfg.ScrapeInterval) * xidRetentionMultiplier)
	}
	return defaultXidRetention
}

func (mc *MetricsCollector) ensureXidEventSet() bool {
	if !mc.collectDeviceMetricsEnabled() {
		return false
	}
	if mc.xid == nil {
		mc.xid = newXidEventTracker()
	}
	if mc.xid.unsupported {
		return false
	}
	if mc.xid.needsRebuild {
		if mc.tickCount < mc.xid.rebuildBackoffUntilTick {
			return false
		}
		mc.freeXidEventSet()
		mc.xid.needsRebuild = false
	}
	if mc.xid.eventSet != nil {
		return true
	}
	if mc.eventSetCreateFn == nil {
		mc.xid.unsupported = true
		return false
	}
	set, ret := mc.eventSetCreateFn()
	if ret != nvml.SUCCESS || set == nil {
		if isPermanentUnsupported(ret) {
			mc.xid.unsupported = true
			return false
		}
		nodeName := ""
		if mc.cfg != nil {
			nodeName = mc.cfg.NodeName
		}
		mc.scheduleXidRebuildRateLimited(nodeName, "create", ret)
		return false
	}
	mc.xid.eventSet = set
	return true
}

func (mc *MetricsCollector) freeXidEventSet() {
	if mc.xid == nil {
		return
	}
	if mc.xid.eventSet != nil {
		_ = mc.xid.eventSet.Free()
		mc.xid.eventSet = nil
	}
	clear(mc.xid.registered)
	clear(mc.xid.handleToUUID)
}

func (mc *MetricsCollector) registerDeviceForXidEvents(device nvml.Device, state *deviceState) {
	if state == nil || state.invalidated || state.caps.xidEventsUnsupported || !mc.ensureXidEventSet() {
		return
	}
	uuid := state.info.Uuid
	if _, ok := mc.xid.registered[uuid]; ok {
		// Refresh cached handle mapping in case NVML returned a new handle instance.
		mc.xid.handleToUUID[device] = uuid
		return
	}
	ret := device.RegisterEvents(nvml.EventTypeXidCriticalError, mc.xid.eventSet)
	if ret == nvml.SUCCESS {
		mc.xid.registered[uuid] = xidDeviceIdentity{
			uuid:         uuid,
			modelName:    state.info.ModelName,
			registeredAt: mc.now(),
		}
		mc.xid.handleToUUID[device] = uuid
		delete(mc.xid.retainedByUID, uuid)
		return
	}
	if isPermanentUnsupported(ret) {
		// Per nvml.h: on NVML_ERROR_NOT_SUPPORTED the event set remains valid for other devices;
		// memoize per device so RegisterEvents is not retried on every 1s poll.
		state.caps.xidEventsUnsupported = true
		return
	}
	if isDeviceInvalidatingError(ret) {
		state.markInvalidated(mc)
		return
	}
	// Per nvml.h: after NVML_ERROR_UNKNOWN from nvmlDeviceRegisterEvents, the event set is in an
	// undefined state and must be freed immediately rather than reused for other GPUs or Wait(0).
	nodeName := ""
	if mc.cfg != nil {
		nodeName = mc.cfg.NodeName
	}
	mc.freeXidEventSet()
	mc.scheduleXidRebuildRateLimited(nodeName, "register", ret)
}

func (mc *MetricsCollector) drainXidEvents() {
	if !mc.collectDeviceMetricsEnabled() || mc.xid == nil || mc.xid.eventSet == nil || mc.xid.needsRebuild {
		return
	}
	nodeName := ""
	if mc.cfg != nil {
		nodeName = mc.cfg.NodeName
	}

	for i := 0; i < maxXidEventsPerTick; i++ {
		ev, ret := mc.xid.eventSet.Wait(0)
		if ret == nvml.ERROR_TIMEOUT {
			mc.xid.rebuildBackoffUntilTick = 0
			return
		}
		if ret != nvml.SUCCESS {
			mc.scheduleXidRebuildRateLimited(nodeName, "wait", ret)
			return
		}
		if ev.EventType&nvml.EventTypeXidCriticalError == 0 {
			continue
		}

		// Resolve device identity strictly from cached handleToUUID; never call GetUUID() on a faulted GPU.
		uuid, ok := mc.xid.handleToUUID[ev.Device]
		if !ok {
			continue
		}
		ident := mc.xid.registered[uuid]

		counts := mc.xid.countsByUUID[uuid]
		if counts == nil {
			counts = make(map[uint64]xidCounterRecord)
			mc.xid.countsByUUID[uuid] = counts
		}
		rec := counts[ev.EventData]
		if rec.count == 0 {
			rec.createdTimestamp = ident.registeredAt
		}
		rec.count++
		counts[ev.EventData] = rec

		log.Printf(
			"nvml: xid event node=%s gpu_uuid=%s gpu_model=%q xid=%d gpu_instance_id=%d compute_instance_id=%d count=%d",
			nodeName,
			uuid,
			ident.modelName,
			ev.EventData,
			ev.GpuInstanceId,
			ev.ComputeInstanceId,
			rec.count,
		)
	}
}

func (mc *MetricsCollector) scheduleXidRebuildRateLimited(nodeName, op string, ret nvml.Return) {
	mc.xid.needsRebuild = true
	// Allow an immediate first rebuild on the next tick; if the fresh EventSet still hits
	// an error while a GPU remains faulted, back off to slow-tier cadence.
	if mc.xid.rebuildBackoffUntilTick == 0 {
		mc.xid.rebuildBackoffUntilTick = mc.tickCount + 1
	} else {
		mc.xid.rebuildBackoffUntilTick = mc.tickCount + mc.slowPollTicks()
	}

	now := mc.now()
	window := mc.errorLogWindow()
	if mc.xid.lastRebuildLog.IsZero() || now.Sub(mc.xid.lastRebuildLog) >= window {
		mc.xid.lastRebuildLog = now
		log.Printf(
			"nvml: xid event set reported %s during %s on node=%s; scheduling rebuild",
			nvml.ErrorString(ret),
			op,
			nodeName,
		)
	}
}

func (mc *MetricsCollector) retainXidOnDeviceRemoval(uuid, modelName string) {
	if mc.xid == nil {
		return
	}
	delete(mc.xid.registered, uuid)
	for h, u := range mc.xid.handleToUUID {
		if u == uuid {
			delete(mc.xid.handleToUUID, h)
		}
	}

	counts := mc.xid.countsByUUID[uuid]
	if len(counts) == 0 {
		delete(mc.xid.countsByUUID, uuid)
		return
	}
	copied := make(map[uint64]xidCounterRecord, len(counts))
	for xid, rec := range counts {
		copied[xid] = rec
	}
	mc.xid.retainedByUID[uuid] = &retainedXidEntry{
		uuid:      uuid,
		modelName: modelName,
		counts:    copied,
		expiresAt: mc.now().Add(mc.xidRetentionDuration()),
	}
}

func (mc *MetricsCollector) pruneExpiredRetainedXids() {
	if mc.xid == nil {
		return
	}
	now := mc.now()
	for uuid, entry := range mc.xid.retainedByUID {
		if now.After(entry.expiresAt) {
			delete(mc.xid.retainedByUID, uuid)
			delete(mc.xid.countsByUUID, uuid)
		}
	}
}

func (mc *MetricsCollector) xidErrorsForDevice(uuid string) []prometheus.XidErrorCount {
	if mc.xid == nil {
		return nil
	}
	return buildXidErrorCounts(mc.xid.countsByUUID[uuid])
}

func buildXidErrorCounts(counts map[uint64]xidCounterRecord) []prometheus.XidErrorCount {
	if len(counts) == 0 {
		return nil
	}
	xids := make([]uint64, 0, len(counts))
	for xid := range counts {
		xids = append(xids, xid)
	}
	sort.Slice(xids, func(i, j int) bool { return xids[i] < xids[j] })

	out := make([]prometheus.XidErrorCount, 0, len(xids))
	for _, xid := range xids {
		rec := counts[xid]
		out = append(out, prometheus.XidErrorCount{
			Xid:              strconv.FormatUint(xid, 10),
			Count:            float64(rec.count),
			CreatedTimestamp: rec.createdTimestamp,
		})
	}
	return out
}
