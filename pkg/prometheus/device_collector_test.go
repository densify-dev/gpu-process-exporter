// SPDX-License-Identifier: Apache-2.0

package prometheus

import (
	"embed"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	clientprom "github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

//go:embed testdata/*.csv
var dcgmExporterDefaultCSVs embed.FS

func TestDeviceCollectorEmitsValidMetricsAndOmitsInvalid(t *testing.T) {
	dc := NewDeviceCollector()
	reg := clientprom.NewRegistry()
	reg.MustRegister(dc)

	// Empty initial snapshot emits no metrics.
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather() empty error = %v", err)
	}
	if len(families) != 0 {
		t.Fatalf("empty Gather() families = %d, want 0", len(families))
	}

	createdAt := time.Unix(1700000000, 0).UTC()
	dc.Update(&DeviceSnapshot{
		Devices: []DeviceTelemetry{
			{
				Node:                         testNodeNamePrometheus,
				GpuUuid:                      testGpuUUIDPrometheus,
				GpuModel:                     testModelNamePrometheus,
				MemoryTotalBytes:             ValidFloat64(80 * 1024 * 1024 * 1024),
				MemoryUsedBytes:              ValidFloat64(10 * 1024 * 1024 * 1024),
				MemoryFreeBytes:              ValidFloat64(70 * 1024 * 1024 * 1024),
				MemoryReservedBytes:          ValidFloat64(512 * 1024 * 1024),
				SmUtilPercentSecondsTotal:    ValidFloat64(42.5),
				TemperatureCelsius:           ValidFloat64(55.5),
				PowerUsageWatts:              ValidFloat64(123.4),
				EnergyConsumptionJoulesTotal: ValidFloat64(9876.5),
				PcieTxBytesPerSecond:         ValidFloat64(1000),
				PcieRxBytesPerSecond:         ValidFloat64(2000),
				NvlinkTxBytesTotal:           ValidFloat64(4096),
				NvlinkRxBytesTotal:           ValidFloat64(8192),
				PcieReplayTotal:              ValidFloat64(3),
				PowerViolationSecondsTotal:   ValidFloat64(1.25),
				ClockThrottleReasonsBitmask:  ValidFloat64(1),
				RowRemapCorrectableTotal:     ValidFloat64(0),
				RowRemapUncorrectableTotal:   ValidFloat64(0),
				RowRemapFailed:               ValidFloat64(0),
				MemoryTemperatureCelsius:     ValidFloat64(math.NaN()), // invalid -> omitted
				InfoPresent:                  true,
				Info: DeviceInfoLabels{
					GpuIndex:          "0",
					DriverVersion:     "550.90.07",
					CudaDriverVersion: "12.4",
					PciBusId:          "00000000:00:1E.0",
					Serial:            "1234567890",
					Architecture:      "hopper",
					MigEnabled:        "false",
				},
				XidErrors: []XidErrorCount{
					{Xid: "79", Count: 1, CreatedTimestamp: createdAt},
				},
			},
		},
	})

	families, err = reg.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}
	byName := make(map[string]*dto.MetricFamily, len(families))
	for _, f := range families {
		byName[f.GetName()] = f
	}

	if _, ok := byName[MetricDeviceMemoryTemperatureCelsiusName]; ok {
		t.Fatalf("NaN metric %s should have been omitted", MetricDeviceMemoryTemperatureCelsiusName)
	}
	if _, ok := byName[MetricDeviceSmClockHertzName]; ok {
		t.Fatalf("unset metric %s should have been omitted", MetricDeviceSmClockHertzName)
	}

	assertMetric := func(name string, wantType dto.MetricType, wantVal float64) {
		t.Helper()
		f, ok := byName[name]
		if !ok {
			t.Fatalf("missing metric family %s", name)
		}
		if f.GetType() != wantType {
			t.Fatalf("%s type = %v, want %v", name, f.GetType(), wantType)
		}
		if len(f.GetMetric()) != 1 {
			t.Fatalf("%s metric count = %d, want 1", name, len(f.GetMetric()))
		}
		m := f.GetMetric()[0]
		var got float64
		switch wantType {
		case dto.MetricType_GAUGE:
			got = m.GetGauge().GetValue()
		case dto.MetricType_COUNTER:
			got = m.GetCounter().GetValue()
		}
		if got != wantVal {
			t.Fatalf("%s value = %v, want %v", name, got, wantVal)
		}
	}

	assertMetric(MetricDeviceMemoryTotalBytesName, dto.MetricType_GAUGE, 80*1024*1024*1024)
	assertMetric(MetricDeviceMemoryUsedBytesName, dto.MetricType_GAUGE, 10*1024*1024*1024)
	assertMetric(MetricDeviceSmUtilName, dto.MetricType_COUNTER, 42.5)
	assertMetric(MetricDeviceEnergyConsumptionJoulesTotalName, dto.MetricType_COUNTER, 9876.5)
	assertMetric(MetricDeviceNvlinkTxBytesTotalName, dto.MetricType_COUNTER, 4096)
	assertMetric(MetricDeviceInfoName, dto.MetricType_GAUGE, 1)
	assertMetric(MetricDeviceXidErrorsTotalName, dto.MetricType_COUNTER, 1)

	xidMetric := byName[MetricDeviceXidErrorsTotalName].GetMetric()[0]
	if got := xidMetric.GetCounter().GetCreatedTimestamp().AsTime(); !got.Equal(createdAt) {
		t.Fatalf("XID CreatedTimestamp = %v, want %v", got, createdAt)
	}
}

func parseEmbeddedDcgmActiveFields(t *testing.T, relPath string) []string {
	t.Helper()
	raw, err := dcgmExporterDefaultCSVs.ReadFile(relPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", relPath, err)
	}
	var fields []string
	for lineNo, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		parts := strings.Split(trimmed, ",")
		if len(parts) < 3 {
			t.Fatalf("%s:%d: malformed CSV row %q", relPath, lineNo+1, line)
		}
		field := strings.TrimSpace(parts[0])
		if field == "" {
			t.Fatalf("%s:%d: empty field name in %q", relPath, lineNo+1, line)
		}
		fields = append(fields, field)
	}
	if len(fields) == 0 {
		t.Fatalf("%s: parsed 0 active fields", relPath)
	}
	return fields
}

// TestDcgmDefaultCsvCoverage parses the 4 verbatim upstream tagged DCGM Exporter CSV files
// embedded under testdata/ (4.8.4 default-counters.csv, 4.8.4 dcp-metrics-included.csv,
// 4.9.0 default-counters.csv, and 4.10.0 default-counters.csv) and verifies bidirectional
// coverage between every active DCGM field and DeviceCollector.MetricNames().
func TestDcgmDefaultCsvCoverage(t *testing.T) {
	dc := NewDeviceCollector()
	registered := dc.MetricNames()

	dcgmFieldToKubex := map[string][]string{
		// Table A: Framebuffer memory
		"DCGM_FI_DEV_FB_CAPACITY_BYTES": {MetricDeviceMemoryTotalBytesName},
		"DCGM_FI_DEV_FB_USED":           {MetricDeviceMemoryUsedBytesName},
		"DCGM_FI_DEV_FB_USED_BYTES":     {MetricDeviceMemoryUsedBytesName},
		"DCGM_FI_DEV_FB_FREE":           {MetricDeviceMemoryFreeBytesName},
		"DCGM_FI_DEV_FB_FREE_BYTES":     {MetricDeviceMemoryFreeBytesName},
		"DCGM_FI_DEV_FB_RESERVED":       {MetricDeviceMemoryReservedBytesName},
		"DCGM_FI_DEV_FB_RESERVED_BYTES": {MetricDeviceMemoryReservedBytesName},

		// Table B: Coarse utilization
		"DCGM_FI_DEV_GPU_UTIL":          {MetricDeviceSmUtilName},
		"DCGM_FI_DEV_GPU_UTIL_RATIO":    {MetricDeviceSmUtilName},
		"DCGM_FI_DEV_MEM_COPY_UTIL":     {MetricDeviceMemoryUtilName},
		"DCGM_FI_DEV_MEMORY_UTIL_RATIO": {MetricDeviceMemoryUtilName},
		"DCGM_FI_DEV_ENC_UTIL":          {MetricDeviceEncUtilName},
		"DCGM_FI_DEV_ENC_UTIL_RATIO":    {MetricDeviceEncUtilName},
		"DCGM_FI_DEV_DEC_UTIL":          {MetricDeviceDecUtilName},
		"DCGM_FI_DEV_DEC_UTIL_RATIO":    {MetricDeviceDecUtilName},

		// Table C: Clocks, temps, power & energy
		"DCGM_FI_DEV_SM_CLOCK":                 {MetricDeviceSmClockHertzName},
		"DCGM_FI_DEV_SM_CLOCK_HERTZ":           {MetricDeviceSmClockHertzName},
		"DCGM_FI_DEV_MEM_CLOCK":                {MetricDeviceMemoryClockHertzName},
		"DCGM_FI_DEV_MEMORY_CLOCK_HERTZ":       {MetricDeviceMemoryClockHertzName},
		"DCGM_FI_DEV_GPU_TEMP":                 {MetricDeviceTemperatureCelsiusName},
		"DCGM_FI_DEV_GPU_TEMP_CELSIUS":         {MetricDeviceTemperatureCelsiusName},
		"DCGM_FI_DEV_MEMORY_TEMP":              {MetricDeviceMemoryTemperatureCelsiusName},
		"DCGM_FI_DEV_MEMORY_TEMP_CELSIUS":      {MetricDeviceMemoryTemperatureCelsiusName},
		"DCGM_FI_DEV_POWER_USAGE":              {MetricDevicePowerUsageWattsName},
		"DCGM_FI_DEV_BOARD_POWER_WATTS":        {MetricDevicePowerUsageWattsName},
		"DCGM_FI_DEV_TOTAL_ENERGY_CONSUMPTION": {MetricDeviceEnergyConsumptionJoulesTotalName},
		"DCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL":  {MetricDeviceEnergyConsumptionJoulesTotalName},

		// Table D: Interconnect throughput
		"DCGM_FI_PROF_PCIE_TX_BYTES":            {MetricDevicePcieTxBytesPerSecondName},
		"DCGM_FI_PROF_PCIE_TX_BYTES_PER_SECOND": {MetricDevicePcieTxBytesPerSecondName},
		"DCGM_FI_PROF_PCIE_RX_BYTES":            {MetricDevicePcieRxBytesPerSecondName},
		"DCGM_FI_PROF_PCIE_RX_BYTES_PER_SECOND": {MetricDevicePcieRxBytesPerSecondName},
		"DCGM_FI_DEV_NVLINK_BANDWIDTH_TOTAL": {
			MetricDeviceNvlinkTxBytesTotalName,
			MetricDeviceNvlinkRxBytesTotalName,
		},
		"DCGM_FI_DEV_NVLINK_THROUGHPUT_BYTES_PER_SECOND": {
			MetricDeviceNvlinkTxBytesTotalName,
			MetricDeviceNvlinkRxBytesTotalName,
		},

		// Table E: Errors & row remapper (active in default CSVs)
		"DCGM_FI_DEV_PCIE_REPLAY_COUNTER":         {MetricDevicePcieReplayTotalName},
		"DCGM_FI_DEV_PCIE_REPLAY_TOTAL":           {MetricDevicePcieReplayTotalName},
		"DCGM_FI_DEV_XID_ERRORS":                  {MetricDeviceXidErrorsTotalName},
		"DCGM_FI_DEV_XID_ERROR":                   {MetricDeviceXidErrorsTotalName},
		"DCGM_FI_DEV_CORRECTABLE_REMAPPED_ROWS":   {MetricDeviceRowRemapCorrectableTotalName},
		"DCGM_FI_DEV_ROW_REMAP_CORRECTABLE_TOTAL": {MetricDeviceRowRemapCorrectableTotalName},
		"DCGM_FI_DEV_UNCORRECTABLE_REMAPPED_ROWS": {MetricDeviceRowRemapUncorrectableTotalName},
		"DCGM_FI_DEV_ROW_REMAP_UNCORRECTABLE_TOTAL": {
			MetricDeviceRowRemapUncorrectableTotalName,
		},
		"DCGM_FI_DEV_ROW_REMAP_FAILURE": {MetricDeviceRowRemapFailedName},
		"DCGM_FI_DEV_ROW_REMAP_FAILED":  {MetricDeviceRowRemapFailedName},

		// Table F: Core enabled DCP profiling via NVML GPM (Hopper+)
		"DCGM_FI_PROF_GR_ENGINE_ACTIVE":     {MetricDeviceGrEngineActiveName},
		"DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO": {MetricDeviceGrEngineActiveName},
		"DCGM_FI_PROF_PIPE_TENSOR_ACTIVE":   {MetricDeviceTensorActiveName},
		"DCGM_FI_PROF_TENSOR_UTIL_RATIO":    {MetricDeviceTensorActiveName},
		"DCGM_FI_PROF_DRAM_ACTIVE":          {MetricDeviceDramActiveName},
		"DCGM_FI_PROF_DRAM_UTIL_RATIO":      {MetricDeviceDramActiveName},

		// Table G: Driver version label replaced by static info metric
		"DCGM_FI_DRIVER_VERSION":        {MetricDeviceInfoName},
		"DCGM_FI_SYSTEM_DRIVER_VERSION": {MetricDeviceInfoName},
	}

	agreedOmissions := map[string]string{
		"DCGM_FI_DEV_VGPU_LICENSE_STATUS": "intentionally omitted hypervisor vGPU license state",
	}

	// Intentional design.md Table E throttling & violation telemetry additions
	// (commented out by '#' in upstream default-counters.csv, enabled by default in kubex).
	intentionalTableEAdditions := map[string]bool{
		MetricDevicePowerViolationSecondsTotalName:       true,
		MetricDeviceThermalViolationSecondsTotalName:     true,
		MetricDeviceSyncBoostViolationSecondsTotalName:   true,
		MetricDeviceBoardLimitViolationSecondsTotalName:  true,
		MetricDeviceLowUtilViolationSecondsTotalName:     true,
		MetricDeviceReliabilityViolationSecondsTotalName: true,
		MetricDeviceClockThrottleReasonsBitmaskName:      true,
	}

	csvFiles := []string{
		"testdata/dcgm-exporter-4.8.4-default-counters.csv",
		"testdata/dcgm-exporter-4.8.4-dcp-metrics-included.csv",
		"testdata/dcgm-exporter-4.9.0-default-counters.csv",
		"testdata/dcgm-exporter-4.10.0-default-counters.csv",
	}

	coveredKubex := make(map[string]bool)
	for _, csvPath := range csvFiles {
		fields := parseEmbeddedDcgmActiveFields(t, csvPath)
		for _, field := range fields {
			if reason, omitted := agreedOmissions[field]; omitted {
				if reason == "" {
					t.Fatalf("%s: omitted field %s missing reason", csvPath, field)
				}
				continue
			}
			kubexMetrics, ok := dcgmFieldToKubex[field]
			if !ok || len(kubexMetrics) == 0 {
				t.Fatalf("%s: active DCGM field %s is unmapped in DeviceCollector", csvPath, field)
			}
			for _, m := range kubexMetrics {
				if !slices.Contains(registered, m) {
					t.Fatalf("%s: field %s mapped to unregistered metric %s", csvPath, field, m)
				}
				coveredKubex[m] = true
			}
		}
	}

	for _, name := range registered {
		if !coveredKubex[name] && !intentionalTableEAdditions[name] {
			t.Fatalf("registered DeviceCollector metric %s is unaccounted for by verbatim CSVs or Table E additions", name)
		}
	}
}
