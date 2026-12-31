// SPDX-License-Identifier: Apache-2.0

package nvml

import (
	"bytes"
	"encoding/binary"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	nvmlapi "github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/densify-dev/gpu-process-exporter/pkg/config"
	"github.com/densify-dev/gpu-process-exporter/pkg/kube"
	"github.com/densify-dev/gpu-process-exporter/pkg/model"
	"github.com/densify-dev/gpu-process-exporter/pkg/process"
	gpuprom "github.com/densify-dev/gpu-process-exporter/pkg/prometheus"
	clientprom "github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"k8s.io/apimachinery/pkg/types"
)

const testDriverVersionNVML = "550.90.07"

func encodeUint64(v uint64) [8]byte {
	var b [8]byte
	binary.NativeEndian.PutUint64(b[:], v)
	return b
}

func encodeUint32(v uint32) [8]byte {
	var b [8]byte
	binary.NativeEndian.PutUint32(b[:4], v)
	return b
}

func encodeFloat64(v float64) [8]byte {
	return encodeUint64(math.Float64bits(v))
}

func stringToInt8Array32(s string) [32]int8 {
	var out [32]int8
	for i := 0; i < len(s) && i < len(out)-1; i++ {
		out[i] = int8(s[i])
	}
	return out
}

func gatherDeviceFamilies(t *testing.T, dc *gpuprom.DeviceCollector) map[string]*dto.MetricFamily {
	t.Helper()
	reg := clientprom.NewRegistry()
	reg.MustRegister(dc)
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}
	byName := make(map[string]*dto.MetricFamily, len(families))
	for _, f := range families {
		byName[f.GetName()] = f
	}
	return byName
}

func metricSingleValue(t *testing.T, families map[string]*dto.MetricFamily, name string) (float64, bool) {
	t.Helper()
	f, ok := families[name]
	if !ok || len(f.GetMetric()) == 0 {
		return 0, false
	}
	m := f.GetMetric()[0]
	if m.Gauge != nil {
		return m.GetGauge().GetValue(), true
	}
	if m.Counter != nil {
		return m.GetCounter().GetValue(), true
	}
	return 0, false
}

func newBaseMockDevice(uuid, modelName string) *nvmlmock.Device {
	return &nvmlmock.Device{
		GetUUIDFunc: func() (string, nvmlapi.Return) {
			return uuid, nvmlapi.SUCCESS
		},
		GetNameFunc: func() (string, nvmlapi.Return) {
			return modelName, nvmlapi.SUCCESS
		},
		GetAccountingModeFunc: func() (nvmlapi.EnableState, nvmlapi.Return) {
			return nvmlapi.FEATURE_DISABLED, nvmlapi.SUCCESS
		},
		GetPciInfoFunc: func() (nvmlapi.PciInfo, nvmlapi.Return) {
			return nvmlapi.PciInfo{BusId: stringToInt8Array32("00000000:00:1E.0")}, nvmlapi.SUCCESS
		},
		GetSerialFunc: func() (string, nvmlapi.Return) {
			return "SN-1234", nvmlapi.SUCCESS
		},
		GetArchitectureFunc: func() (nvmlapi.DeviceArchitecture, nvmlapi.Return) {
			return nvmlapi.DEVICE_ARCH_HOPPER, nvmlapi.SUCCESS
		},
		GetMigModeFunc: func() (int, int, nvmlapi.Return) {
			return nvmlapi.DEVICE_MIG_DISABLE, nvmlapi.DEVICE_MIG_DISABLE, nvmlapi.SUCCESS
		},
		GetMemoryInfo_v2Func: func() (nvmlapi.Memory_v2, nvmlapi.Return) {
			// Per nvml.h: Used (10 GiB) includes Reserved (1 GiB); Used + Free == Total (80 GiB).
			return nvmlapi.Memory_v2{
				Total:    80 * 1024 * model.MiB,
				Used:     10 * 1024 * model.MiB,
				Free:     70 * 1024 * model.MiB,
				Reserved: 1 * 1024 * model.MiB,
			}, nvmlapi.SUCCESS
		},
		GetMemoryInfoFunc: func() (nvmlapi.Memory, nvmlapi.Return) {
			return nvmlapi.Memory{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetClockInfoFunc: func(ct nvmlapi.ClockType) (uint32, nvmlapi.Return) {
			if ct == nvmlapi.CLOCK_SM {
				return 1800, nvmlapi.SUCCESS
			}
			return 2600, nvmlapi.SUCCESS
		},
		GetCurrentClocksEventReasonsFunc: func() (uint64, nvmlapi.Return) {
			return 4, nvmlapi.SUCCESS
		},
		GetCurrentClocksThrottleReasonsFunc: func() (uint64, nvmlapi.Return) {
			return 0, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetPcieThroughputFunc: func(c nvmlapi.PcieUtilCounter) (uint32, nvmlapi.Return) {
			if c == nvmlapi.PCIE_UTIL_TX_BYTES {
				return 500, nvmlapi.SUCCESS // 500 KB/s -> 500,000 B/s
			}
			return 750, nvmlapi.SUCCESS // 750 KB/s -> 750,000 B/s
		},
		GetNvLinkStateFunc: func(link int) (nvmlapi.EnableState, nvmlapi.Return) {
			if link < 2 {
				return nvmlapi.FEATURE_ENABLED, nvmlapi.SUCCESS
			}
			return nvmlapi.FEATURE_DISABLED, nvmlapi.ERROR_INVALID_ARGUMENT
		},
		GetFieldValuesFunc: func(values []nvmlapi.FieldValue) nvmlapi.Return {
			for i := range values {
				values[i].NvmlReturn = uint32(nvmlapi.ERROR_NOT_SUPPORTED)
				switch values[i].FieldId {
				case nvmlapi.FI_DEV_GPU_TEMP:
					values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
					values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_DOUBLE)
					values[i].Value = encodeFloat64(62.5)
				case nvmlapi.FI_DEV_MEMORY_TEMP:
					values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
					values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_INT)
					values[i].Value = encodeUint32(70)
				case nvmlapi.FI_DEV_POWER_AVERAGE:
					values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
					values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_INT)
					values[i].Value = encodeUint32(250500) // mW -> 250.5 W
				case nvmlapi.FI_DEV_TOTAL_ENERGY_CONSUMPTION:
					values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
					values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_LONG_LONG)
					values[i].Value = encodeUint64(123456000) // mJ -> 123456 J
				case nvmlapi.FI_DEV_PCIE_REPLAY_COUNTER:
					values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
					values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_INT)
					values[i].Value = encodeUint32(7)
				case nvmlapi.FI_DEV_PERF_POLICY_POWER:
					values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
					values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_LONG_LONG)
					values[i].Value = encodeUint64(2_500_000_000) // ns -> 2.5 s
				case nvmlapi.FI_DEV_PERF_POLICY_THERMAL:
					values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
					values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_LONG_LONG)
					values[i].Value = encodeUint64(1_000_000_000) // ns -> 1.0 s
				case nvmlapi.FI_DEV_REMAPPED_COR:
					values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
					values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_INT)
					values[i].Value = encodeUint32(2)
				case nvmlapi.FI_DEV_REMAPPED_UNC:
					values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
					values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_INT)
					values[i].Value = encodeUint32(0)
				case nvmlapi.FI_DEV_REMAPPED_FAILURE:
					values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
					values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_INT)
					values[i].Value = encodeUint32(0)
				case nvmlapi.FI_DEV_NVLINK_THROUGHPUT_DATA_TX:
					values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
					values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_LONG_LONG)
					values[i].Value = encodeUint64(100) // KiB -> 102400 B
				case nvmlapi.FI_DEV_NVLINK_THROUGHPUT_DATA_RX:
					values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
					values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_LONG_LONG)
					values[i].Value = encodeUint64(200) // KiB -> 204800 B
				}
			}
			return nvmlapi.SUCCESS
		},
		GetViolationStatusFunc: func(nvmlapi.PerfPolicyType) (nvmlapi.ViolationTime, nvmlapi.Return) {
			return nvmlapi.ViolationTime{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetSamplesFunc: func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_FOUND
		},
		GetUtilizationRatesFunc: func() (nvmlapi.Utilization, nvmlapi.Return) {
			return nvmlapi.Utilization{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetEncoderUtilizationFunc: func() (uint32, uint32, nvmlapi.Return) {
			return 0, 0, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetDecoderUtilizationFunc: func() (uint32, uint32, nvmlapi.Return) {
			return 0, 0, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.SUCCESS
		},
		GetGraphicsRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.SUCCESS
		},
		GetMPSComputeRunningProcessesFunc: func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetRunningProcessDetailListFunc: func() (nvmlapi.ProcessDetailList, nvmlapi.Return) {
			return nvmlapi.ProcessDetailList{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
		GetProcessUtilizationFunc: func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
			return nil, nvmlapi.ERROR_NOT_FOUND
		},
		GetProcessesUtilizationInfoFunc: func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
			return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_SUPPORTED
		},
	}
}

func newDeviceTestCollector(cfg *config.Config) (*MetricsCollector, *gpuprom.GpuMetricsProvider) {
	store := &kube.Store{}
	setUnexportedField(store, "mapper", process.NewMapper(cfg))
	setUnexportedField(store, "gpuContainers", map[types.UID]map[string]*model.GpuContainer{})
	gmp := newTestGpuMetricsProvider()
	mc := NewMetricsCollector(store, cfg, gmp)
	mc.systemDriverVersionFn = func() (string, nvmlapi.Return) { return testDriverVersionNVML, nvmlapi.SUCCESS }
	mc.systemCudaDriverVersionFn = func() (int, nvmlapi.Return) { return 12040, nvmlapi.SUCCESS }
	mc.getTemperatureVFn = func(nvmlapi.Device) (nvmlapi.Temperature, nvmlapi.Return) {
		return nvmlapi.Temperature{}, nvmlapi.ERROR_NOT_SUPPORTED
	}
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) {
		return nil, nvmlapi.ERROR_NOT_SUPPORTED
	}
	return mc, gmp
}

func TestCollectDeviceMetricsFullAndMemoryV2Semantics(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
	}
	dev := newBaseMockDevice("GPU-1", "NVIDIA H100 80GB HBM3")

	tick := 0
	dev.GetSamplesFunc = func(st nvmlapi.SamplingType, _ uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		if st == nvmlapi.ENC_UTILIZATION_SAMPLES || st == nvmlapi.DEC_UTILIZATION_SAMPLES {
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_FOUND
		}
		switch tick {
		case 0:
			// Prime cursor at 1_000_000us with 200ms cadence.
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, []nvmlapi.Sample{
				{TimeStamp: 800_000, SampleValue: encodeUint32(40)},
				{TimeStamp: 1_000_000, SampleValue: encodeUint32(50)},
			}, nvmlapi.SUCCESS
		case 1:
			// Two samples at 1.2s and 1.4s -> 0.2s * 50 + 0.2s * 75 = 25 percent-seconds.
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, []nvmlapi.Sample{
				{TimeStamp: 1_200_000, SampleValue: encodeUint32(50)},
				{TimeStamp: 1_400_000, SampleValue: encodeUint32(75)},
			}, nvmlapi.SUCCESS
		default:
			// Idle window (0% / NOT_FOUND): counter must stay visible at 25.
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_FOUND
		}
	}

	mc, gmp := newDeviceTestCollector(cfg)
	runCollect := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
		tick++
	}

	runCollect()
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)

	want := map[string]float64{
		gpuprom.MetricDeviceMemoryTotalBytesName:             80 * 1024 * model.MiB,
		gpuprom.MetricDeviceMemoryUsedBytesName:              10 * 1024 * model.MiB,
		gpuprom.MetricDeviceMemoryFreeBytesName:              70 * 1024 * model.MiB,
		gpuprom.MetricDeviceMemoryReservedBytesName:          1 * 1024 * model.MiB,
		gpuprom.MetricDeviceSmUtilName:                       0,
		gpuprom.MetricDeviceMemoryUtilName:                   0,
		gpuprom.MetricDeviceSmClockHertzName:                 1800 * 1e6,
		gpuprom.MetricDeviceMemoryClockHertzName:             2600 * 1e6,
		gpuprom.MetricDeviceTemperatureCelsiusName:           62.5,
		gpuprom.MetricDeviceMemoryTemperatureCelsiusName:     70,
		gpuprom.MetricDevicePowerUsageWattsName:              250.5,
		gpuprom.MetricDeviceEnergyConsumptionJoulesTotalName: 123456,
		gpuprom.MetricDevicePcieTxBytesPerSecondName:         500000,
		gpuprom.MetricDevicePcieRxBytesPerSecondName:         750000,
		gpuprom.MetricDeviceNvlinkTxBytesTotalName:           100 * 1024,
		gpuprom.MetricDeviceNvlinkRxBytesTotalName:           200 * 1024,
		gpuprom.MetricDevicePcieReplayTotalName:              7,
		gpuprom.MetricDevicePowerViolationSecondsTotalName:   2.5,
		gpuprom.MetricDeviceThermalViolationSecondsTotalName: 1.0,
		gpuprom.MetricDeviceClockThrottleReasonsBitmaskName:  4,
		gpuprom.MetricDeviceRowRemapCorrectableTotalName:     2,
		gpuprom.MetricDeviceRowRemapUncorrectableTotalName:   0,
		gpuprom.MetricDeviceRowRemapFailedName:               0,
		gpuprom.MetricDeviceInfoName:                         1,
	}
	for name, expected := range want {
		got, ok := metricSingleValue(t, families, name)
		if !ok {
			t.Fatalf("missing metric %s", name)
		}
		if got != expected {
			t.Fatalf("%s = %v, want %v", name, got, expected)
		}
	}
	// Media util counters obey REPORT_ZERO_MEDIA_UTILIZATION=false before any positive sample.
	if _, ok := families[gpuprom.MetricDeviceEncUtilName]; ok {
		t.Fatalf("%s should be omitted while 0 and REPORT_ZERO_MEDIA_UTILIZATION=false", gpuprom.MetricDeviceEncUtilName)
	}

	// Verify kubex_gpu_device_info labels.
	infoLabels := make(map[string]string)
	for _, lp := range families[gpuprom.MetricDeviceInfoName].GetMetric()[0].GetLabel() {
		infoLabels[lp.GetName()] = lp.GetValue()
	}
	if infoLabels[gpuprom.LabelDriverVersion] != testDriverVersionNVML ||
		infoLabels[gpuprom.LabelCudaDriverVersion] != "12.4" ||
		infoLabels[gpuprom.LabelArchitecture] != "hopper" ||
		infoLabels[gpuprom.LabelMigEnabled] != "false" ||
		infoLabels[gpuprom.LabelPciBusId] != "00000000:00:1E.0" ||
		infoLabels[gpuprom.LabelSerial] != "SN-1234" ||
		infoLabels[gpuprom.LabelGpuIndex] != "0" {
		t.Fatalf("unexpected device_info labels: %+v", infoLabels)
	}

	// Tick 1: integrate 25 percent-seconds.
	runCollect()
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got != 25 {
		t.Fatalf("tick 1 SM util = %v (ok=%v), want 25", got, ok)
	}

	// Tick 2: idle period keeps SM util counter visible at 25.
	runCollect()
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got != 25 {
		t.Fatalf("idle SM util = %v (ok=%v), want 25", got, ok)
	}
}

func TestFieldBatchSelfPruningAndFallbacks(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: time.Second,
		CollectDeviceMetrics:      true,
	}
	dev := newBaseMockDevice("GPU-OLD", "NVIDIA Tesla T4")
	dev.GetMemoryInfo_v2Func = func() (nvmlapi.Memory_v2, nvmlapi.Return) {
		return nvmlapi.Memory_v2{}, nvmlapi.ERROR_NOT_SUPPORTED
	}
	dev.GetMemoryInfoFunc = func() (nvmlapi.Memory, nvmlapi.Return) {
		return nvmlapi.Memory{
			Total: 16 * 1024 * model.MiB,
			Used:  4 * 1024 * model.MiB,
			Free:  12 * 1024 * model.MiB,
		}, nvmlapi.SUCCESS
	}
	dev.GetTemperatureFunc = func(nvmlapi.TemperatureSensors) (uint32, nvmlapi.Return) {
		return 54, nvmlapi.SUCCESS
	}
	dev.GetPowerUsageFunc = func() (uint32, nvmlapi.Return) {
		return 65000, nvmlapi.SUCCESS
	}
	dev.GetTotalEnergyConsumptionFunc = func() (uint64, nvmlapi.Return) {
		return 99000, nvmlapi.SUCCESS
	}
	dev.GetCurrentClocksEventReasonsFunc = func() (uint64, nvmlapi.Return) {
		return 0, nvmlapi.ERROR_NOT_SUPPORTED
	}
	dev.GetCurrentClocksThrottleReasonsFunc = func() (uint64, nvmlapi.Return) {
		return 8, nvmlapi.SUCCESS
	}
	dev.GetNvLinkStateFunc = func(int) (nvmlapi.EnableState, nvmlapi.Return) {
		return nvmlapi.FEATURE_DISABLED, nvmlapi.ERROR_NOT_SUPPORTED
	}

	var batchSizes []int
	dev.GetFieldValuesFunc = func(values []nvmlapi.FieldValue) nvmlapi.Return {
		// Record batch sizes after the 2-element NVLink probe.
		if len(values) != 2 || values[0].FieldId != nvmlapi.FI_DEV_NVLINK_THROUGHPUT_DATA_TX {
			batchSizes = append(batchSizes, len(values))
		}
		for i := range values {
			if values[i].FieldId == nvmlapi.FI_DEV_PCIE_REPLAY_COUNTER {
				values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
				values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_INT)
				values[i].Value = encodeUint32(3)
			} else {
				values[i].NvmlReturn = uint32(nvmlapi.ERROR_NOT_SUPPORTED)
			}
		}
		return nvmlapi.SUCCESS
	}

	mc, gmp := newDeviceTestCollector(cfg)
	for i := 0; i < 2; i++ {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
	}

	if len(batchSizes) != 2 || batchSizes[0] <= batchSizes[1] || batchSizes[1] != 1 {
		t.Fatalf("expected unsupported fields to be pruned down to 1 supported field, got batchSizes=%v", batchSizes)
	}
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if _, ok := families[gpuprom.MetricDeviceMemoryReservedBytesName]; ok {
		t.Fatalf("memory_reserved_bytes should be omitted when only Memory v1 is supported")
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceTemperatureCelsiusName); !ok || got != 54 {
		t.Fatalf("legacy temp fallback = %v (ok=%v), want 54", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDevicePowerUsageWattsName); !ok || got != 65 {
		t.Fatalf("legacy power fallback = %v (ok=%v), want 65", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceEnergyConsumptionJoulesTotalName); !ok || got != 99 {
		t.Fatalf("legacy energy fallback = %v (ok=%v), want 99", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceClockThrottleReasonsBitmaskName); !ok || got != 8 {
		t.Fatalf("legacy throttle fallback = %v (ok=%v), want 8", got, ok)
	}
}

func TestNvlinkPerLinkCompleteSumAndIncompleteLaneGuard(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: time.Second,
		CollectDeviceMetrics:      true,
	}
	dev := newBaseMockDevice("GPU-BW", "NVIDIA B200")
	dev.GetNvLinkStateFunc = func(link int) (nvmlapi.EnableState, nvmlapi.Return) {
		if link < 2 {
			return nvmlapi.FEATURE_ENABLED, nvmlapi.SUCCESS
		}
		return nvmlapi.FEATURE_DISABLED, nvmlapi.ERROR_INVALID_ARGUMENT
	}

	failLink1Tx := false
	dev.GetFieldValuesFunc = func(values []nvmlapi.FieldValue) nvmlapi.Return {
		for i := range values {
			values[i].NvmlReturn = uint32(nvmlapi.ERROR_NOT_SUPPORTED)
			switch values[i].FieldId {
			case nvmlapi.FI_DEV_NVLINK_COUNT_XMIT_BYTES:
				if failLink1Tx && values[i].ScopeId == 1 {
					values[i].NvmlReturn = uint32(nvmlapi.ERROR_UNKNOWN)
					continue
				}
				values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
				values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_LONG_LONG)
				values[i].Value = encodeUint64(1000 * uint64(values[i].ScopeId+1))
			case nvmlapi.FI_DEV_NVLINK_COUNT_RCV_BYTES:
				values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
				values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_LONG_LONG)
				values[i].Value = encodeUint64(2000 * uint64(values[i].ScopeId+1))
			}
		}
		return nvmlapi.SUCCESS
	}
	dev.GetTemperatureFunc = func(nvmlapi.TemperatureSensors) (uint32, nvmlapi.Return) {
		return 0, nvmlapi.ERROR_NOT_SUPPORTED
	}
	dev.GetPowerUsageFunc = func() (uint32, nvmlapi.Return) { return 0, nvmlapi.ERROR_NOT_SUPPORTED }
	dev.GetTotalEnergyConsumptionFunc = func() (uint64, nvmlapi.Return) { return 0, nvmlapi.ERROR_NOT_SUPPORTED }

	mc, gmp := newDeviceTestCollector(cfg)
	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
	}

	// Both active links succeed: TX = 1000 + 2000 = 3000, RX = 2000 + 4000 = 6000.
	run()
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceNvlinkTxBytesTotalName); !ok || got != 3000 {
		t.Fatalf("nvlink TX sum = %v (ok=%v), want 3000", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceNvlinkRxBytesTotalName); !ok || got != 6000 {
		t.Fatalf("nvlink RX sum = %v (ok=%v), want 6000", got, ok)
	}

	// One active link TX fails transiently: TX aggregate must be omitted (not 1000!).
	failLink1Tx = true
	run()
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if _, ok := metricSingleValue(t, families, gpuprom.MetricDeviceNvlinkTxBytesTotalName); ok {
		t.Fatalf("incomplete nvlink TX sum must be omitted")
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceNvlinkRxBytesTotalName); !ok || got != 6000 {
		t.Fatalf("complete nvlink RX sum = %v (ok=%v), want 6000", got, ok)
	}
}

func TestRestrictedMigUnknownCapacityAndRecovery(t *testing.T) {
	for _, collectDeviceMetrics := range []bool{true, false} {
		name := "device_metrics_enabled"
		if !collectDeviceMetrics {
			name = "device_metrics_disabled_autotuner_compat"
		}
		t.Run(name, func(t *testing.T) {
			const (
				podUID      = "abcdef01-2345-6789-abcd-ef0123456789"
				containerID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
				uuid        = "GPU-MIG-1"
			)
			cfg := &config.Config{
				NodeName:                  testNodeNameNVML,
				HostProcMountPoint:        t.TempDir(),
				DriverPollInterval:        time.Second,
				DeviceMetricsPollInterval: time.Second,
				CollectDeviceMetrics:      collectDeviceMetrics,
			}
			procDir := filepath.Join(cfg.HostProcMountPoint, "42")
			if err := os.Mkdir(procDir, 0o700); err != nil {
				t.Fatal(err)
			}
			cgroup := "0::/kubepods.slice/pod" + podUID + ".slice/cri-containerd-" + containerID + ".scope\n"
			if err := os.WriteFile(filepath.Join(procDir, "cgroup"), []byte(cgroup), 0o600); err != nil {
				t.Fatal(err)
			}

			memAvailable := false
			dev := newBaseMockDevice(uuid, "NVIDIA H100 80GB HBM3")
			dev.GetMigModeFunc = func() (int, int, nvmlapi.Return) {
				return nvmlapi.DEVICE_MIG_ENABLE, nvmlapi.DEVICE_MIG_ENABLE, nvmlapi.SUCCESS
			}
			dev.GetMemoryInfo_v2Func = func() (nvmlapi.Memory_v2, nvmlapi.Return) {
				if !memAvailable {
					return nvmlapi.Memory_v2{}, nvmlapi.ERROR_NO_PERMISSION
				}
				return nvmlapi.Memory_v2{
					Total: 80 * 1024 * model.MiB,
					Used:  8 * 1024 * model.MiB,
					Free:  72 * 1024 * model.MiB,
				}, nvmlapi.SUCCESS
			}
			dev.GetMemoryInfoFunc = func() (nvmlapi.Memory, nvmlapi.Return) {
				return nvmlapi.Memory{}, nvmlapi.ERROR_NO_PERMISSION
			}
			dev.GetComputeRunningProcessesFunc = func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
				return []nvmlapi.ProcessInfo{{Pid: 42, UsedGpuMemory: 512 * model.MiB}}, nvmlapi.SUCCESS
			}

			req := int64(1)
			lim := int64(1)
			store := &kube.Store{}
			setUnexportedField(store, "mapper", process.NewMapper(cfg))
			key := &model.GpuContainerKey{PodUid: podUID, ContainerId: containerID}
			setUnexportedField(store, "gpuContainers", map[types.UID]map[string]*model.GpuContainer{
				podUID: {containerID: {
					GpuContainerKey: key,
					NodeName:        cfg.NodeName,
					GpuRequest:      &req,
					GpuLimit:        &lim,
					DeviceLabels:    make(map[string]*model.DeviceModelFingerprint),
				}},
			})
			gmp := newTestGpuMetricsProvider()
			mc := NewMetricsCollector(store, cfg, gmp)
			mc.systemDriverVersionFn = func() (string, nvmlapi.Return) { return testDriverVersionNVML, nvmlapi.SUCCESS }
			mc.systemCudaDriverVersionFn = func() (int, nvmlapi.Return) { return 12040, nvmlapi.SUCCESS }
			mc.getTemperatureVFn = func(nvmlapi.Device) (nvmlapi.Temperature, nvmlapi.Return) {
				return nvmlapi.Temperature{}, nvmlapi.ERROR_NOT_SUPPORTED
			}
			mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) {
				return nil, nvmlapi.ERROR_NOT_SUPPORTED
			}

			run := func() {
				mc.collect(
					func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
					func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
				)
			}

			// Phase 1: restricted memory -> GPU still registered, capacity & footprint omitted, raw bytes & requests kept.
			run()
			families := gatherDeviceFamilies(t, gmp.DeviceCollector)
			if _, ok := families[gpuprom.MetricDeviceMemoryTotalBytesName]; ok {
				t.Fatalf("device memory total should be omitted while unknown")
			}
			if collectDeviceMetrics {
				if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceTemperatureCelsiusName); !ok || got != 62.5 {
					t.Fatalf("physical health temp while MIG restricted = %v (ok=%v), want 62.5", got, ok)
				}
			} else if len(families) != 0 {
				t.Fatalf("expected 0 device families when COLLECT_DEVICE_METRICS=false and TotalMemory==0, got %d", len(families))
			}

			if got := gatherGaugeValues(t, gmp.Requests); len(got) != 1 || got[0] != 1 {
				t.Fatalf("K8sResource Requests with unknown capacity = %v, want [1]", got)
			}
			if got := gatherGaugeValues(t, gmp.MemoryBytes); len(got) != 1 || got[0] != 512*model.MiB {
				t.Fatalf("raw MemoryBytes with unknown capacity = %v, want [%d]", got, 512*model.MiB)
			}
			if got := gatherGaugeValues(t, gmp.MemoryTotalBytes); len(got) != 0 {
				t.Fatalf("MemoryTotalBytes with unknown capacity = %v, want empty", got)
			}
			if got := gatherGaugeValues(t, gmp.MemoryFootprint); len(got) != 0 {
				t.Fatalf("MemoryFootprint with unknown capacity = %v, want empty", got)
			}

			// Phase 2: capacity recovers -> device capacity, container total, and footprint all appear.
			memAvailable = true
			run()
			families = gatherDeviceFamilies(t, gmp.DeviceCollector)
			if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceMemoryTotalBytesName); !ok ||
				got != 80*1024*model.MiB {
				t.Fatalf("recovered device memory total = %v (ok=%v), want %d", got, ok, 80*1024*model.MiB)
			}
			if !collectDeviceMetrics {
				if _, ok := families[gpuprom.MetricDeviceTemperatureCelsiusName]; ok {
					t.Fatalf("extra device metrics should stay disabled when COLLECT_DEVICE_METRICS=false")
				}
			}
			if got := gatherGaugeValues(t, gmp.MemoryTotalBytes); len(got) != 1 || got[0] != 80*1024*model.MiB {
				t.Fatalf("recovered container MemoryTotalBytes = %v", got)
			}
			if got := gatherGaugeValues(t, gmp.MemoryFootprint); len(got) != 1 || math.IsNaN(got[0]) || got[0] <= 0 {
				t.Fatalf("recovered container MemoryFootprint = %v", got)
			}
		})
	}
}

func TestStaggeredSlowTierPollingEightGPUs(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
	}
	const numGPUs = 8
	clockCallsPerTick := make([]int, 0, 6)
	currentTickClockCalls := 0
	devices := make([]*nvmlmock.Device, numGPUs)
	for i := 0; i < numGPUs; i++ {
		dev := newBaseMockDevice("GPU-"+strconv.Itoa(i), "NVIDIA H100")
		dev.GetClockInfoFunc = func(ct nvmlapi.ClockType) (uint32, nvmlapi.Return) {
			if ct == nvmlapi.CLOCK_SM {
				currentTickClockCalls++
			}
			return 1800, nvmlapi.SUCCESS
		}
		devices[i] = dev
	}

	mc, _ := newDeviceTestCollector(cfg)
	for tick := 0; tick < 6; tick++ {
		currentTickClockCalls = 0
		mc.collect(
			func() (int, nvmlapi.Return) { return numGPUs, nvmlapi.SUCCESS },
			func(i int) (nvmlapi.Device, nvmlapi.Return) { return devices[i], nvmlapi.SUCCESS },
		)
		clockCallsPerTick = append(clockCallsPerTick, currentTickClockCalls)
	}

	// Tick 0 primes all 8 GPUs; ticks 1..5 stagger 8 GPUs across 5 slots (at most 2 GPUs per tick).
	if clockCallsPerTick[0] != numGPUs {
		t.Fatalf("tick 0 priming slow-tier count = %d, want %d", clockCallsPerTick[0], numGPUs)
	}
	sumPostPrime := 0
	for tick := 1; tick <= 5; tick++ {
		if clockCallsPerTick[tick] > 2 {
			t.Fatalf("tick %d ran %d GPUs in slow tier, want <= 2 (all=%v)", tick, clockCallsPerTick[tick], clockCallsPerTick)
		}
		sumPostPrime += clockCallsPerTick[tick]
	}
	if sumPostPrime != numGPUs {
		t.Fatalf(
			"total slow-tier GPU polls over 5 staggered ticks = %d, want %d (all=%v)",
			sumPostPrime,
			numGPUs,
			clockCallsPerTick,
		)
	}
}

func TestFailedGaugeReadOmitsInsteadOfStaleOrZero(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: time.Second,
		CollectDeviceMetrics:      true,
	}
	smClockOK := true
	dev := newBaseMockDevice("GPU-1", "NVIDIA H100")
	dev.GetClockInfoFunc = func(ct nvmlapi.ClockType) (uint32, nvmlapi.Return) {
		if ct == nvmlapi.CLOCK_SM && !smClockOK {
			return 0, nvmlapi.ERROR_UNKNOWN
		}
		return 1500, nvmlapi.SUCCESS
	}

	mc, gmp := newDeviceTestCollector(cfg)
	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
	}

	run()
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmClockHertzName); !ok || got != 1500*1e6 {
		t.Fatalf("initial SM clock = %v (ok=%v), want %v", got, ok, 1500*1e6)
	}

	// Next poll fails transiently: SM clock gauge must be omitted rather than stale or 0.
	smClockOK = false
	run()
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if _, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmClockHertzName); ok {
		t.Fatalf("failed SM clock gauge should have been omitted")
	}
}

func TestCapabilityInvalidationOnMigModeChange(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: time.Second,
		CollectDeviceMetrics:      true,
	}
	migMode := nvmlapi.DEVICE_MIG_DISABLE
	dev := newBaseMockDevice("GPU-1", "NVIDIA H100")
	dev.GetMigModeFunc = func() (int, int, nvmlapi.Return) {
		return migMode, migMode, nvmlapi.SUCCESS
	}

	mc, gmp := newDeviceTestCollector(cfg)
	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
	}

	run()
	initialState := mc.deviceStates["GPU-1"]
	if initialState == nil || initialState.info.MigEnabled {
		t.Fatalf("initial MigEnabled = true, want false")
	}

	// Enable MIG: state must be invalidated and rediscovered with mig_enabled="true".
	migMode = nvmlapi.DEVICE_MIG_ENABLE
	run()
	newState := mc.deviceStates["GPU-1"]
	if newState == nil || newState == initialState || !newState.info.MigEnabled {
		t.Fatalf("expected state invalidation and rediscovery on MIG mode change")
	}
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	var gotMig string
	for _, lp := range families[gpuprom.MetricDeviceInfoName].GetMetric()[0].GetLabel() {
		if lp.GetName() == gpuprom.LabelMigEnabled {
			gotMig = lp.GetValue()
		}
	}
	if gotMig != "true" {
		t.Fatalf("device_info mig_enabled = %q, want %q", gotMig, "true")
	}
}

func TestDeviceSampleJitterNoUndercountAndAllSentinelOmission(t *testing.T) {
	cfg := &config.Config{
		NodeName:                   testNodeNameNVML,
		HostProcMountPoint:         t.TempDir(),
		DriverPollInterval:         time.Second,
		DeviceMetricsPollInterval:  5 * time.Second,
		CollectDeviceMetrics:       true,
		ReportZeroMediaUtilization: false,
	}
	dev := newBaseMockDevice("GPU-JITTER", "NVIDIA H100")

	tick := 0
	dev.GetSamplesFunc = func(st nvmlapi.SamplingType, _ uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		if st == nvmlapi.ENC_UTILIZATION_SAMPLES || st == nvmlapi.DEC_UTILIZATION_SAMPLES {
			// Return non-empty batch of all NVML_VALUE_NOT_AVAILABLE sentinels (MaxUint32).
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, []nvmlapi.Sample{
				{TimeStamp: 1_000_000, SampleValue: encodeUint32(math.MaxUint32)},
				{TimeStamp: 2_000_000, SampleValue: encodeUint32(math.MaxUint32)},
			}, nvmlapi.SUCCESS
		}
		switch tick {
		case 0:
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, []nvmlapi.Sample{
				{TimeStamp: 800_000, SampleValue: encodeUint32(100)},
				{TimeStamp: 1_000_000, SampleValue: encodeUint32(100)},
			}, nvmlapi.SUCCESS
		case 1:
			// Non-uniform jitter deltas: [180ms, 170ms, 330ms, 320ms] = 1.000s at 100% -> MUST equal 100.0!
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, []nvmlapi.Sample{
				{TimeStamp: 1_180_000, SampleValue: encodeUint32(100)},
				{TimeStamp: 1_350_000, SampleValue: encodeUint32(100)},
				{TimeStamp: 1_680_000, SampleValue: encodeUint32(100)},
				{TimeStamp: 2_000_000, SampleValue: encodeUint32(100)},
			}, nvmlapi.SUCCESS
		case 2:
			// 5ms P-state flush followed by 200ms ticks across 1.000s at 100% -> MUST equal +100.0 (total 200.0)!
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, []nvmlapi.Sample{
				{TimeStamp: 2_005_000, SampleValue: encodeUint32(100)},
				{TimeStamp: 2_205_000, SampleValue: encodeUint32(100)},
				{TimeStamp: 2_405_000, SampleValue: encodeUint32(100)},
				{TimeStamp: 2_605_000, SampleValue: encodeUint32(100)},
				{TimeStamp: 2_805_000, SampleValue: encodeUint32(100)},
				{TimeStamp: 3_000_000, SampleValue: encodeUint32(100)},
			}, nvmlapi.SUCCESS
		default:
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_FOUND
		}
	}

	mc, gmp := newDeviceTestCollector(cfg)
	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
		tick++
	}

	run() // prime at 1.0s
	run() // jittered 1.0s window -> 100.0
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || math.Abs(got-100.0) > 1e-6 {
		t.Fatalf("SM util under [180,170,330,320]ms jitter = %v (ok=%v), want 100.0", got, ok)
	}
	if _, ok := families[gpuprom.MetricDeviceEncUtilName]; ok {
		t.Fatal("all-MaxUint32 sentinel batch must not emit synthetic 0 ENC utilization series")
	}

	run() // 5ms P-state flush + 200ms ticks -> 200.0 total
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || math.Abs(got-200.0) > 1e-6 {
		t.Fatalf("SM util after 5ms flush delta = %v (ok=%v), want 200.0", got, ok)
	}
}

func TestLegacyDeviceUtilizationFallbacksDecodeValueAndArchNames(t *testing.T) {
	cfg := &config.Config{
		NodeName:                   testNodeNameNVML,
		HostProcMountPoint:         t.TempDir(),
		DriverPollInterval:         time.Second,
		DeviceMetricsPollInterval:  5 * time.Second,
		CollectDeviceMetrics:       true,
		ReportZeroMediaUtilization: false,
	}
	dev := newBaseMockDevice("GPU-LEGACY", "NVIDIA Tesla P100")
	dev.GetSamplesFunc = func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_SUPPORTED
	}
	dev.GetUtilizationRatesFunc = func() (nvmlapi.Utilization, nvmlapi.Return) {
		return nvmlapi.Utilization{Gpu: 75, Memory: 35}, nvmlapi.SUCCESS
	}
	dev.GetEncoderUtilizationFunc = func() (uint32, uint32, nvmlapi.Return) {
		return 20, 166000, nvmlapi.SUCCESS
	}
	dev.GetDecoderUtilizationFunc = func() (uint32, uint32, nvmlapi.Return) {
		return 0, 166000, nvmlapi.ERROR_NOT_SUPPORTED
	}

	mc, gmp := newDeviceTestCollector(cfg)
	mc.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
	)
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got != 75 {
		t.Fatalf("legacy SM util fallback = %v (ok=%v), want 75", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceMemoryUtilName); !ok || got != 35 {
		t.Fatalf("legacy Mem util fallback = %v (ok=%v), want 35", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceEncUtilName); !ok || got != 20 {
		t.Fatalf("legacy Enc util fallback = %v (ok=%v), want 20", got, ok)
	}
	if _, ok := families[gpuprom.MetricDeviceDecUtilName]; ok {
		t.Fatal("unsupported Dec util fallback must be omitted")
	}

	// Verify decodeNVMLValue across all NVML value types + NaN/Inf rejection.
	if _, ok := decodeNVMLValue(nvmlapi.VALUE_TYPE_DOUBLE, encodeFloat64(math.NaN())); ok {
		t.Fatal("decodeNVMLValue accepted NaN")
	}
	if _, ok := decodeNVMLValue(nvmlapi.VALUE_TYPE_DOUBLE, encodeFloat64(math.Inf(1))); ok {
		t.Fatal("decodeNVMLValue accepted +Inf")
	}
	if v, ok := decodeNVMLValue(nvmlapi.VALUE_TYPE_UNSIGNED_LONG, encodeUint64(42)); !ok || v != 42 {
		t.Fatalf("UNSIGNED_LONG = (%v, %v), want (42, true)", v, ok)
	}
	var negI64 [8]byte
	negVal := int64(-123)
	binary.NativeEndian.PutUint64(negI64[:], uint64(negVal))
	if v, ok := decodeNVMLValue(nvmlapi.VALUE_TYPE_SIGNED_LONG_LONG, negI64); !ok || v != -123 {
		t.Fatalf("SIGNED_LONG_LONG = (%v, %v), want (-123, true)", v, ok)
	}
	var negI32 [8]byte
	neg32 := int32(-7)
	binary.NativeEndian.PutUint32(negI32[:4], uint32(neg32))
	if v, ok := decodeNVMLValue(nvmlapi.VALUE_TYPE_SIGNED_INT, negI32); !ok || v != -7 {
		t.Fatalf("SIGNED_INT = (%v, %v), want (-7, true)", v, ok)
	}
	var u16 [8]byte
	binary.NativeEndian.PutUint16(u16[:2], 512)
	if v, ok := decodeNVMLValue(nvmlapi.VALUE_TYPE_UNSIGNED_SHORT, u16); !ok || v != 512 {
		t.Fatalf("UNSIGNED_SHORT = (%v, %v), want (512, true)", v, ok)
	}
	if _, ok := decodeNVMLValue(nvmlapi.ValueType(999), u16); ok {
		t.Fatal("unknown ValueType should return ok=false")
	}

	// Verify all architectureName mappings.
	archCases := map[nvmlapi.DeviceArchitecture]string{
		nvmlapi.DEVICE_ARCH_KEPLER:    "kepler",
		nvmlapi.DEVICE_ARCH_MAXWELL:   "maxwell",
		nvmlapi.DEVICE_ARCH_PASCAL:    "pascal",
		nvmlapi.DEVICE_ARCH_VOLTA:     "volta",
		nvmlapi.DEVICE_ARCH_TURING:    "turing",
		nvmlapi.DEVICE_ARCH_AMPERE:    "ampere",
		nvmlapi.DEVICE_ARCH_ADA:       "ada",
		nvmlapi.DEVICE_ARCH_HOPPER:    "hopper",
		nvmlapi.DEVICE_ARCH_BLACKWELL: "blackwell",
		nvmlapi.DEVICE_ARCH_RUBIN:     "rubin",
		nvmlapi.DEVICE_ARCH_UNKNOWN:   unknownArchName,
	}
	for arch, want := range archCases {
		if got := architectureName(arch); got != want {
			t.Fatalf("architectureName(%v) = %q, want %q", arch, got, want)
		}
	}
}

const testH100ModelName = "NVIDIA H100"

func TestMultiTickInvalidArgumentAndResetRequiredNoThrashOrCounterReset(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
	}
	dev := newBaseMockDevice("GPU-RESET", testH100ModelName)
	resetRequired := false
	discoverCalls := 0
	dev.GetNameFunc = func() (string, nvmlapi.Return) {
		discoverCalls++
		return testH100ModelName, nvmlapi.SUCCESS
	}
	// Secondary query returning ERROR_INVALID_ARGUMENT (e.g. deprecated GetViolationStatus policy)
	// MUST be memoized as unsupported and NEVER trigger device invalidation!
	violationCalls := 0
	dev.GetViolationStatusFunc = func(nvmlapi.PerfPolicyType) (nvmlapi.ViolationTime, nvmlapi.Return) {
		violationCalls++
		return nvmlapi.ViolationTime{}, nvmlapi.ERROR_INVALID_ARGUMENT
	}
	dev.GetSamplesFunc = func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_SUPPORTED
	}
	dev.GetUtilizationRatesFunc = func() (nvmlapi.Utilization, nvmlapi.Return) {
		if resetRequired {
			return nvmlapi.Utilization{}, nvmlapi.ERROR_RESET_REQUIRED
		}
		return nvmlapi.Utilization{Gpu: 50, Memory: 25}, nvmlapi.SUCCESS
	}
	dev.GetMemoryInfo_v2Func = func() (nvmlapi.Memory_v2, nvmlapi.Return) {
		if resetRequired {
			return nvmlapi.Memory_v2{}, nvmlapi.ERROR_RESET_REQUIRED
		}
		return nvmlapi.Memory_v2{
			Total: 80 * 1024 * model.MiB,
			Used:  8 * 1024 * model.MiB,
			Free:  72 * 1024 * model.MiB,
		}, nvmlapi.SUCCESS
	}

	mc, gmp := newDeviceTestCollector(cfg)
	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
	}

	// 3 healthy ticks despite GetViolationStatus returning ERROR_INVALID_ARGUMENT:
	// zero rediscovery thrashing (discoverCalls == 1) and SM counter accumulates 3 * 50 = 150.
	for i := 0; i < 3; i++ {
		run()
	}
	if discoverCalls != 1 {
		t.Fatalf("discoverCalls with GetViolationStatus=ERROR_INVALID_ARGUMENT = %d, want 1", discoverCalls)
	}
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got != 150 {
		t.Fatalf("healthy SM counter = %v (ok=%v), want 150", got, ok)
	}

	// Enter ERROR_RESET_REQUIRED across 8 consecutive 1s ticks:
	// - Live slow-tier gauges (temperature), capacity, info, AND frozen utilization counters must
	//   ALL be omitted while invalidated so PromQL `or` can fall back instead of seeing rate() == 0,
	// - Internal SM accumulated total stays at 150 (NEVER resets to 0!),
	// - Anti-thrash backoff limits rediscovery to slow-tier cadence (<= 2 retries over 8s, NOT 8!).
	resetRequired = true
	discoverBeforeReset := discoverCalls
	for i := 0; i < 8; i++ {
		run()
	}
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	for _, omitted := range []string{
		gpuprom.MetricDeviceTemperatureCelsiusName,
		gpuprom.MetricDeviceMemoryTotalBytesName,
		gpuprom.MetricDeviceInfoName,
		gpuprom.MetricDeviceSmUtilName,
		gpuprom.MetricDeviceMemoryUtilName,
	} {
		if _, ok := families[omitted]; ok {
			t.Fatalf("metric %s must be omitted while GPU is in ERROR_RESET_REQUIRED", omitted)
		}
	}
	if retries := discoverCalls - discoverBeforeReset; retries > 2 {
		t.Fatalf("rediscovery retries over 8s during ERROR_RESET_REQUIRED = %d, want <= 2 (5s slow-tier backoff)", retries)
	}

	// Recover GPU and run 5 ticks so backoff window elapses: counter resumes monotonically from 150 -> >150!
	resetRequired = false
	for i := 0; i < 5; i++ {
		run()
	}
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got <= 150 {
		t.Fatalf("SM counter after recovery from ERROR_RESET_REQUIRED = %v (ok=%v), want > 150", got, ok)
	}
}

func TestNvlinkTransientErrorRetryAndZeroActiveLinksOmission(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: time.Second,
		CollectDeviceMetrics:      true,
	}

	// 1. Transient GetNvLinkState failure on tick 0 must NOT lock nvlinkSourceNone permanently.
	transientFail := true
	dev := newBaseMockDevice("GPU-NVL-RETRY", "NVIDIA H100")
	dev.GetNvLinkStateFunc = func(link int) (nvmlapi.EnableState, nvmlapi.Return) {
		if transientFail {
			return nvmlapi.FEATURE_DISABLED, nvmlapi.ERROR_UNKNOWN
		}
		if link < 2 {
			return nvmlapi.FEATURE_ENABLED, nvmlapi.SUCCESS
		}
		return nvmlapi.FEATURE_DISABLED, nvmlapi.ERROR_INVALID_ARGUMENT
	}
	mc, gmp := newDeviceTestCollector(cfg)
	run := func(d *nvmlmock.Device) {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return d, nvmlapi.SUCCESS },
		)
	}

	run(dev) // tick 0: transient failure -> omitted for now, source still unknown
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if _, ok := families[gpuprom.MetricDeviceNvlinkTxBytesTotalName]; ok {
		t.Fatal("NVLink TX should be omitted while link probe failed transiently")
	}

	transientFail = false
	run(dev) // tick 1: probe retries and locks nvlinkSourceThroughputData!
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceNvlinkTxBytesTotalName); !ok || got != 100*1024 {
		t.Fatalf("NVLink TX after transient recovery = %v (ok=%v), want %d", got, ok, 100*1024)
	}

	// 2. PCIe GPU with 0 active NVLink lanes must omit NVLink counters even if THROUGHPUT_DATA returns 0.
	pcieDev := newBaseMockDevice("GPU-PCIE", "NVIDIA H100 PCIe")
	pcieDev.GetNvLinkStateFunc = func(int) (nvmlapi.EnableState, nvmlapi.Return) {
		return nvmlapi.FEATURE_DISABLED, nvmlapi.SUCCESS
	}
	mcPcie, gmpPcie := newDeviceTestCollector(cfg)
	mcPcie.collect(
		func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
		func(int) (nvmlapi.Device, nvmlapi.Return) { return pcieDev, nvmlapi.SUCCESS },
	)
	pcieFamilies := gatherDeviceFamilies(t, gmpPcie.DeviceCollector)
	if _, ok := pcieFamilies[gpuprom.MetricDeviceNvlinkTxBytesTotalName]; ok {
		t.Fatal("PCIe GPU with 0 enabled NVLink lanes must omit nvlink_tx_bytes_total")
	}
}

func TestMigModeTransitionOmitsParentUtilizationAndGpmAndResumesMonotonically(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: time.Second,
		CollectDeviceMetrics:      true,
		CollectGpmMetrics:         true,
	}
	now := time.Unix(1700000000, 0).UTC()
	migMode := nvmlapi.DEVICE_MIG_DISABLE
	dev := newBaseMockDevice("GPU-MIG-TOGGLE", "NVIDIA H100 80GB HBM3")
	dev.GetMigModeFunc = func() (int, int, nvmlapi.Return) {
		return migMode, migMode, nvmlapi.SUCCESS
	}
	// Simulate Mokka/parent handle where UtilizationRates and GPM would still return values even when MIG is enabled:
	// the exporter MUST omit all parent utilization and GPM counters whenever mig_enabled="true"!
	dev.GetSamplesFunc = func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_SUPPORTED
	}
	dev.GetUtilizationRatesFunc = func() (nvmlapi.Utilization, nvmlapi.Return) {
		return nvmlapi.Utilization{Gpu: 50, Memory: 25}, nvmlapi.SUCCESS
	}
	dev.GpmQueryDeviceSupportFunc = func() (nvmlapi.GpmSupport, nvmlapi.Return) {
		return nvmlapi.GpmSupport{Version: 1, IsSupportedDevice: 1}, nvmlapi.SUCCESS
	}
	dev.GpmSampleGetFunc = func(nvmlapi.GpmSample) nvmlapi.Return { return nvmlapi.SUCCESS }

	mc, gmp := newDeviceTestCollector(cfg)
	mc.nowFn = func() time.Time { return now }
	mc.gpmSampleAllocFn = func() (nvmlapi.GpmSample, nvmlapi.Return) {
		return &nvmlmock.GpmSample{FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS }}, nvmlapi.SUCCESS
	}
	mc.gpmMetricsGetFn = func(m *nvmlapi.GpmMetricsGetType) nvmlapi.Return {
		for i := uint32(0); i < m.NumMetrics; i++ {
			m.Metrics[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
			m.Metrics[i].Value = 40
		}
		return nvmlapi.SUCCESS
	}

	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
	}

	// Ticks 0 & 1 (MIG disabled): SM util accumulates 2*50 = 100, GPM tensor accumulates 1s * 40 = 40.
	run()
	now = now.Add(time.Second)
	run()
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got != 100 {
		t.Fatalf("pre-MIG SM util = %v (ok=%v), want 100", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceTensorActiveName); !ok || math.Abs(got-40) > 1e-6 {
		t.Fatalf("pre-MIG GPM tensor = %v (ok=%v), want 40", got, ok)
	}

	// Enable MIG: parent SM/MEM/ENC/DEC utilization and GPM counters must all be omitted so PromQL `or` falls back!
	migMode = nvmlapi.DEVICE_MIG_ENABLE
	now = now.Add(time.Second)
	run()
	now = now.Add(time.Second)
	run()
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	for _, omitted := range []string{
		gpuprom.MetricDeviceSmUtilName,
		gpuprom.MetricDeviceMemoryUtilName,
		gpuprom.MetricDeviceEncUtilName,
		gpuprom.MetricDeviceDecUtilName,
		gpuprom.MetricDeviceGrEngineActiveName,
		gpuprom.MetricDeviceTensorActiveName,
		gpuprom.MetricDeviceDramActiveName,
	} {
		if _, ok := families[omitted]; ok {
			t.Fatalf("metric %s must be omitted while mig_enabled=true", omitted)
		}
	}
	// Physical health metrics (temperature) remain exported while MIG is enabled.
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceTemperatureCelsiusName); !ok || got != 62.5 {
		t.Fatalf("physical temperature while MIG enabled = %v (ok=%v), want 62.5", got, ok)
	}

	// Disable MIG again: preserved counters resume monotonically without resetting to 0!
	migMode = nvmlapi.DEVICE_MIG_DISABLE
	now = now.Add(time.Second)
	run()
	now = now.Add(time.Second)
	run()
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got <= 100 {
		t.Fatalf("post-MIG SM util = %v (ok=%v), want > 100 (monotonic resume)", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceTensorActiveName); !ok || got <= 40 {
		t.Fatalf("post-MIG GPM tensor = %v (ok=%v), want > 40 (monotonic resume)", got, ok)
	}
}

func TestKnownCapacityBecomingRestrictedExpiresStaleTotalOnDeviceAndContainerPaths(t *testing.T) {
	for _, collectDeviceMetrics := range []bool{true, false} {
		name := "device_metrics_enabled"
		if !collectDeviceMetrics {
			name = "device_metrics_disabled"
		}
		t.Run(name, func(t *testing.T) {
			const (
				podUID = "abcdef01-2345-6789-abcd-ef0123456789"
				cidK8s = "1111111111111111111111111111111111111111111111111111111111111111"
				cidKai = "2222222222222222222222222222222222222222222222222222222222222222"
				uuid   = "GPU-CAP-TRANSITION"
			)
			cfg := &config.Config{
				NodeName:                  testNodeNameNVML,
				HostProcMountPoint:        t.TempDir(),
				DriverPollInterval:        time.Second,
				DeviceMetricsPollInterval: time.Second,
				CollectDeviceMetrics:      collectDeviceMetrics,
			}
			for pid, cid := range map[int]string{41: cidK8s, 42: cidKai} {
				procDir := filepath.Join(cfg.HostProcMountPoint, strconv.Itoa(pid))
				if err := os.Mkdir(procDir, 0o700); err != nil {
					t.Fatal(err)
				}
				cgroup := "0::/kubepods.slice/pod" + podUID + ".slice/cri-containerd-" + cid + ".scope\n"
				if err := os.WriteFile(filepath.Join(procDir, "cgroup"), []byte(cgroup), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			memAvailable := true
			dev := newBaseMockDevice(uuid, "NVIDIA H100 80GB HBM3")
			dev.GetMemoryInfo_v2Func = func() (nvmlapi.Memory_v2, nvmlapi.Return) {
				if !memAvailable {
					return nvmlapi.Memory_v2{}, nvmlapi.ERROR_NO_PERMISSION
				}
				return nvmlapi.Memory_v2{
					Total: 80 * 1024 * model.MiB,
					Used:  8 * 1024 * model.MiB,
					Free:  72 * 1024 * model.MiB,
				}, nvmlapi.SUCCESS
			}
			dev.GetMemoryInfoFunc = func() (nvmlapi.Memory, nvmlapi.Return) {
				return nvmlapi.Memory{}, nvmlapi.ERROR_NO_PERMISSION
			}
			dev.GetComputeRunningProcessesFunc = func() ([]nvmlapi.ProcessInfo, nvmlapi.Return) {
				return []nvmlapi.ProcessInfo{
					{Pid: 41, UsedGpuMemory: 512 * model.MiB},
					{Pid: 42, UsedGpuMemory: 256 * model.MiB},
				}, nvmlapi.SUCCESS
			}

			req, lim := int64(1), int64(1)
			frac := 0.5
			store := &kube.Store{}
			setUnexportedField(store, "mapper", process.NewMapper(cfg))
			setUnexportedField(store, "gpuContainers", map[types.UID]map[string]*model.GpuContainer{
				podUID: {
					cidK8s: {
						GpuContainerKey: &model.GpuContainerKey{PodUid: podUID, ContainerId: cidK8s},
						NodeName:        cfg.NodeName,
						ContainerName:   "k8s-whole",
						GpuRequest:      &req,
						GpuLimit:        &lim,
						DeviceLabels:    make(map[string]*model.DeviceModelFingerprint),
					},
					cidKai: {
						GpuContainerKey:   &model.GpuContainerKey{PodUid: podUID, ContainerId: cidKai},
						NodeName:          cfg.NodeName,
						ContainerName:     "kai-frac",
						GpuAllocationType: model.KaiScheduler,
						GpuFraction:       &frac,
						DeviceLabels:      make(map[string]*model.DeviceModelFingerprint),
					},
				},
			})
			mc, gmp := newDeviceTestCollector(cfg)
			mc.store = store
			run := func() {
				mc.collect(
					func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
					func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
				)
			}

			// Phase 1: known capacity (80 GiB) -> device & container totals + footprints present.
			run()
			families := gatherDeviceFamilies(t, gmp.DeviceCollector)
			if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceMemoryTotalBytesName); !ok ||
				got != 80*1024*model.MiB {
				t.Fatalf("known device memory total = %v (ok=%v)", got, ok)
			}
			if got := len(gatherGaugeValues(t, gmp.MemoryTotalBytes)); got != 2 {
				t.Fatalf("known container MemoryTotalBytes count = %d, want 2", got)
			}
			if got := len(gatherGaugeValues(t, gmp.MemoryFootprint)); got != 2 {
				t.Fatalf("known container MemoryFootprint count = %d, want 2", got)
			}

			// Phase 2: capacity becomes unavailable (NO_PERMISSION) -> stale totals & footprints MUST clear,
			// while whole-GPU Requests/Limits and raw MemoryBytes stay exported!
			memAvailable = false
			run()
			families = gatherDeviceFamilies(t, gmp.DeviceCollector)
			if _, ok := families[gpuprom.MetricDeviceMemoryTotalBytesName]; ok {
				t.Fatal("stale device memory_total_bytes must be cleared when queryMemory returns NO_PERMISSION")
			}
			if got := gatherGaugeValues(t, gmp.MemoryTotalBytes); len(got) != 0 {
				t.Fatalf("stale container MemoryTotalBytes = %v, want empty", got)
			}
			if got := gatherGaugeValues(t, gmp.MemoryFootprint); len(got) != 0 {
				t.Fatalf("stale container MemoryFootprint = %v, want empty", got)
			}
			if got := gatherGaugeValues(t, gmp.Requests); len(got) == 0 {
				t.Fatal("whole-GPU K8sResource Requests must remain exported while capacity is restricted")
			}
			if got := len(gatherGaugeValues(t, gmp.MemoryBytes)); got != 2 {
				t.Fatalf("raw MemoryBytes series count while capacity is restricted = %d, want 2", got)
			}

			// Phase 3: capacity recovers -> device & container totals and footprints return!
			memAvailable = true
			run()
			families = gatherDeviceFamilies(t, gmp.DeviceCollector)
			if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceMemoryTotalBytesName); !ok ||
				got != 80*1024*model.MiB {
				t.Fatalf("recovered device memory total = %v (ok=%v)", got, ok)
			}
			if got := len(gatherGaugeValues(t, gmp.MemoryTotalBytes)); got != 2 {
				t.Fatalf("recovered container MemoryTotalBytes count = %d, want 2", got)
			}
			if got := len(gatherGaugeValues(t, gmp.MemoryFootprint)); got != 2 {
				t.Fatalf("recovered container MemoryFootprint count = %d, want 2", got)
			}
		})
	}
}

func TestMixedSentinelAndValidDeviceSamplesConsumeUnavailableInterval(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
	}
	dev := newBaseMockDevice("GPU-MIXED-SAMPLES", "NVIDIA H100")
	tick := 0
	dev.GetSamplesFunc = func(
		st nvmlapi.SamplingType,
		since uint64,
	) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		if st != nvmlapi.GPU_UTILIZATION_SAMPLES {
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_FOUND
		}
		var batch []nvmlapi.Sample
		switch tick {
		case 0:
			batch = []nvmlapi.Sample{
				{TimeStamp: 500_000, SampleValue: encodeUint32(100)},
				{TimeStamp: 1_000_000, SampleValue: encodeUint32(100)},
			}
		case 1:
			// Unavailable sample at 1.5s followed by 100% sample at 2.0s:
			// [1.0s, 1.5s] is unknown and MUST NOT be attributed to the 2.0s sample -> +50.0 (not +100.0)!
			batch = []nvmlapi.Sample{
				{TimeStamp: 1_500_000, SampleValue: encodeUint32(math.MaxUint32)},
				{TimeStamp: 2_000_000, SampleValue: encodeUint32(100)},
			}
		case 2:
			// Valid 100% at 2.5s followed by unavailable sentinel at 3.0s -> +50.0 and cursor advances to 3.0s!
			batch = []nvmlapi.Sample{
				{TimeStamp: 2_500_000, SampleValue: encodeUint32(100)},
				{TimeStamp: 3_000_000, SampleValue: encodeUint32(math.MaxUint32)},
			}
		default:
			// Valid 100% at 3.5s -> integrates [3.0s, 3.5s] = +50.0 (total 150.0)!
			batch = []nvmlapi.Sample{
				{TimeStamp: 3_500_000, SampleValue: encodeUint32(100)},
			}
		}
		var out []nvmlapi.Sample
		for _, s := range batch {
			if s.TimeStamp > since {
				out = append(out, s)
			}
		}
		return nvmlapi.VALUE_TYPE_UNSIGNED_INT, out, nvmlapi.SUCCESS
	}

	mc, gmp := newDeviceTestCollector(cfg)
	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
		tick++
	}

	run() // tick 0: prime at 1.0s
	run() // tick 1: [1.5s sentinel, 2.0s 100%] -> 50.0
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || math.Abs(got-50.0) > 1e-6 {
		t.Fatalf("SM util after [1.5s sentinel, 2.0s 100%%] = %v (ok=%v), want 50.0", got, ok)
	}

	run() // tick 2: [2.5s 100%, 3.0s sentinel] -> 100.0
	run() // tick 3: [3.5s 100%] -> 150.0
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || math.Abs(got-150.0) > 1e-6 {
		t.Fatalf("SM util after trailing sentinel + next valid sample = %v (ok=%v), want 150.0", got, ok)
	}
}

func TestNvlinkPerLinkPartialTopologyTransientErrorRetriesUntilComplete(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: time.Second,
		CollectDeviceMetrics:      true,
	}
	link1TransientErr := true
	dev := newBaseMockDevice("GPU-BW-PARTIAL", "NVIDIA B200")
	dev.GetNvLinkStateFunc = func(link int) (nvmlapi.EnableState, nvmlapi.Return) {
		if link == 0 {
			return nvmlapi.FEATURE_ENABLED, nvmlapi.SUCCESS
		}
		if link == 1 {
			if link1TransientErr {
				return nvmlapi.FEATURE_DISABLED, nvmlapi.ERROR_UNKNOWN
			}
			return nvmlapi.FEATURE_ENABLED, nvmlapi.SUCCESS
		}
		return nvmlapi.FEATURE_DISABLED, nvmlapi.ERROR_INVALID_ARGUMENT
	}
	dev.GetFieldValuesFunc = func(values []nvmlapi.FieldValue) nvmlapi.Return {
		for i := range values {
			values[i].NvmlReturn = uint32(nvmlapi.ERROR_NOT_SUPPORTED)
			switch values[i].FieldId {
			case nvmlapi.FI_DEV_NVLINK_COUNT_XMIT_BYTES:
				values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
				values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_LONG_LONG)
				values[i].Value = encodeUint64(1000 * uint64(values[i].ScopeId+1))
			case nvmlapi.FI_DEV_NVLINK_COUNT_RCV_BYTES:
				values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
				values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_LONG_LONG)
				values[i].Value = encodeUint64(2000 * uint64(values[i].ScopeId+1))
			}
		}
		return nvmlapi.SUCCESS
	}
	dev.GetTemperatureFunc = func(nvmlapi.TemperatureSensors) (uint32, nvmlapi.Return) {
		return 0, nvmlapi.ERROR_NOT_SUPPORTED
	}
	dev.GetPowerUsageFunc = func() (uint32, nvmlapi.Return) { return 0, nvmlapi.ERROR_NOT_SUPPORTED }
	dev.GetTotalEnergyConsumptionFunc = func() (uint64, nvmlapi.Return) { return 0, nvmlapi.ERROR_NOT_SUPPORTED }

	mc, gmp := newDeviceTestCollector(cfg)
	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
	}

	// Tick 0: link 0 succeeded while link 1 returned ERROR_UNKNOWN -> must NOT lock [0] as complete!
	run()
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if _, ok := families[gpuprom.MetricDeviceNvlinkTxBytesTotalName]; ok {
		t.Fatal("partial NVLink topology must not lock single lane and emit partial 1000 sum")
	}

	// Tick 1: link 1 recovers -> probe retries and commits full [0, 1] active set (1000 + 2000 = 3000)!
	link1TransientErr = false
	run()
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceNvlinkTxBytesTotalName); !ok || got != 3000 {
		t.Fatalf("NVLink TX after full topology recovery = %v (ok=%v), want 3000", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceNvlinkRxBytesTotalName); !ok || got != 6000 {
		t.Fatalf("NVLink RX after full topology recovery = %v (ok=%v), want 6000", got, ok)
	}
}

func TestSlowPollTicksRoundsUpToDriverTickGrid(t *testing.T) {
	cases := []struct {
		driver time.Duration
		device time.Duration
		want   uint64
	}{
		{time.Second, 5 * time.Second, 5},
		{2 * time.Second, 7 * time.Second, 4}, // 8s effective (>= 7s, never 6s!)
		{2 * time.Second, 5 * time.Second, 3}, // 6s effective (>= 5s, never 4s!)
		{2 * time.Second, 6 * time.Second, 3}, // exact multiple -> 6s
		{2 * time.Second, 2 * time.Second, 1},
	}
	for _, tc := range cases {
		mc := &MetricsCollector{
			cfg: &config.Config{
				DriverPollInterval:        tc.driver,
				DeviceMetricsPollInterval: tc.device,
			},
		}
		if got := mc.slowPollTicks(); got != tc.want {
			t.Fatalf("slowPollTicks(driver=%v, device=%v) = %d, want %d", tc.driver, tc.device, got, tc.want)
		}
	}
}

func TestDeviceCountFailureExpiresDeviceMetricsRetainedXidsAndRecovers(t *testing.T) {
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		ScrapeInterval:            20 * time.Second,
		CollectDeviceMetrics:      true,
		CollectGpmMetrics:         true,
	}
	dev0 := newBaseMockDevice("GPU-COUNT-0", "NVIDIA H100")
	dev1 := newBaseMockDevice("GPU-COUNT-1", "NVIDIA H100")
	for _, d := range []*nvmlmock.Device{dev0, dev1} {
		d.GetSamplesFunc = func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_SUPPORTED
		}
		d.GetUtilizationRatesFunc = func() (nvmlapi.Utilization, nvmlapi.Return) {
			return nvmlapi.Utilization{Gpu: 50, Memory: 25}, nvmlapi.SUCCESS
		}
		d.GpmQueryDeviceSupportFunc = func() (nvmlapi.GpmSupport, nvmlapi.Return) {
			return nvmlapi.GpmSupport{IsSupportedDevice: 1}, nvmlapi.SUCCESS
		}
		d.GpmSampleGetFunc = func(nvmlapi.GpmSample) nvmlapi.Return { return nvmlapi.SUCCESS }
		d.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return { return nvmlapi.SUCCESS }
	}

	mc, gmp := newDeviceTestCollector(cfg)
	now := time.Unix(1700000000, 0).UTC()
	mc.nowFn = func() time.Time { return now }
	mc.gpmSampleAllocFn = func() (nvmlapi.GpmSample, nvmlapi.Return) {
		return &nvmlmock.GpmSample{FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS }}, nvmlapi.SUCCESS
	}
	mc.gpmMetricsGetFn = func(m *nvmlapi.GpmMetricsGetType) nvmlapi.Return {
		for i := uint32(0); i < m.NumMetrics; i++ {
			m.Metrics[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
			m.Metrics[i].Value = 40
		}
		return nvmlapi.SUCCESS
	}
	fireXid := true
	mc.eventSetCreateFn = func() (nvmlapi.EventSet, nvmlapi.Return) {
		return &nvmlmock.EventSet{
			FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS },
			WaitFunc: func(uint32) (nvmlapi.EventData, nvmlapi.Return) {
				if fireXid {
					fireXid = false
					return nvmlapi.EventData{
						Device:    dev1,
						EventType: nvmlapi.EventTypeXidCriticalError,
						EventData: 79,
					}, nvmlapi.SUCCESS
				}
				return nvmlapi.EventData{}, nvmlapi.ERROR_TIMEOUT
			},
		}, nvmlapi.SUCCESS
	}

	// Healthy polls: dev1 emits XID 79 and drops off the bus (retained for 30s), dev0 reaches SM=300, GPM=200.
	mc.collect(
		func() (int, nvmlapi.Return) { return 2, nvmlapi.SUCCESS },
		func(idx int) (nvmlapi.Device, nvmlapi.Return) {
			if idx == 0 {
				return dev0, nvmlapi.SUCCESS
			}
			return dev1, nvmlapi.SUCCESS
		},
	)
	for i := 0; i < 5; i++ {
		now = now.Add(time.Second)
		mc.collect(
			func() (int, nvmlapi.Return) { return 2, nvmlapi.SUCCESS },
			func(idx int) (nvmlapi.Device, nvmlapi.Return) {
				if idx == 0 {
					return dev0, nvmlapi.SUCCESS
				}
				return nil, nvmlapi.ERROR_GPU_IS_LOST
			},
		)
	}
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got != 300 {
		t.Fatalf("healthy SM util = %v (ok=%v), want 300", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceXidErrorsTotalName); !ok || got != 1 {
		t.Fatalf("retained XID 79 before count failure = %v (ok=%v), want 1", got, ok)
	}

	// Now fail DeviceGetCount (ERROR_UNINITIALIZED) across 600 polls:
	// - Poll 1 immediately expires live gauges, capacity, info, and counters on dev0 while retained XID stays <30s.
	// - After 600s, retained XID has ALSO expired (0 families served!), tickCount advanced, and logs rate-limited.
	tickBefore := mc.tickCount
	reinitCalls := 0
	mc.nvmlReinitFn = func() nvmlapi.Return {
		reinitCalls++
		return nvmlapi.ERROR_UNINITIALIZED
	}
	var fatalErrSeen error
	for i := 0; i < 600; i++ {
		now = now.Add(time.Second)
		mc.collect(
			func() (int, nvmlapi.Return) { return 0, nvmlapi.ERROR_UNINITIALIZED },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev0, nvmlapi.SUCCESS },
		)
		if i == 0 {
			f1 := gatherDeviceFamilies(t, gmp.DeviceCollector)
			for _, omitted := range []string{
				gpuprom.MetricDeviceTemperatureCelsiusName,
				gpuprom.MetricDeviceMemoryTotalBytesName,
				gpuprom.MetricDeviceInfoName,
				gpuprom.MetricDeviceSmUtilName,
				gpuprom.MetricDeviceGrEngineActiveName,
			} {
				if _, ok := f1[omitted]; ok {
					t.Fatalf("metric %s must disappear immediately when DeviceGetCount fails", omitted)
				}
			}
			if _, ok := f1[gpuprom.MetricDeviceXidErrorsTotalName]; !ok {
				t.Fatal("unexpired retained XID 79 must remain visible until 1.5*SCRAPE_INTERVAL elapses")
			}
		}
		if fatalErrSeen == nil {
			fatalErrSeen = mc.checkFatalCollectorHealth()
		}
	}
	if mc.tickCount != tickBefore+600 {
		t.Fatalf("tickCount after 600 count failures = %d, want %d", mc.tickCount, tickBefore+600)
	}
	if len(gatherDeviceFamilies(t, gmp.DeviceCollector)) != 0 {
		t.Fatalf("expected 0 device metric families after 600s count failure (including expired retained XID)")
	}
	if reinitCalls != 1 || fatalErrSeen == nil {
		t.Fatalf("reinitCalls=%d fatalErr=%v, want 1 re-init attempt and fatal exit error", reinitCalls, fatalErrSeen)
	}
	countErrLogs := bytes.Count(logBuf.Bytes(), []byte("get device count failed: ERROR_UNINITIALIZED"))
	if countErrLogs < 1 || countErrLogs > 35 {
		t.Fatalf("DeviceGetCount error log count over 600s (20s window) = %d, want rate-limited 1..35", countErrLogs)
	}

	// Recover DeviceGetCount: dev0 gauges reappear and preserved counters resume monotonically (>300, >200)!
	for i := 0; i < 6; i++ {
		now = now.Add(time.Second)
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev0, nvmlapi.SUCCESS },
		)
	}
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got <= 300 {
		t.Fatalf("SM counter after DeviceGetCount recovery = %v (ok=%v), want > 300", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceGrEngineActiveName); !ok || got <= 200 {
		t.Fatalf("GPM gr_engine after DeviceGetCount recovery = %v (ok=%v), want > 200", got, ok)
	}
}

func TestPersistentSampleAndGpmErrorsOmitFrozenCountersAndResumeMonotonically(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
		CollectGpmMetrics:         true,
	}
	dev := newBaseMockDevice("GPU-SAMPLE-ERR", "NVIDIA H100")
	sampleRet := nvmlapi.SUCCESS
	gpmSampleRet := nvmlapi.SUCCESS
	simTs := uint64(0)
	dev.GetSamplesFunc = func(
		st nvmlapi.SamplingType,
		since uint64,
	) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		if sampleRet != nvmlapi.SUCCESS {
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, sampleRet
		}
		if st != nvmlapi.GPU_UTILIZATION_SAMPLES && st != nvmlapi.MEMORY_UTILIZATION_SAMPLES {
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_FOUND
		}
		batch := []nvmlapi.Sample{
			{TimeStamp: simTs - 500_000, SampleValue: encodeUint32(50)},
			{TimeStamp: simTs, SampleValue: encodeUint32(50)},
		}
		var out []nvmlapi.Sample
		for _, s := range batch {
			if s.TimeStamp > since {
				out = append(out, s)
			}
		}
		return nvmlapi.VALUE_TYPE_UNSIGNED_INT, out, nvmlapi.SUCCESS
	}
	dev.GpmQueryDeviceSupportFunc = func() (nvmlapi.GpmSupport, nvmlapi.Return) {
		return nvmlapi.GpmSupport{IsSupportedDevice: 1}, nvmlapi.SUCCESS
	}
	dev.GpmSampleGetFunc = func(nvmlapi.GpmSample) nvmlapi.Return { return gpmSampleRet }

	mc, gmp := newDeviceTestCollector(cfg)
	now := time.Unix(1700000000, 0).UTC()
	mc.nowFn = func() time.Time { return now }
	mc.gpmSampleAllocFn = func() (nvmlapi.GpmSample, nvmlapi.Return) {
		return &nvmlmock.GpmSample{FreeFunc: func() nvmlapi.Return { return nvmlapi.SUCCESS }}, nvmlapi.SUCCESS
	}
	mc.gpmMetricsGetFn = func(m *nvmlapi.GpmMetricsGetType) nvmlapi.Return {
		for i := uint32(0); i < m.NumMetrics; i++ {
			m.Metrics[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
			m.Metrics[i].Value = 40
		}
		return nvmlapi.SUCCESS
	}

	step := func(n int) {
		for i := 0; i < n; i++ {
			simTs += 1_000_000
			now = now.Add(time.Second)
			mc.collect(
				func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
				func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
			)
		}
	}

	// Prime + 9 active ticks -> SM reaches 450, GPM tensor reaches 200.
	step(10)
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || math.Abs(got-450) > 1e-6 {
		t.Fatalf("healthy SM counter = %v (ok=%v), want 450", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceTensorActiveName); !ok || got <= 0 {
		t.Fatalf("healthy GPM tensor = %v (ok=%v), want > 0", got, ok)
	}

	// Persistent NO_PERMISSION / UNKNOWN across 600 polls MUST omit frozen SM/MEM and GPM counters!
	sampleRet = nvmlapi.ERROR_NO_PERMISSION
	gpmSampleRet = nvmlapi.ERROR_UNKNOWN
	step(600)
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	for _, omitted := range []string{
		gpuprom.MetricDeviceSmUtilName,
		gpuprom.MetricDeviceMemoryUtilName,
		gpuprom.MetricDeviceGrEngineActiveName,
		gpuprom.MetricDeviceTensorActiveName,
		gpuprom.MetricDeviceDramActiveName,
	} {
		if _, ok := families[omitted]; ok {
			t.Fatalf("frozen counter %s must be omitted during persistent sample errors", omitted)
		}
	}

	// Recover for 6 polls -> counters resume monotonically above 450 without resetting!
	sampleRet = nvmlapi.SUCCESS
	gpmSampleRet = nvmlapi.SUCCESS
	step(6)
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	resumedSm, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName)
	if !ok || resumedSm <= 450 {
		t.Fatalf("SM counter after recovery from NO_PERMISSION = %v (ok=%v), want > 450", resumedSm, ok)
	}

	// Contrast: 600 consecutive ERROR_NOT_FOUND idle reads MUST keep the counter visible!
	sampleRet = nvmlapi.ERROR_NOT_FOUND
	step(600)
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got != resumedSm {
		t.Fatalf("idle SM counter across 600 NOT_FOUND polls = %v (ok=%v), want %v", got, ok, resumedSm)
	}
}

func TestTransientGetNameFailurePreservesCountersAndRateLimitsLogs(t *testing.T) {
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
	}
	dev := newBaseMockDevice("GPU-NAME-ERR", testH100ModelName)
	nameRet := nvmlapi.SUCCESS
	migMode := nvmlapi.DEVICE_MIG_DISABLE
	dev.GetNameFunc = func() (string, nvmlapi.Return) {
		if nameRet != nvmlapi.SUCCESS {
			return "", nameRet
		}
		return testH100ModelName, nvmlapi.SUCCESS
	}
	dev.GetMigModeFunc = func() (int, int, nvmlapi.Return) {
		return migMode, migMode, nvmlapi.SUCCESS
	}
	dev.GetSamplesFunc = func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_SUPPORTED
	}
	dev.GetUtilizationRatesFunc = func() (nvmlapi.Utilization, nvmlapi.Return) {
		return nvmlapi.Utilization{Gpu: 50, Memory: 25}, nvmlapi.SUCCESS
	}

	mc, gmp := newDeviceTestCollector(cfg)
	now := time.Unix(1700000000, 0).UTC()
	mc.nowFn = func() time.Time { return now }
	run := func(n int) {
		for i := 0; i < n; i++ {
			now = now.Add(time.Second)
			mc.collect(
				func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
				func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
			)
		}
	}

	// Accumulate SM = 10 * 50 = 500.
	run(10)
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got != 500 {
		t.Fatalf("pre-rediscovery SM = %v (ok=%v), want 500", got, ok)
	}

	// Force rediscovery while GetName fails transiently with ERROR_UNKNOWN, then recover MIG=off:
	// previous model name is reused, counters never reset from 500 -> 50, and logs stay rate-limited!
	nameRet = nvmlapi.ERROR_UNKNOWN
	migMode = nvmlapi.DEVICE_MIG_ENABLE
	run(5)
	migMode = nvmlapi.DEVICE_MIG_DISABLE
	run(10)
	nameRet = nvmlapi.SUCCESS
	run(1)

	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got <= 500 {
		t.Fatalf("SM counter after GetName transient failure = %v (ok=%v), want > 500 (no reset to 50)", got, ok)
	}
	nameErrLogs := bytes.Count(logBuf.Bytes(), []byte("get model name for device GPU-NAME-ERR"))
	if nameErrLogs < 1 || nameErrLogs > 2 {
		t.Fatalf("GetName error log count over 15s = %d, want rate-limited 1..2", nameErrLogs)
	}
}

func TestEmptyGetSamplesThrottlesRegressionProbesAndSharesSmProbe(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		CollectDeviceMetrics:      true,
	}
	dev := newBaseMockDevice("GPU-PROBE-BOUND", "NVIDIA H100")
	totalCalls := 0
	zeroProbesByType := make(map[nvmlapi.SamplingType]int)
	returnEmpty := false
	simTs := uint64(1_000_000)

	dev.GetSamplesFunc = func(
		st nvmlapi.SamplingType,
		since uint64,
	) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		totalCalls++
		if since == 0 && returnEmpty {
			zeroProbesByType[st]++
		}
		if returnEmpty && since > 0 {
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_FOUND
		}
		return nvmlapi.VALUE_TYPE_UNSIGNED_INT, []nvmlapi.Sample{
			{TimeStamp: simTs - 500_000, SampleValue: encodeUint32(20)},
			{TimeStamp: simTs, SampleValue: encodeUint32(20)},
		}, nvmlapi.SUCCESS
	}
	dev.GetProcessUtilizationFunc = func(uint64) ([]nvmlapi.ProcessUtilizationSample, nvmlapi.Return) {
		return nil, nvmlapi.ERROR_NOT_FOUND
	}
	dev.GetProcessesUtilizationInfoFunc = func() (nvmlapi.ProcessesUtilizationInfo, nvmlapi.Return) {
		return nvmlapi.ProcessesUtilizationInfo{}, nvmlapi.ERROR_NOT_FOUND
	}

	mc, _ := newDeviceTestCollector(cfg)
	for i := 0; i < 2; i++ {
		simTs += 1_000_000
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
	}

	// Run 10 consecutive ERROR_NOT_FOUND empty polls (cadence = 5):
	// - First 4 empty polls make 0 since=0 probes (5 calls/poll = 20 total calls).
	// - Across all 10 empty polls, GPU_UTILIZATION_SAMPLES is probed only 2 times (shared, NEVER twice/poll!).
	returnEmpty = true
	totalCalls = 0
	for i := 0; i < 10; i++ {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
		if i == 3 && (len(zeroProbesByType) != 0 || totalCalls != 20) {
			t.Fatalf("after 4 empty polls: totalCalls=%d zeroProbes=%+v, want 20 and empty", totalCalls, zeroProbesByType)
		}
	}
	if got := zeroProbesByType[nvmlapi.GPU_UTILIZATION_SAMPLES]; got != 2 {
		t.Fatalf("GPU_UTILIZATION_SAMPLES since=0 probes over 10 empty polls = %d, want 2 (shared)", got)
	}
}

func TestLongPollIntervalCapsNoEvictionHorizonBelowRingBuffer(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        6 * time.Second,
		DeviceMetricsPollInterval: 6 * time.Second,
		CollectDeviceMetrics:      true,
	}
	mc, gmp := newDeviceTestCollector(cfg)
	if got := mc.noEvictionHorizonSeconds(); got != maxNoEvictionHorizonSec {
		t.Fatalf("noEvictionHorizonSeconds(6s poll) = %v, want %v (< ~14s buffer)", got, maxNoEvictionHorizonSec)
	}

	dev := newBaseMockDevice("GPU-HORIZON-CAP", "NVIDIA H100")
	tick := 0
	dev.GetSamplesFunc = func(
		st nvmlapi.SamplingType,
		since uint64,
	) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		if st != nvmlapi.GPU_UTILIZATION_SAMPLES {
			return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_FOUND
		}
		var batch []nvmlapi.Sample
		if tick == 0 {
			batch = []nvmlapi.Sample{
				{TimeStamp: 500_000, SampleValue: encodeUint32(100)},
				{TimeStamp: 1_000_000, SampleValue: encodeUint32(100)},
			}
		} else {
			// Missed poll (12s span > 10s horizon cap): older samples in [1s..12.5s] were evicted;
			// first surviving sample at 12.5s MUST be bounded to 0.5s samplePeriodSec (+50, +50 = 100, NOT 1200!).
			batch = []nvmlapi.Sample{
				{TimeStamp: 12_500_000, SampleValue: encodeUint32(100)},
				{TimeStamp: 13_000_000, SampleValue: encodeUint32(100)},
			}
		}
		var out []nvmlapi.Sample
		for _, s := range batch {
			if s.TimeStamp > since {
				out = append(out, s)
			}
		}
		return nvmlapi.VALUE_TYPE_UNSIGNED_INT, out, nvmlapi.SUCCESS
	}

	for i := 0; i < 2; i++ {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
		tick++
	}
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || math.Abs(got-100.0) > 1e-6 {
		t.Fatalf("SM util across 12s evicted span at 6s poll = %v (ok=%v), want bounded 100.0", got, ok)
	}
}

func TestPerFieldInvalidatingErrorInFieldBatchInvalidatesDevice(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: time.Second,
		CollectDeviceMetrics:      true,
	}
	dev := newBaseMockDevice("GPU-FIELD-FAULT", testH100ModelName)
	fieldFault := false
	dev.GetFieldValuesFunc = func(values []nvmlapi.FieldValue) nvmlapi.Return {
		for i := range values {
			if fieldFault {
				if values[i].FieldId == nvmlapi.FI_DEV_GPU_TEMP {
					values[i].NvmlReturn = uint32(nvmlapi.ERROR_RESET_REQUIRED)
					continue
				}
				// Spurious NOT_SUPPORTED on another field in a faulted batch must NOT prune activeFields!
				values[i].NvmlReturn = uint32(nvmlapi.ERROR_NOT_SUPPORTED)
				continue
			}
			values[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
			values[i].ValueType = uint32(nvmlapi.VALUE_TYPE_UNSIGNED_INT)
			switch values[i].FieldId {
			case nvmlapi.FI_DEV_GPU_TEMP:
				values[i].Value = encodeUint32(65)
			case nvmlapi.FI_DEV_POWER_AVERAGE:
				values[i].Value = encodeUint32(250_000)
			default:
				values[i].NvmlReturn = uint32(nvmlapi.ERROR_NOT_SUPPORTED)
			}
		}
		return nvmlapi.SUCCESS
	}
	dev.GetSamplesFunc = func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_SUPPORTED
	}
	dev.GetTotalEnergyConsumptionFunc = func() (uint64, nvmlapi.Return) {
		return 0, nvmlapi.ERROR_NOT_SUPPORTED
	}
	dev.GetPowerUsageFunc = func() (uint32, nvmlapi.Return) {
		return 0, nvmlapi.ERROR_NOT_SUPPORTED
	}
	dev.GetViolationStatusFunc = func(nvmlapi.PerfPolicyType) (nvmlapi.ViolationTime, nvmlapi.Return) {
		return nvmlapi.ViolationTime{}, nvmlapi.ERROR_NOT_SUPPORTED
	}
	dev.GetUtilizationRatesFunc = func() (nvmlapi.Utilization, nvmlapi.Return) {
		return nvmlapi.Utilization{Gpu: 50, Memory: 25}, nvmlapi.SUCCESS
	}

	mc, gmp := newDeviceTestCollector(cfg)
	run := func() {
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return dev, nvmlapi.SUCCESS },
		)
	}

	run()
	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceTemperatureCelsiusName); !ok || got != 65 {
		t.Fatalf("healthy temperature = %v (ok=%v), want 65", got, ok)
	}

	// GetFieldValues returns SUCCESS overall while FI_DEV_GPU_TEMP entry reports ERROR_RESET_REQUIRED:
	// device must be invalidated immediately and all live telemetry omitted.
	fieldFault = true
	run()
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	for _, omitted := range []string{
		gpuprom.MetricDeviceTemperatureCelsiusName,
		gpuprom.MetricDevicePowerUsageWattsName,
		gpuprom.MetricDeviceMemoryTotalBytesName,
		gpuprom.MetricDeviceInfoName,
		gpuprom.MetricDeviceSmUtilName,
	} {
		if _, ok := families[omitted]; ok {
			t.Fatalf("metric %s must be omitted after per-field ERROR_RESET_REQUIRED", omitted)
		}
	}

	// Recover on next tick: temperature and power both return intact and SM resumes monotonically > 50!
	fieldFault = false
	run()
	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDevicePowerUsageWattsName); !ok || got != 250 {
		t.Fatalf("recovered power after per-field fault = %v (ok=%v), want 250", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got <= 50 {
		t.Fatalf("recovered SM util after per-field fault = %v (ok=%v), want > 50", got, ok)
	}
}

type trackedGpmSample struct {
	*nvmlmock.GpmSample
	session int
	freed   bool
}

type nvmlRecoveryHarness struct {
	t               *testing.T
	sessionNum      int
	driverVer       string
	dev1            *nvmlmock.Device
	dev2            *nvmlmock.Device
	dev1Registers   int
	dev2Registers   int
	gpmAllocs       int
	gpmFrees        int
	eventSetCreates int
	eventSetFrees   int
	fireXidSession1 bool
	fireXidSession2 bool
	samplesByPtr    map[nvmlapi.GpmSample]*trackedGpmSample
}

func newNvmlRecoveryHarness(t *testing.T, gpuUUID string) *nvmlRecoveryHarness {
	t.Helper()
	h := &nvmlRecoveryHarness{
		t:               t,
		sessionNum:      1,
		driverVer:       "570.100",
		fireXidSession1: true,
		samplesByPtr:    make(map[nvmlapi.GpmSample]*trackedGpmSample),
	}
	h.dev1 = h.makeDevice(gpuUUID, &h.dev1Registers)
	h.dev2 = h.makeDevice(gpuUUID, &h.dev2Registers)
	return h
}

func (h *nvmlRecoveryHarness) makeDevice(gpuUUID string, registerCounter *int) *nvmlmock.Device {
	d := newBaseMockDevice(gpuUUID, "NVIDIA H100")
	d.GetSamplesFunc = func(nvmlapi.SamplingType, uint64) (nvmlapi.ValueType, []nvmlapi.Sample, nvmlapi.Return) {
		return nvmlapi.VALUE_TYPE_UNSIGNED_INT, nil, nvmlapi.ERROR_NOT_SUPPORTED
	}
	d.GetUtilizationRatesFunc = func() (nvmlapi.Utilization, nvmlapi.Return) {
		return nvmlapi.Utilization{Gpu: 50, Memory: 25}, nvmlapi.SUCCESS
	}
	d.GpmQueryDeviceSupportFunc = func() (nvmlapi.GpmSupport, nvmlapi.Return) {
		return nvmlapi.GpmSupport{IsSupportedDevice: 1}, nvmlapi.SUCCESS
	}
	d.GpmSampleGetFunc = h.checkSampleSession
	d.RegisterEventsFunc = func(uint64, nvmlapi.EventSet) nvmlapi.Return {
		*registerCounter++
		return nvmlapi.SUCCESS
	}
	return d
}

func (h *nvmlRecoveryHarness) checkSampleSession(s nvmlapi.GpmSample) nvmlapi.Return {
	ts, ok := h.samplesByPtr[s]
	if !ok || ts.freed || ts.session != h.sessionNum {
		h.t.Errorf(
			"GpmSampleGet used stale/freed sample (ok=%v session=%d current=%d)",
			ok,
			ts.session,
			h.sessionNum,
		)
		return nvmlapi.ERROR_INVALID_ARGUMENT
	}
	return nvmlapi.SUCCESS
}

func (h *nvmlRecoveryHarness) allocGpmSample() (nvmlapi.GpmSample, nvmlapi.Return) {
	h.gpmAllocs++
	curSession := h.sessionNum
	var ts *trackedGpmSample
	mockSample := &nvmlmock.GpmSample{
		FreeFunc: func() nvmlapi.Return {
			if ts.freed {
				h.t.Errorf("GpmSample double-freed")
			}
			ts.freed = true
			h.gpmFrees++
			return nvmlapi.SUCCESS
		},
	}
	ts = &trackedGpmSample{GpmSample: mockSample, session: curSession}
	h.samplesByPtr[mockSample] = ts
	return mockSample, nvmlapi.SUCCESS
}

func (h *nvmlRecoveryHarness) gpmMetricsGet(m *nvmlapi.GpmMetricsGetType) nvmlapi.Return {
	for _, s := range []nvmlapi.GpmSample{m.Sample1, m.Sample2} {
		if h.checkSampleSession(s) != nvmlapi.SUCCESS {
			return nvmlapi.ERROR_INVALID_ARGUMENT
		}
	}
	for i := uint32(0); i < m.NumMetrics; i++ {
		m.Metrics[i].NvmlReturn = uint32(nvmlapi.SUCCESS)
		m.Metrics[i].Value = 40
	}
	return nvmlapi.SUCCESS
}

func (h *nvmlRecoveryHarness) createEventSet() (nvmlapi.EventSet, nvmlapi.Return) {
	h.eventSetCreates++
	curSession := h.sessionNum
	freed := false
	return &nvmlmock.EventSet{
		FreeFunc: func() nvmlapi.Return {
			if freed {
				h.t.Errorf("EventSet double-freed")
			}
			freed = true
			h.eventSetFrees++
			return nvmlapi.SUCCESS
		},
		WaitFunc: func(uint32) (nvmlapi.EventData, nvmlapi.Return) {
			if freed || curSession != h.sessionNum {
				h.t.Errorf("EventSet.Wait called on stale/freed EventSet from session %d", curSession)
				return nvmlapi.EventData{}, nvmlapi.ERROR_INVALID_ARGUMENT
			}
			if curSession == 1 && h.fireXidSession1 {
				h.fireXidSession1 = false
				return nvmlapi.EventData{
					Device:    h.dev1,
					EventType: nvmlapi.EventTypeXidCriticalError,
					EventData: 79,
				}, nvmlapi.SUCCESS
			}
			if curSession == 2 && h.fireXidSession2 {
				h.fireXidSession2 = false
				return nvmlapi.EventData{
					Device:    h.dev2,
					EventType: nvmlapi.EventTypeXidCriticalError,
					EventData: 79,
				}, nvmlapi.SUCCESS
			}
			return nvmlapi.EventData{}, nvmlapi.ERROR_TIMEOUT
		},
	}, nvmlapi.SUCCESS
}

func (h *nvmlRecoveryHarness) assertTeardownBeforeReinit(mc *MetricsCollector, bridge *fakeNvmlBridge) {
	h.t.Helper()
	if h.gpmFrees != 2 || h.eventSetFrees != 1 || bridge.resetCalls != 1 {
		h.t.Errorf(
			"before reinit: gpmFrees=%d eventSetFrees=%d bridgeReset=%d, want 2/1/1",
			h.gpmFrees,
			h.eventSetFrees,
			bridge.resetCalls,
		)
	}
	if len(mc.xid.registered) != 0 || len(mc.xid.handleToUUID) != 0 {
		h.t.Errorf(
			"before reinit: xid registered=%d handleToUUID=%d, want 0/0",
			len(mc.xid.registered),
			len(mc.xid.handleToUUID),
		)
	}
}

func assertDeviceInfoDriverVersion(t *testing.T, families map[string]*dto.MetricFamily, want string) {
	t.Helper()
	infoFam := families[gpuprom.MetricDeviceInfoName]
	if infoFam == nil || len(infoFam.GetMetric()) != 1 {
		t.Fatalf("expected 1 device_info metric after recovery, got %v", infoFam)
	}
	var gotDriver string
	for _, lp := range infoFam.GetMetric()[0].GetLabel() {
		if lp.GetName() == gpuprom.LabelDriverVersion {
			gotDriver = lp.GetValue()
		}
	}
	if gotDriver != want {
		t.Fatalf("recovered device_info driver_version = %q, want %q", gotDriver, want)
	}
}

func TestNvmlRecoveryTearsDownAndRebuildsSessionResourcesPreservingTotals(t *testing.T) {
	cfg := &config.Config{
		NodeName:                  testNodeNameNVML,
		HostProcMountPoint:        t.TempDir(),
		DriverPollInterval:        time.Second,
		DeviceMetricsPollInterval: 5 * time.Second,
		ScrapeInterval:            20 * time.Second,
		CollectDeviceMetrics:      true,
		CollectGpmMetrics:         true,
	}

	const gpuUUID = "GPU-REINIT-0"
	h := newNvmlRecoveryHarness(t, gpuUUID)

	mc, gmp := newDeviceTestCollector(cfg)
	now := time.Unix(1700000000, 0).UTC()
	mc.nowFn = func() time.Time { return now }
	mc.systemDriverVersionFn = func() (string, nvmlapi.Return) { return h.driverVer, nvmlapi.SUCCESS }
	mc.systemCudaDriverVersionFn = func() (int, nvmlapi.Return) { return 12080, nvmlapi.SUCCESS }

	bridge := &fakeNvmlBridge{}
	mc.bridge = bridge
	mc.gpmSampleAllocFn = h.allocGpmSample
	mc.gpmMetricsGetFn = h.gpmMetricsGet
	mc.eventSetCreateFn = h.createEventSet

	// Session 1: build up SM=300, GPM gr_engine=200, XID 79=1, and session caches.
	for i := 0; i < 6; i++ {
		now = now.Add(time.Second)
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return h.dev1, nvmlapi.SUCCESS },
		)
	}
	mc.ccStateProbed = true
	mc.ccDisabled = true
	mc.bridgeProcUtilUnsupported = true
	mc.utilizationLastSeenByGpu[gpuUUID] = 123456

	families := gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got != 300 {
		t.Fatalf("session 1 SM util = %v (ok=%v), want 300", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceGrEngineActiveName); !ok || got != 200 {
		t.Fatalf("session 1 GPM gr_engine = %v (ok=%v), want 200", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceXidErrorsTotalName); !ok || got != 1 {
		t.Fatalf("session 1 XID 79 = %v (ok=%v), want 1", got, ok)
	}

	// Trigger NVML recovery after maxConsecutiveCountFailures ERROR_UNINITIALIZED polls.
	// Verify old GPM samples, EventSet, and bridge handles/symbols are torn down BEFORE reinit runs.
	reinitRan := false
	mc.nvmlReinitFn = func() nvmlapi.Return {
		reinitRan = true
		h.assertTeardownBeforeReinit(mc, bridge)
		h.sessionNum = 2
		h.driverVer = "580.200"
		h.fireXidSession2 = true
		return nvmlapi.SUCCESS
	}

	threshold := int(mc.maxConsecutiveCountFailures())
	for i := 0; i < threshold; i++ {
		now = now.Add(time.Second)
		mc.collect(
			func() (int, nvmlapi.Return) { return 0, nvmlapi.ERROR_UNINITIALIZED },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return nil, nvmlapi.ERROR_UNINITIALIZED },
		)
		if err := mc.checkFatalCollectorHealth(); err != nil {
			t.Fatalf("unexpected fatal error on count failure %d: %v", i+1, err)
		}
	}
	if !reinitRan {
		t.Fatal("expected nvmlReinitFn to run after consecutive ERROR_UNINITIALIZED count failures")
	}
	cachesCleared := mc.driverVersion == "" &&
		!mc.ccStateProbed &&
		!mc.bridgeProcUtilUnsupported &&
		len(mc.utilizationLastSeenByGpu) == 0
	if !cachesCleared {
		t.Fatalf(
			"session caches not cleared after reinit: driver=%q ccProbed=%v bridgeUnsupported=%v utilLastSeen=%d",
			mc.driverVersion,
			mc.ccStateProbed,
			mc.bridgeProcUtilUnsupported,
			len(mc.utilizationLastSeenByGpu),
		)
	}

	// Session 2: fresh handle, fresh GPM samples, fresh EventSet, new driver version, preserved monotonic totals.
	for i := 0; i < 6; i++ {
		now = now.Add(time.Second)
		mc.collect(
			func() (int, nvmlapi.Return) { return 1, nvmlapi.SUCCESS },
			func(int) (nvmlapi.Device, nvmlapi.Return) { return h.dev2, nvmlapi.SUCCESS },
		)
	}

	if h.gpmAllocs != 4 || h.eventSetCreates != 2 || h.dev1Registers != 1 || h.dev2Registers != 1 {
		t.Fatalf(
			"rebuild counts: gpmAllocs=%d eventSetCreates=%d dev1Reg=%d dev2Reg=%d, want 4/2/1/1",
			h.gpmAllocs,
			h.eventSetCreates,
			h.dev1Registers,
			h.dev2Registers,
		)
	}

	families = gatherDeviceFamilies(t, gmp.DeviceCollector)
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceSmUtilName); !ok || got <= 300 {
		t.Fatalf("session 2 SM util = %v (ok=%v), want > 300", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceGrEngineActiveName); !ok || got <= 200 {
		t.Fatalf("session 2 GPM gr_engine = %v (ok=%v), want > 200", got, ok)
	}
	if got, ok := metricSingleValue(t, families, gpuprom.MetricDeviceXidErrorsTotalName); !ok || got != 2 {
		t.Fatalf("session 2 XID 79 = %v (ok=%v), want 2 (monotonic across recovery)", got, ok)
	}
	assertDeviceInfoDriverVersion(t, families, "580.200")
}
