// SPDX-License-Identifier: Apache-2.0

// Package model implements the domain model of this exporter
package model

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/densify-dev/gpu-process-exporter/pkg/value"
	"k8s.io/apimachinery/pkg/types"
)

var ErrUnknownDeviceMemory = errors.New("device total memory is zero")

const containerLabelCount = 6

type GpuAllocationType int

const (
	K8sResource GpuAllocationType = iota
	KaiScheduler
)

func (gat GpuAllocationType) String() (s string) {
	switch gat {
	case K8sResource:
		s = "K8sResource"
	case KaiScheduler:
		s = "KaiScheduler"
	}
	return
}

type GpuContainerKey struct {
	ContainerId string
	PodUid      types.UID
}

func (k *GpuContainerKey) String() (s string) {
	if k != nil {
		s = string(k.PodUid) + "/" + k.ContainerId
	}
	return
}

type CalculatedValues struct {
	Requests    float64
	Limits      float64
	TotalMemory float64
}

type DeviceModelFingerprint struct {
	ModelName       string
	Fingerprint     uint64
	isSet           bool
	PerDeviceLabels []string
}

func (dmf *DeviceModelFingerprint) IsSet() bool {
	return dmf != nil && dmf.isSet && len(dmf.PerDeviceLabels) >= containerLabelCount
}

func (dmf *DeviceModelFingerprint) ContainerLabels() []string {
	if !dmf.IsSet() {
		return nil
	}
	return dmf.PerDeviceLabels[:containerLabelCount:containerLabelCount]
}

func (dmf *DeviceModelFingerprint) ConditionallySet(uuid, modelName string, containerLabels []string) {
	if dmf == nil {
		return
	}
	if dmf.ModelName == value.Empty {
		dmf.ModelName = modelName
	}
	if !dmf.isSet && len(containerLabels) > 0 {
		dmf.PerDeviceLabels = append([]string(nil), containerLabels...)
		dmf.PerDeviceLabels = append(dmf.PerDeviceLabels, uuid, dmf.ModelName)
		dmf.Fingerprint = value.Fingerprint(dmf.PerDeviceLabels)
		dmf.isSet = true
	}
}

type LabelFingerprint struct {
	Labels      []string
	Fingerprint uint64
}

type GpuContainer struct {
	*GpuContainerKey
	NodeName                string
	Namespace               string
	PodName                 string
	ContainerName           string
	GpuAllocationType       GpuAllocationType
	GpuUuid                 string
	GpuRequest              *int64
	GpuLimit                *int64
	GpuFraction             *float64
	GpuFractionLimit        *float64
	GpuMemory               *uint64
	GpuMemoryRequestBytes   *uint64
	GpuMemoryLimitBytes     *uint64
	GPUNumDevices           *uint64
	FinishedAt              time.Time
	CleanupFrom             time.Time
	calculatedValuesMu      sync.Mutex
	calculatedValuesByGpu   map[string]*CalculatedValues
	calculatedCapacityByGpu map[string]uint64
	calcErrLogged           bool
	DeviceLabels            map[string]*DeviceModelFingerprint
}

func (gc *GpuContainer) GetCalculatedValues(devInfo *DeviceInfo) *CalculatedValues {
	if gc == nil {
		return nil
	}
	var gpuKey string
	var devTotal uint64
	if devInfo != nil {
		gpuKey = devInfo.Uuid
		devTotal = devInfo.TotalMemory
	}
	gc.calculatedValuesMu.Lock()
	defer gc.calculatedValuesMu.Unlock()
	cached, hasCached := gc.calculatedValuesByGpu[gpuKey]
	prevTotal, hasCap := gc.calculatedCapacityByGpu[gpuKey]
	if !hasCap || prevTotal != devTotal || (!hasCached && devInfo != nil && (gc.GpuRequest != nil || gc.GpuLimit != nil)) {
		if gc.calculatedValuesByGpu != nil {
			delete(gc.calculatedValuesByGpu, gpuKey)
		}
		if gc.calculatedCapacityByGpu == nil {
			gc.calculatedCapacityByGpu = make(map[string]uint64, 2)
		}
		gc.calculatedCapacityByGpu[gpuKey] = devTotal
		gcc := &gpuContainerCalculator{
			gc:      gc,
			devInfo: devInfo,
			gpuKey:  gpuKey,
		}
		gcc.calculate()
		cached = gc.calculatedValuesByGpu[gpuKey]
	}
	return cached
}

func (gc *GpuContainer) ResetCalculatedValues() {
	if gc == nil {
		return
	}
	gc.calculatedValuesMu.Lock()
	defer gc.calculatedValuesMu.Unlock()
	gc.calculatedValuesByGpu = nil
	gc.calculatedCapacityByGpu = nil
	gc.calcErrLogged = false
}

func (gc *GpuContainer) ResetDeviceLabelCache() {
	if gc == nil {
		return
	}
	for _, device := range gc.DeviceLabels {
		if device == nil {
			continue
		}
		device.Fingerprint = 0
		device.isSet = false
		device.PerDeviceLabels = nil
	}
}

func (gc *GpuContainer) GetContainerLabels() []string {
	var containerID string
	if gc.GpuContainerKey != nil {
		containerID = gc.ContainerId
	}
	return []string{
		gc.NodeName,
		gc.Namespace,
		gc.PodName,
		gc.ContainerName,
		containerID,
		gc.GpuAllocationType.String(),
	}
}

func (gc *GpuContainer) GetPerDeviceLabels(deviceKey string) (labels []string) {
	labels, _ = gc.GetPerDeviceLabelsFingerprint(deviceKey)
	return
}

func (gc *GpuContainer) GetPerDeviceLabelsFingerprint(deviceKey string) (labels []string, fingerprint uint64) {
	if modelFingerprint := gc.DeviceLabels[deviceKey]; modelFingerprint != nil {
		modelFingerprint.ConditionallySet(deviceKey, modelFingerprint.ModelName, gc.GetContainerLabels())
		labels = modelFingerprint.PerDeviceLabels
		fingerprint = modelFingerprint.Fingerprint
		return
	}
	labels = gc.GetContainerLabels()
	return
}

func (gc *GpuContainer) GetAllPerDeviceLabels() (allLabels [][]string) {
	for deviceKey := range gc.DeviceLabels {
		allLabels = append(allLabels, gc.GetPerDeviceLabels(deviceKey))
	}
	return
}

func (gc *GpuContainer) GetAllPerDeviceLabelFingerprints() (all []LabelFingerprint) {
	for deviceKey := range gc.DeviceLabels {
		labels, fingerprint := gc.GetPerDeviceLabelsFingerprint(deviceKey)
		all = append(all, LabelFingerprint{
			Labels:      labels,
			Fingerprint: fingerprint,
		})
	}
	return
}

type gpuContainerCalculator struct {
	gc      *GpuContainer
	devInfo *DeviceInfo
	gpuKey  string
}

func (gcc *gpuContainerCalculator) calculate() {
	if requests, limits, totalMemory, err := gcc.gc.calculate(gcc.devInfo); err == nil {
		if gcc.gc.calculatedValuesByGpu == nil {
			gcc.gc.calculatedValuesByGpu = make(map[string]*CalculatedValues, 2)
		}
		gcc.gc.calculatedValuesByGpu[gcc.gpuKey] = &CalculatedValues{
			Requests:    requests,
			Limits:      limits,
			TotalMemory: totalMemory,
		}
	} else if !errors.Is(err, ErrUnknownDeviceMemory) && !gcc.gc.calcErrLogged {
		gcc.gc.calcErrLogged = true
		log.Printf("Error calculating GPU resources for container %s: %v", gcc.gc.String(), err)
	}
}

func (gc *GpuContainer) calculate(devInfo *DeviceInfo) (requests, limits, totalMemory float64, err error) {
	if gc == nil || devInfo == nil {
		return 0, 0, 0, fmt.Errorf("gpu container or device info is nil")
	}
	totalMemory = float64(devInfo.TotalMemory)
	if gc.GpuRequest != nil || gc.GpuLimit != nil {
		requests, limits = gc.k8sResourceRequestsLimits()
		return requests, limits, totalMemory, nil
	}
	if devInfo.TotalMemory == 0 {
		return 0, 0, 0, ErrUnknownDeviceMemory
	}
	return gc.calculateKaiResources(devInfo.TotalMemory)
}

func (gc *GpuContainer) k8sResourceRequestsLimits() (requests, limits float64) {
	if gc.GpuRequest != nil {
		requests = float64(*gc.GpuRequest)
	} else if gc.GpuLimit != nil {
		requests = float64(*gc.GpuLimit)
	}
	if gc.GpuLimit != nil {
		limits = float64(*gc.GpuLimit)
	} else {
		limits = requests
	}
	return requests, limits
}

func (gc *GpuContainer) calculateKaiResources(deviceTotal uint64) (requests, limits, totalMemory float64, err error) {
	totalMemory = float64(deviceTotal)
	switch {
	case gc.GpuFraction != nil:
		requests = *gc.GpuFraction
		limits = requests
		if limit := gc.GpuFractionLimit; limit != nil && *limit > 0 && *limit >= requests && *limit < 1 {
			limits = *limit
		}
		totalMemory *= limits
	case gc.GpuMemoryRequestBytes != nil:
		requestBytes := *gc.GpuMemoryRequestBytes
		limitBytes := requestBytes
		if limit := gc.GpuMemoryLimitBytes; limit != nil && *limit >= requestBytes {
			limitBytes = *limit
		}
		// KAI schedules whole MiB rounded down; fractiond enforces whole MiB rounded up.
		requests = float64(requestBytes/MiB) * MiB / totalMemory
		limitMemory := roundUpMemoryLimitBytes(limitBytes)
		limits = limitMemory / totalMemory
		totalMemory = limitMemory
	case gc.GpuMemory != nil:
		totalMemory = float64(*gc.GpuMemory) * MiB
		requests = totalMemory / float64(deviceTotal)
		if limit := gc.GpuMemoryLimitBytes; limit != nil && *limit >= MiB && float64(*limit) >= totalMemory {
			totalMemory = roundUpMemoryLimitBytes(*limit)
		}
		limits = totalMemory / float64(deviceTotal)
	case gc.GPUNumDevices != nil:
		// KAI whole-device pod with gpu-fraction-num-devices only (1.0 GPU per requested device).
		num := float64(*gc.GPUNumDevices)
		return num, num, totalMemory, nil
	default:
		return 0, 0, 0, fmt.Errorf("no KAI annotations to determine fractional GPU request/limit")
	}
	if gc.GPUNumDevices != nil {
		requests *= float64(*gc.GPUNumDevices)
		limits *= float64(*gc.GPUNumDevices)
	}
	return requests, limits, totalMemory, nil
}

func roundUpMemoryLimitBytes(bytes uint64) float64 {
	mib := bytes / MiB
	if bytes%MiB != 0 {
		mib++
	}
	return float64(mib) * MiB
}

type GpuContainerMetrics struct {
	MemoryBytes               uint64
	MemorySampled             bool
	MemoryIncomplete          bool
	ProtectedMemoryBytes      uint64
	ProtectedMemorySampled    bool
	ProtectedMemoryIncomplete bool
	SmUtil                    float64
	SmUtilKnown               bool
	SmUtilInvalid             bool
	EncUtil                   float64
	EncUtilKnown              bool
	EncUtilInvalid            bool
	DecUtil                   float64
	DecUtilKnown              bool
	DecUtilInvalid            bool
	MemUtil                   float64
	MemUtilKnown              bool
	MemUtilInvalid            bool
	UtilSampled               bool
	OfaUtil                   float64
	OfaUtilKnown              bool
	OfaUtilInvalid            bool
	JpgUtil                   float64
	JpgUtilKnown              bool
	JpgUtilInvalid            bool
	ExtUtilSampled            bool
	AccountingSampled         bool
	AccountingGpuUtil         uint32
	AccountingMemUtil         uint32
	AccountingMaxMemoryBytes  uint64
	AccountingTimeUs          uint64
	AccountingStartTimeUs     uint64
	AccountingIsRunning       uint32
}
