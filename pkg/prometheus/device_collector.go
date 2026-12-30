// SPDX-License-Identifier: Apache-2.0

package prometheus

import (
	"log"
	"math"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	LabelXid               = "xid"
	LabelGpuIndex          = "gpu_index"
	LabelDriverVersion     = "driver_version"
	LabelCudaDriverVersion = "cuda_driver_version"
	LabelPciBusId          = "pci_bus_id"
	LabelSerial            = "serial"
	LabelArchitecture      = "architecture"
	LabelMigEnabled        = "mig_enabled"

	// Table A: Framebuffer memory
	MetricDeviceMemoryUsedBytesName     = "kubex_gpu_device_memory_used_bytes"
	MetricDeviceMemoryFreeBytesName     = "kubex_gpu_device_memory_free_bytes"
	MetricDeviceMemoryReservedBytesName = "kubex_gpu_device_memory_reserved_bytes"

	// Table B: Coarse engine utilization
	MetricDeviceSmUtilName     = "kubex_gpu_device_sm_utilization_percent_seconds_total"
	MetricDeviceMemoryUtilName = "kubex_gpu_device_memory_utilization_percent_seconds_total"
	MetricDeviceEncUtilName    = "kubex_gpu_device_enc_utilization_percent_seconds_total"
	MetricDeviceDecUtilName    = "kubex_gpu_device_dec_utilization_percent_seconds_total"

	// Table C: Clocks, temperatures, power & energy
	MetricDeviceSmClockHertzName                 = "kubex_gpu_device_sm_clock_hertz"
	MetricDeviceMemoryClockHertzName             = "kubex_gpu_device_memory_clock_hertz"
	MetricDeviceTemperatureCelsiusName           = "kubex_gpu_device_temperature_celsius"
	MetricDeviceMemoryTemperatureCelsiusName     = "kubex_gpu_device_memory_temperature_celsius"
	MetricDevicePowerUsageWattsName              = "kubex_gpu_device_power_usage_watts"
	MetricDeviceEnergyConsumptionJoulesTotalName = "kubex_gpu_device_energy_consumption_joules_total"

	// Table D: Interconnect throughput
	MetricDevicePcieTxBytesPerSecondName = "kubex_gpu_device_pcie_tx_bytes_per_second"
	MetricDevicePcieRxBytesPerSecondName = "kubex_gpu_device_pcie_rx_bytes_per_second"
	MetricDeviceNvlinkTxBytesTotalName   = "kubex_gpu_device_nvlink_tx_bytes_total"
	MetricDeviceNvlinkRxBytesTotalName   = "kubex_gpu_device_nvlink_rx_bytes_total"

	// Table E: Errors, throttling violations & row remapper
	MetricDevicePcieReplayTotalName                  = "kubex_gpu_device_pcie_replay_total"
	MetricDeviceXidErrorsTotalName                   = "kubex_gpu_device_xid_errors_total"
	MetricDevicePowerViolationSecondsTotalName       = "kubex_gpu_device_power_violation_seconds_total"
	MetricDeviceThermalViolationSecondsTotalName     = "kubex_gpu_device_thermal_violation_seconds_total"
	MetricDeviceSyncBoostViolationSecondsTotalName   = "kubex_gpu_device_sync_boost_violation_seconds_total"
	MetricDeviceBoardLimitViolationSecondsTotalName  = "kubex_gpu_device_board_limit_violation_seconds_total"
	MetricDeviceLowUtilViolationSecondsTotalName     = "kubex_gpu_device_low_util_violation_seconds_total"
	MetricDeviceReliabilityViolationSecondsTotalName = "kubex_gpu_device_reliability_violation_seconds_total"
	MetricDeviceClockThrottleReasonsBitmaskName      = "kubex_gpu_device_clock_throttle_reasons_bitmask"
	MetricDeviceRowRemapCorrectableTotalName         = "kubex_gpu_device_row_remap_correctable_total"
	MetricDeviceRowRemapUncorrectableTotalName       = "kubex_gpu_device_row_remap_uncorrectable_total"
	MetricDeviceRowRemapFailedName                   = "kubex_gpu_device_row_remap_failed"

	// Table F: Hopper+ GPM profiling utilization
	MetricDeviceGrEngineActiveName = "kubex_gpu_device_gr_engine_active_percent_seconds_total"
	MetricDeviceTensorActiveName   = "kubex_gpu_device_tensor_active_percent_seconds_total"
	MetricDeviceDramActiveName     = "kubex_gpu_device_dram_active_percent_seconds_total"

	// Table G: Static device metadata
	MetricDeviceInfoName = "kubex_gpu_device_info"
)

// OptionalFloat64 carries a metric value together with its validity flag.
// Invalid readings are omitted from scrapes rather than emitted as synthetic zeros.
type OptionalFloat64 struct {
	Value float64
	Valid bool
}

// ValidFloat64 returns a valid OptionalFloat64 if v is finite, or an invalid value otherwise.
func ValidFloat64(v float64) OptionalFloat64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return OptionalFloat64{}
	}
	return OptionalFloat64{Value: v, Valid: true}
}

// DeviceInfoLabels holds static attributes exported on kubex_gpu_device_info.
type DeviceInfoLabels struct {
	GpuIndex          string
	DriverVersion     string
	CudaDriverVersion string
	PciBusId          string
	Serial            string
	Architecture      string
	MigEnabled        string
}

// XidErrorCount holds an exporter-local XID error counter entry for one XID code.
type XidErrorCount struct {
	Xid              string
	Count            float64
	CreatedTimestamp time.Time
}

// DeviceTelemetry is an immutable per-GPU snapshot published to DeviceCollector.
type DeviceTelemetry struct {
	Node     string
	GpuUuid  string
	GpuModel string

	// Always exported when TotalMemory > 0 (even when COLLECT_DEVICE_METRICS=false).
	MemoryTotalBytes OptionalFloat64

	// Exported when COLLECT_DEVICE_METRICS=true.
	InfoPresent bool
	Info        DeviceInfoLabels

	// Table A: Framebuffer memory
	MemoryUsedBytes     OptionalFloat64
	MemoryFreeBytes     OptionalFloat64
	MemoryReservedBytes OptionalFloat64

	// Table B: Coarse utilization counters
	SmUtilPercentSecondsTotal     OptionalFloat64
	MemoryUtilPercentSecondsTotal OptionalFloat64
	EncUtilPercentSecondsTotal    OptionalFloat64
	DecUtilPercentSecondsTotal    OptionalFloat64

	// Table C: Clocks, temperatures, power & energy
	SmClockHertz                 OptionalFloat64
	MemoryClockHertz             OptionalFloat64
	TemperatureCelsius           OptionalFloat64
	MemoryTemperatureCelsius     OptionalFloat64
	PowerUsageWatts              OptionalFloat64
	EnergyConsumptionJoulesTotal OptionalFloat64

	// Table D: Interconnect throughput
	PcieTxBytesPerSecond OptionalFloat64
	PcieRxBytesPerSecond OptionalFloat64
	NvlinkTxBytesTotal   OptionalFloat64
	NvlinkRxBytesTotal   OptionalFloat64

	// Table E: Errors, violations & row remapper
	PcieReplayTotal                  OptionalFloat64
	PowerViolationSecondsTotal       OptionalFloat64
	ThermalViolationSecondsTotal     OptionalFloat64
	SyncBoostViolationSecondsTotal   OptionalFloat64
	BoardLimitViolationSecondsTotal  OptionalFloat64
	LowUtilViolationSecondsTotal     OptionalFloat64
	ReliabilityViolationSecondsTotal OptionalFloat64
	ClockThrottleReasonsBitmask      OptionalFloat64
	RowRemapCorrectableTotal         OptionalFloat64
	RowRemapUncorrectableTotal       OptionalFloat64
	RowRemapFailed                   OptionalFloat64

	// Table F: Hopper+ GPM profiling counters
	GrEngineActivePercentSecondsTotal OptionalFloat64
	TensorActivePercentSecondsTotal   OptionalFloat64
	DramActivePercentSecondsTotal     OptionalFloat64

	// Table E: Lazy XID error counters
	XidErrors []XidErrorCount
}

// DeviceSnapshot is an immutable snapshot of all GPU devices on the node.
type DeviceSnapshot struct {
	Devices []DeviceTelemetry
}

type deviceMetricSpec struct {
	name      string
	desc      *prometheus.Desc
	valueType prometheus.ValueType
	extract   func(*DeviceTelemetry) OptionalFloat64
}

// DeviceCollector is a scrape-decoupled Prometheus Collector backed by an atomic DeviceSnapshot.
// It never calls NVML during HTTP scrapes.
type DeviceCollector struct {
	snapshot atomic.Pointer[DeviceSnapshot]
	specs    []deviceMetricSpec
	infoDesc *prometheus.Desc
	xidDesc  *prometheus.Desc
}

func NewDeviceCollector() *DeviceCollector {
	deviceLabels := []string{LabelNode, LabelGpuUuid, LabelGpuModel}
	infoLabels := []string{
		LabelNode,
		LabelGpuUuid,
		LabelGpuModel,
		LabelGpuIndex,
		LabelDriverVersion,
		LabelCudaDriverVersion,
		LabelPciBusId,
		LabelSerial,
		LabelArchitecture,
		LabelMigEnabled,
	}
	xidLabels := []string{LabelNode, LabelGpuUuid, LabelGpuModel, LabelXid}

	makeSpec := func(
		name, help string,
		valueType prometheus.ValueType,
		extract func(*DeviceTelemetry) OptionalFloat64,
	) deviceMetricSpec {
		return deviceMetricSpec{
			name:      name,
			desc:      prometheus.NewDesc(name, help, deviceLabels, nil),
			valueType: valueType,
			extract:   extract,
		}
	}

	specs := []deviceMetricSpec{
		// Table A: Framebuffer memory
		makeSpec(
			MetricDeviceMemoryTotalBytesName,
			"Total physical GPU memory in bytes",
			prometheus.GaugeValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.MemoryTotalBytes },
		),
		makeSpec(
			MetricDeviceMemoryUsedBytesName,
			"Used physical GPU framebuffer memory in bytes as reported by NVML",
			prometheus.GaugeValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.MemoryUsedBytes },
		),
		makeSpec(
			MetricDeviceMemoryFreeBytesName,
			"Free physical GPU framebuffer memory in bytes as reported by NVML",
			prometheus.GaugeValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.MemoryFreeBytes },
		),
		makeSpec(
			MetricDeviceMemoryReservedBytesName,
			"Driver and firmware reserved physical GPU framebuffer memory in bytes",
			prometheus.GaugeValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.MemoryReservedBytes },
		),

		// Table B: Coarse engine utilization
		makeSpec(
			MetricDeviceSmUtilName,
			"Accumulated GPU SM utilization percent-seconds",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.SmUtilPercentSecondsTotal },
		),
		makeSpec(
			MetricDeviceMemoryUtilName,
			"Accumulated GPU memory controller utilization percent-seconds",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.MemoryUtilPercentSecondsTotal },
		),
		makeSpec(
			MetricDeviceEncUtilName,
			"Accumulated GPU video encoder utilization percent-seconds",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.EncUtilPercentSecondsTotal },
		),
		makeSpec(
			MetricDeviceDecUtilName,
			"Accumulated GPU video decoder utilization percent-seconds",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.DecUtilPercentSecondsTotal },
		),

		// Table C: Clocks, temperatures, power & energy
		makeSpec(
			MetricDeviceSmClockHertzName,
			"Current GPU SM clock frequency in hertz",
			prometheus.GaugeValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.SmClockHertz },
		),
		makeSpec(
			MetricDeviceMemoryClockHertzName,
			"Current GPU memory clock frequency in hertz",
			prometheus.GaugeValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.MemoryClockHertz },
		),
		makeSpec(
			MetricDeviceTemperatureCelsiusName,
			"Current GPU core temperature in degrees Celsius",
			prometheus.GaugeValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.TemperatureCelsius },
		),
		makeSpec(
			MetricDeviceMemoryTemperatureCelsiusName,
			"Current GPU memory temperature in degrees Celsius",
			prometheus.GaugeValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.MemoryTemperatureCelsius },
		),
		makeSpec(
			MetricDevicePowerUsageWattsName,
			"Current GPU power usage in watts",
			prometheus.GaugeValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.PowerUsageWatts },
		),
		makeSpec(
			MetricDeviceEnergyConsumptionJoulesTotalName,
			"Total GPU energy consumption in joules since driver load",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.EnergyConsumptionJoulesTotal },
		),

		// Table D: Interconnect throughput
		makeSpec(
			MetricDevicePcieTxBytesPerSecondName,
			"PCIe transmit throughput in bytes per second "+
				"(GPM slow-tier interval average on Hopper+ when GPM is enabled; 20ms NVML sample otherwise)",
			prometheus.GaugeValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.PcieTxBytesPerSecond },
		),
		makeSpec(
			MetricDevicePcieRxBytesPerSecondName,
			"PCIe receive throughput in bytes per second "+
				"(GPM slow-tier interval average on Hopper+ when GPM is enabled; 20ms NVML sample otherwise)",
			prometheus.GaugeValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.PcieRxBytesPerSecond },
		),
		makeSpec(
			MetricDeviceNvlinkTxBytesTotalName,
			"Total NVLink transmitted bytes across active links",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.NvlinkTxBytesTotal },
		),
		makeSpec(
			MetricDeviceNvlinkRxBytesTotalName,
			"Total NVLink received bytes across active links",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.NvlinkRxBytesTotal },
		),

		// Table E: Errors, violations & row remapper
		makeSpec(
			MetricDevicePcieReplayTotalName,
			"Total PCIe replay error count",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.PcieReplayTotal },
		),
		makeSpec(
			MetricDevicePowerViolationSecondsTotalName,
			"Cumulative duration in seconds that the GPU was throttled due to power policy",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.PowerViolationSecondsTotal },
		),
		makeSpec(
			MetricDeviceThermalViolationSecondsTotalName,
			"Cumulative duration in seconds that the GPU was throttled due to thermal policy",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.ThermalViolationSecondsTotal },
		),
		makeSpec(
			MetricDeviceSyncBoostViolationSecondsTotalName,
			"Cumulative duration in seconds that the GPU was throttled due to sync boost policy",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.SyncBoostViolationSecondsTotal },
		),
		makeSpec(
			MetricDeviceBoardLimitViolationSecondsTotalName,
			"Cumulative duration in seconds that the GPU was throttled due to board limit policy",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.BoardLimitViolationSecondsTotal },
		),
		makeSpec(
			MetricDeviceLowUtilViolationSecondsTotalName,
			"Cumulative duration in seconds that the GPU was throttled due to low utilization policy",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.LowUtilViolationSecondsTotal },
		),
		makeSpec(
			MetricDeviceReliabilityViolationSecondsTotalName,
			"Cumulative duration in seconds that the GPU was throttled due to reliability policy",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.ReliabilityViolationSecondsTotal },
		),
		makeSpec(
			MetricDeviceClockThrottleReasonsBitmaskName,
			"Current GPU clock throttle/event reasons bitmask",
			prometheus.GaugeValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.ClockThrottleReasonsBitmask },
		),
		makeSpec(
			MetricDeviceRowRemapCorrectableTotalName,
			"Total number of memory rows remapped due to correctable errors",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.RowRemapCorrectableTotal },
		),
		makeSpec(
			MetricDeviceRowRemapUncorrectableTotalName,
			"Total number of memory rows remapped due to uncorrectable errors",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.RowRemapUncorrectableTotal },
		),
		makeSpec(
			MetricDeviceRowRemapFailedName,
			"1 if GPU memory row remapping has failed, 0 otherwise",
			prometheus.GaugeValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.RowRemapFailed },
		),

		// Table F: Hopper+ GPM profiling counters
		makeSpec(
			MetricDeviceGrEngineActiveName,
			"Accumulated GPU graphics engine active utilization percent-seconds (NVML GPM, Hopper+)",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.GrEngineActivePercentSecondsTotal },
		),
		makeSpec(
			MetricDeviceTensorActiveName,
			"Accumulated GPU tensor core active utilization percent-seconds across all tensor pipes (NVML GPM, Hopper+)",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.TensorActivePercentSecondsTotal },
		),
		makeSpec(
			MetricDeviceDramActiveName,
			"Accumulated GPU DRAM bandwidth active utilization percent-seconds (NVML GPM, Hopper+)",
			prometheus.CounterValue,
			func(d *DeviceTelemetry) OptionalFloat64 { return d.DramActivePercentSecondsTotal },
		),
	}

	return &DeviceCollector{
		specs: specs,
		infoDesc: prometheus.NewDesc(
			MetricDeviceInfoName,
			"Static GPU device metadata with constant value 1",
			infoLabels,
			nil,
		),
		xidDesc: prometheus.NewDesc(
			MetricDeviceXidErrorsTotalName,
			"Exporter-local count of NVML XID critical error events observed since registration",
			xidLabels,
			nil,
		),
	}
}

// Update atomically publishes a new immutable DeviceSnapshot.
func (dc *DeviceCollector) Update(snapshot *DeviceSnapshot) {
	if dc == nil {
		return
	}
	dc.snapshot.Store(snapshot)
}

// MetricNames returns all metric family names registered by this collector.
func (dc *DeviceCollector) MetricNames() []string {
	names := make([]string, 0, len(dc.specs)+2)
	for _, spec := range dc.specs {
		names = append(names, spec.name)
	}
	names = append(names, MetricDeviceInfoName, MetricDeviceXidErrorsTotalName)
	return names
}

func (dc *DeviceCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, spec := range dc.specs {
		ch <- spec.desc
	}
	ch <- dc.infoDesc
	ch <- dc.xidDesc
}

func (dc *DeviceCollector) Collect(ch chan<- prometheus.Metric) {
	snap := dc.snapshot.Load()
	if snap == nil {
		return
	}
	for i := range snap.Devices {
		d := &snap.Devices[i]
		dc.collectDevice(ch, d)
	}
}

func (dc *DeviceCollector) collectDevice(ch chan<- prometheus.Metric, d *DeviceTelemetry) {
	for _, spec := range dc.specs {
		val := spec.extract(d)
		if !val.Valid {
			continue
		}
		emitConstMetric(ch, spec.desc, spec.valueType, val.Value, d.Node, d.GpuUuid, d.GpuModel)
	}

	if d.InfoPresent {
		emitConstMetric(
			ch,
			dc.infoDesc,
			prometheus.GaugeValue,
			1,
			d.Node,
			d.GpuUuid,
			d.GpuModel,
			d.Info.GpuIndex,
			d.Info.DriverVersion,
			d.Info.CudaDriverVersion,
			d.Info.PciBusId,
			d.Info.Serial,
			d.Info.Architecture,
			d.Info.MigEnabled,
		)
	}

	for _, xid := range d.XidErrors {
		emitXidMetric(ch, dc.xidDesc, xid, d.Node, d.GpuUuid, d.GpuModel)
	}
}

func emitConstMetric(
	ch chan<- prometheus.Metric,
	desc *prometheus.Desc,
	valueType prometheus.ValueType,
	val float64,
	labelValues ...string,
) {
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return
	}
	m, err := prometheus.NewConstMetric(desc, valueType, val, labelValues...)
	if err != nil {
		log.Printf("prometheus: create device const metric %v: %v", desc, err)
		return
	}
	ch <- m
}

func emitXidMetric(
	ch chan<- prometheus.Metric,
	desc *prometheus.Desc,
	xid XidErrorCount,
	node, gpuUuid, gpuModel string,
) {
	if math.IsNaN(xid.Count) || math.IsInf(xid.Count, 0) {
		return
	}
	var (
		m   prometheus.Metric
		err error
	)
	if !xid.CreatedTimestamp.IsZero() {
		m, err = prometheus.NewConstMetricWithCreatedTimestamp(
			desc,
			prometheus.CounterValue,
			xid.Count,
			xid.CreatedTimestamp,
			node,
			gpuUuid,
			gpuModel,
			xid.Xid,
		)
	} else {
		m, err = prometheus.NewConstMetric(
			desc,
			prometheus.CounterValue,
			xid.Count,
			node,
			gpuUuid,
			gpuModel,
			xid.Xid,
		)
	}
	if err != nil {
		log.Printf("prometheus: create XID metric: %v", err)
		return
	}
	ch <- m
}
