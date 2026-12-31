// SPDX-License-Identifier: Apache-2.0

package prometheus

import (
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/densify-dev/gpu-process-exporter/pkg/config"
	"github.com/densify-dev/gpu-process-exporter/pkg/model"
	"github.com/densify-dev/gpu-process-exporter/pkg/value"
	clientprom "github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

const (
	testHelpPrometheus          = "test metric"
	testNodeNamePrometheus      = "node-a"
	testNamespacePrometheus     = "ns-a"
	testPodNamePrometheus       = "pod-a"
	testContainerNamePrometheus = "ctr-a"
	testContainerIDPrometheus   = "cid-a"
	testGpuUUIDPrometheus       = "gpu-a"
	testModelNamePrometheus     = "model-a"
)

func TestSetValueConditionalAndAddValueConditional(t *testing.T) {
	gauge := clientprom.NewGaugeVec(
		clientprom.GaugeOpts{Name: "test_conditional_gauge", Help: testHelpPrometheus},
		[]string{"label"},
	)
	counter := clientprom.NewCounterVec(
		clientprom.CounterOpts{Name: "test_conditional_counter", Help: testHelpPrometheus},
		[]string{"label"},
	)
	labels := []string{"value"}

	if ok := SetValueConditional(gauge, labels, 0, PositiveValue); ok {
		t.Fatalf("SetValueConditional returned true for zero value")
	}
	if got := gaugeValue(t, gauge.WithLabelValues(labels...)); got != 0 {
		t.Fatalf("gauge value after rejected set = %v, want 0", got)
	}
	if ok := SetValueConditional(gauge, labels, 3, PositiveValue); !ok {
		t.Fatalf("SetValueConditional returned false for positive value")
	}
	if got := gaugeValue(t, gauge.WithLabelValues(labels...)); got != 3 {
		t.Fatalf("gauge value after accepted set = %v, want 3", got)
	}

	if ok := AddValueConditional(counter, labels, 0, PositiveValue); ok {
		t.Fatalf("AddValueConditional returned true for zero value")
	}
	if got := counterValue(t, counter.WithLabelValues(labels...)); got != 0 {
		t.Fatalf("counter value after rejected add = %v, want 0", got)
	}
	if ok := AddValueConditional(counter, labels, 5, PositiveValue); !ok {
		t.Fatalf("AddValueConditional returned false for positive value")
	}
	if got := counterValue(t, counter.WithLabelValues(labels...)); got != 5 {
		t.Fatalf("counter value after accepted add = %v, want 5", got)
	}
}

func TestSetValueConditionalUnlessFingerprintedSetsZeroAfterFirstPositive(t *testing.T) {
	protectedMemoryBytes := clientprom.NewGaugeVec(
		clientprom.GaugeOpts{Name: "test_protected_memory_bytes", Help: testHelpPrometheus},
		[]string{
			LabelNode,
			LabelNamespace,
			LabelPod,
			LabelContainer,
			LabelContainerId,
			LabelGpuAllocationType,
			LabelGpuUuid,
			LabelGpuModel,
		},
	)
	gmp := &GpuMetricsProvider{
		ProtectedMemoryBytes: protectedMemoryBytes,
		fingerprintsByGauge: map[*clientprom.GaugeVec]map[uint64]bool{
			protectedMemoryBytes: make(map[uint64]bool),
		},
	}
	labels := []string{
		testNodeNamePrometheus,
		testNamespacePrometheus,
		testPodNamePrometheus,
		testContainerNamePrometheus,
		testContainerIDPrometheus,
		model.K8sResource.String(),
		testGpuUUIDPrometheus,
		testModelNamePrometheus,
	}
	fp := value.Fingerprint(labels)

	gmp.setValueConditionalUnlessFingerprinted(protectedMemoryBytes, labels, fp, 16, PositiveValue)
	if got := gaugeValue(t, protectedMemoryBytes.WithLabelValues(labels...)); got != 16 {
		t.Fatalf("first positive set = %v, want 16", got)
	}

	gmp.setValueConditionalUnlessFingerprinted(protectedMemoryBytes, labels, fp, 0, PositiveValue)
	if got := gaugeValue(t, protectedMemoryBytes.WithLabelValues(labels...)); got != 0 {
		t.Fatalf("second zero set = %v, want 0", got)
	}
}

func TestDeleteValuesClearsFingerprintsByGauge(t *testing.T) {
	containerLabels := []string{
		LabelNode,
		LabelNamespace,
		LabelPod,
		LabelContainer,
		LabelContainerId,
		LabelGpuAllocationType,
	}
	perDeviceLabels := append(append([]string{}, containerLabels...), LabelGpuUuid, LabelGpuModel)

	protectedMemoryBytes := clientprom.NewGaugeVec(
		clientprom.GaugeOpts{Name: "test_delete_protected_memory_bytes", Help: testHelpPrometheus},
		perDeviceLabels,
	)
	accountingTimeUs := clientprom.NewGaugeVec(
		clientprom.GaugeOpts{Name: "test_delete_accounting_time_us", Help: testHelpPrometheus},
		perDeviceLabels,
	)
	gmp := &GpuMetricsProvider{
		Requests:             testGaugeVec("test_requests", containerLabels),
		Limits:               testGaugeVec("test_limits", containerLabels),
		MemoryBytes:          testGaugeVec("test_memory_bytes", perDeviceLabels),
		MemoryTotalBytes:     testGaugeVec("test_memory_total_bytes", perDeviceLabels),
		MemoryFootprint:      testGaugeVec("test_memory_footprint", perDeviceLabels),
		SmUtil:               testCounterVec("test_sm_util", perDeviceLabels),
		MemoryUtil:           testCounterVec("test_memory_util", perDeviceLabels),
		EncUtil:              testCounterVec("test_enc_util", perDeviceLabels),
		DecUtil:              testCounterVec("test_dec_util", perDeviceLabels),
		OfaUtil:              testCounterVec("test_ofa_util", perDeviceLabels),
		JpgUtil:              testCounterVec("test_jpg_util", perDeviceLabels),
		ProtectedMemoryBytes: protectedMemoryBytes,
		AccountingGpuUtil:    testGaugeVec("test_accounting_gpu_util", perDeviceLabels),
		AccountingMemUtil:    testGaugeVec("test_accounting_mem_util", perDeviceLabels),
		AccountingMaxMemoryBytes: clientprom.NewGaugeVec(
			clientprom.GaugeOpts{Name: "test_accounting_max_memory_bytes", Help: testHelpPrometheus},
			perDeviceLabels,
		),
		AccountingTimeUs: accountingTimeUs,
		AccountingStartTimeUs: clientprom.NewGaugeVec(
			clientprom.GaugeOpts{Name: "test_accounting_start_time_us", Help: testHelpPrometheus},
			perDeviceLabels,
		),
		AccountingIsRunning: testGaugeVec("test_accounting_is_running", perDeviceLabels),
		fingerprintsByGauge: map[*clientprom.GaugeVec]map[uint64]bool{
			protectedMemoryBytes: make(map[uint64]bool),
			accountingTimeUs:     make(map[uint64]bool),
		},
	}
	labels := []string{
		testNodeNamePrometheus,
		testNamespacePrometheus,
		testPodNamePrometheus,
		testContainerNamePrometheus,
		testContainerIDPrometheus,
		model.K8sResource.String(),
		testGpuUUIDPrometheus,
		testModelNamePrometheus,
	}
	fp := value.Fingerprint(labels)
	gmp.fingerprintsByGauge[protectedMemoryBytes][fp] = true
	gmp.fingerprintsByGauge[accountingTimeUs][fp] = true

	gmp.DeleteValues(nil, []model.LabelFingerprint{{Labels: labels, Fingerprint: fp}})

	if gmp.fingerprintsByGauge[protectedMemoryBytes][fp] {
		t.Fatalf("fingerprint %d was not deleted", fp)
	}
	if gmp.fingerprintsByGauge[accountingTimeUs][fp] {
		t.Fatalf("second gauge fingerprint %d was not deleted", fp)
	}
}

func TestZeroValuesClearsCurrentPerDeviceGaugesOnly(t *testing.T) {
	containerLabels := []string{
		LabelNode,
		LabelNamespace,
		LabelPod,
		LabelContainer,
		LabelContainerId,
		LabelGpuAllocationType,
	}
	perDeviceLabels := append(append([]string{}, containerLabels...), LabelGpuUuid, LabelGpuModel)

	gmp := &GpuMetricsProvider{
		Requests:                 testGaugeVec("test_zero_requests", containerLabels),
		Limits:                   testGaugeVec("test_zero_limits", containerLabels),
		MemoryBytes:              testGaugeVec("test_zero_memory_bytes", perDeviceLabels),
		MemoryTotalBytes:         testGaugeVec("test_zero_memory_total_bytes", perDeviceLabels),
		MemoryFootprint:          testGaugeVec("test_zero_memory_footprint", perDeviceLabels),
		ProtectedMemoryBytes:     testGaugeVec("test_zero_protected_memory_bytes", perDeviceLabels),
		AccountingGpuUtil:        testGaugeVec("test_zero_accounting_gpu_util", perDeviceLabels),
		AccountingMemUtil:        testGaugeVec("test_zero_accounting_mem_util", perDeviceLabels),
		AccountingMaxMemoryBytes: testGaugeVec("test_zero_accounting_max_memory_bytes", perDeviceLabels),
		AccountingTimeUs:         testGaugeVec("test_zero_accounting_time_us", perDeviceLabels),
		AccountingStartTimeUs:    testGaugeVec("test_zero_accounting_start_time_us", perDeviceLabels),
		AccountingIsRunning:      testGaugeVec("test_zero_accounting_is_running", perDeviceLabels),
	}
	labels := []string{
		testNodeNamePrometheus,
		testNamespacePrometheus,
		testPodNamePrometheus,
		testContainerNamePrometheus,
		testContainerIDPrometheus,
		model.K8sResource.String(),
		testGpuUUIDPrometheus,
		testModelNamePrometheus,
	}

	SetValue(gmp.Requests, containerLabels, 1)
	SetValue(gmp.Limits, containerLabels, 2)
	SetValue(gmp.MemoryBytes, labels, 3)
	SetValue(gmp.MemoryTotalBytes, labels, 4)
	SetValue(gmp.MemoryFootprint, labels, 5)
	SetValue(gmp.ProtectedMemoryBytes, labels, 6)
	SetValue(gmp.AccountingGpuUtil, labels, 7)
	SetValue(gmp.AccountingMemUtil, labels, 8)
	SetValue(gmp.AccountingMaxMemoryBytes, labels, 9)
	SetValue(gmp.AccountingTimeUs, labels, 10)
	SetValue(gmp.AccountingStartTimeUs, labels, 11)
	SetValue(gmp.AccountingIsRunning, labels, 1)

	gmp.ZeroValues([]model.LabelFingerprint{{Labels: labels, Fingerprint: value.Fingerprint(labels)}})

	for name, metric := range map[string]clientprom.Metric{
		"MemoryBytes":          gmp.MemoryBytes.WithLabelValues(labels...),
		"MemoryFootprint":      gmp.MemoryFootprint.WithLabelValues(labels...),
		"ProtectedMemoryBytes": gmp.ProtectedMemoryBytes.WithLabelValues(labels...),
	} {
		if got := gaugeValue(t, metric); got != 0 {
			t.Fatalf("%s = %v, want 0", name, got)
		}
	}
	for name, test := range map[string]struct {
		metric clientprom.Metric
		want   float64
	}{
		"Requests":         {gmp.Requests.WithLabelValues(containerLabels...), 1},
		"Limits":           {gmp.Limits.WithLabelValues(containerLabels...), 2},
		"MemoryTotalBytes": {gmp.MemoryTotalBytes.WithLabelValues(labels...), 4},
	} {
		if got := gaugeValue(t, test.metric); got != test.want {
			t.Fatalf("%s = %v, want %v", name, got, test.want)
		}
	}
}

func TestSetMemoryValuesDoesNotResurrectZeroedContainer(t *testing.T) {
	perDeviceLabels := []string{
		LabelNode,
		LabelNamespace,
		LabelPod,
		LabelContainer,
		LabelContainerId,
		LabelGpuAllocationType,
		LabelGpuUuid,
		LabelGpuModel,
	}
	protectedMemoryBytes := clientprom.NewGaugeVec(
		clientprom.GaugeOpts{Name: "test_guarded_protected_memory_bytes", Help: testHelpPrometheus},
		perDeviceLabels,
	)
	gmp := &GpuMetricsProvider{
		MemoryBytes:          testGaugeVec("test_guarded_memory_bytes", perDeviceLabels),
		MemoryFootprint:      testGaugeVec("test_guarded_memory_footprint", perDeviceLabels),
		ProtectedMemoryBytes: protectedMemoryBytes,
		fingerprintsByGauge: map[*clientprom.GaugeVec]map[uint64]bool{
			protectedMemoryBytes: make(map[uint64]bool),
		},
	}
	labels := []string{
		testNodeNamePrometheus,
		testNamespacePrometheus,
		testPodNamePrometheus,
		testContainerNamePrometheus,
		testContainerIDPrometheus,
		model.K8sResource.String(),
		testGpuUUIDPrometheus,
		testModelNamePrometheus,
	}
	fp := value.Fingerprint(labels)

	gmp.SetMemoryValues(labels, fp, 512, 128, 25, true, true, true)
	gmp.ZeroValues([]model.LabelFingerprint{{Labels: labels, Fingerprint: fp}})
	memory := gmp.MemoryBytes.WithLabelValues(labels...)
	footprint := gmp.MemoryFootprint.WithLabelValues(labels...)
	protected := gmp.ProtectedMemoryBytes.WithLabelValues(labels...)
	gmp.DeleteMemoryUsage(labels, fp)
	gmp.DeleteProtectedMemoryUsage(labels, fp)
	if gmp.MemoryBytes.WithLabelValues(labels...) != memory ||
		gmp.MemoryFootprint.WithLabelValues(labels...) != footprint ||
		gmp.ProtectedMemoryBytes.WithLabelValues(labels...) != protected {
		t.Fatal("reconciliation removed zeroed memory series for a finished container")
	}
	gmp.SetMemoryValues(labels, fp, 256, 64, 12.5, true, true, true)

	for name, metric := range map[string]clientprom.Metric{
		"MemoryBytes":          gmp.MemoryBytes.WithLabelValues(labels...),
		"MemoryFootprint":      gmp.MemoryFootprint.WithLabelValues(labels...),
		"ProtectedMemoryBytes": gmp.ProtectedMemoryBytes.WithLabelValues(labels...),
	} {
		if got := gaugeValue(t, metric); got != 0 {
			t.Fatalf("%s = %v, want 0", name, got)
		}
	}
}

func TestSetMemoryValuesDeletesProtectedMemoryWhenUnknown(t *testing.T) {
	perDeviceLabels := []string{
		LabelNode,
		LabelNamespace,
		LabelPod,
		LabelContainer,
		LabelContainerId,
		LabelGpuAllocationType,
		LabelGpuUuid,
		LabelGpuModel,
	}
	protectedMemoryBytes := clientprom.NewGaugeVec(
		clientprom.GaugeOpts{Name: "test_unknown_protected_memory_bytes", Help: testHelpPrometheus},
		perDeviceLabels,
	)
	gmp := &GpuMetricsProvider{
		MemoryBytes:          testGaugeVec("test_unknown_memory_bytes", perDeviceLabels),
		MemoryFootprint:      testGaugeVec("test_unknown_memory_footprint", perDeviceLabels),
		ProtectedMemoryBytes: protectedMemoryBytes,
		fingerprintsByGauge: map[*clientprom.GaugeVec]map[uint64]bool{
			protectedMemoryBytes: make(map[uint64]bool),
		},
	}
	labels := []string{
		testNodeNamePrometheus,
		testNamespacePrometheus,
		testPodNamePrometheus,
		testContainerNamePrometheus,
		testContainerIDPrometheus,
		model.K8sResource.String(),
		testGpuUUIDPrometheus,
		testModelNamePrometheus,
	}
	fp := value.Fingerprint(labels)
	gatherCount := func(vec *clientprom.GaugeVec) int {
		t.Helper()
		reg := clientprom.NewRegistry()
		reg.MustRegister(vec)
		families, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, family := range families {
			count += len(family.GetMetric())
		}
		return count
	}

	gmp.SetMemoryValues(labels, fp, 512, 128, 25, true, true, true)
	if got := gaugeValue(t, protectedMemoryBytes.WithLabelValues(labels...)); got != 128 {
		t.Fatalf("ProtectedMemoryBytes = %v, want 128", got)
	}

	gmp.SetMemoryValues(labels, fp, 512, 0, 25, true, true, false)
	if got := gatherCount(protectedMemoryBytes); got != 0 {
		t.Fatalf("ProtectedMemoryBytes series count when unknown = %d, want 0", got)
	}

	gmp.SetMemoryValues(labels, fp, 512, 0, 25, true, true, true)
	if got := gatherCount(protectedMemoryBytes); got != 1 {
		t.Fatalf("ProtectedMemoryBytes series count after recovery = %d, want 1", got)
	}
	if got := gaugeValue(t, protectedMemoryBytes.WithLabelValues(labels...)); got != 0 {
		t.Fatalf("ProtectedMemoryBytes after recovery to zero = %v, want 0", got)
	}
}

func TestSetMemoryValuesOmitsFootprintWhenDenominatorUnknown(t *testing.T) {
	perDeviceLabels := []string{
		LabelNode,
		LabelNamespace,
		LabelPod,
		LabelContainer,
		LabelContainerId,
		LabelGpuAllocationType,
		LabelGpuUuid,
		LabelGpuModel,
	}
	gmp := &GpuMetricsProvider{
		MemoryBytes:          testGaugeVec("test_unknown_fp_memory_bytes", perDeviceLabels),
		MemoryFootprint:      testGaugeVec("test_unknown_fp_memory_footprint", perDeviceLabels),
		ProtectedMemoryBytes: testGaugeVec("test_unknown_fp_protected_memory_bytes", perDeviceLabels),
	}
	labels := []string{
		testNodeNamePrometheus,
		testNamespacePrometheus,
		testPodNamePrometheus,
		testContainerNamePrometheus,
		testContainerIDPrometheus,
		model.K8sResource.String(),
		testGpuUUIDPrometheus,
		testModelNamePrometheus,
	}
	fp := value.Fingerprint(labels)

	gmp.SetMemoryValues(labels, fp, 512, 0, 0, true, false, false)
	if got := gaugeValue(t, gmp.MemoryBytes.WithLabelValues(labels...)); got != 512 {
		t.Fatalf("MemoryBytes = %v, want 512", got)
	}
	reg := clientprom.NewRegistry()
	reg.MustRegister(gmp.MemoryFootprint)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	if len(families) != 0 {
		t.Fatalf("MemoryFootprint families = %d, want 0 when footprint unknown", len(families))
	}
}

func gaugeValue(t *testing.T, metric clientprom.Metric) float64 {
	t.Helper()

	var m dto.Metric
	if err := metric.Write(&m); err != nil {
		t.Fatalf("write metric: %v", err)
	}
	if m.Gauge == nil {
		t.Fatalf("metric is not a gauge")
	}
	return m.GetGauge().GetValue()
}

func counterValue(t *testing.T, metric clientprom.Metric) float64 {
	t.Helper()

	var m dto.Metric
	if err := metric.Write(&m); err != nil {
		t.Fatalf("write metric: %v", err)
	}
	if m.Counter == nil {
		t.Fatalf("metric is not a counter")
	}
	return m.GetCounter().GetValue()
}

func testGaugeVec(name string, labels []string) *clientprom.GaugeVec {
	return clientprom.NewGaugeVec(clientprom.GaugeOpts{Name: name, Help: testHelpPrometheus}, labels)
}

func testCounterVec(name string, labels []string) *clientprom.CounterVec {
	return clientprom.NewCounterVec(clientprom.CounterOpts{Name: name, Help: testHelpPrometheus}, labels)
}

func TestNewGpuMetricsProviderAndListenAndServeLifecycle(t *testing.T) {
	RegisterBuildInfo()
	gmp := NewGpuMetricsProvider()
	createdAt := time.Unix(1700000000, 0).UTC()
	gmp.DeviceCollector.Update(&DeviceSnapshot{
		Devices: []DeviceTelemetry{
			{
				Node:             testNodeNamePrometheus,
				GpuUuid:          testGpuUUIDPrometheus,
				GpuModel:         testModelNamePrometheus,
				MemoryTotalBytes: ValidFloat64(16 * 1024 * 1024 * 1024),
				XidErrors: []XidErrorCount{
					{Xid: "79", Count: 1, CreatedTimestamp: createdAt},
				},
			},
		},
	})

	AddValue(gmp.SmUtil, []string{
		testNodeNamePrometheus,
		testNamespacePrometheus,
		testPodNamePrometheus,
		testContainerNamePrometheus,
		testContainerIDPrometheus,
		model.K8sResource.String(),
		testGpuUUIDPrometheus,
		testModelNamePrometheus,
	}, 42)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen ephemeral port: %v", err)
	}
	port := uint64(ln.Addr().(*net.TCPAddr).Port)
	_ = ln.Close()

	cfg := &config.Config{
		ExporterPort:     port,
		ExporterEndpoint: "/metrics",
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- gmp.ListenAndServe(ctx, cfg)
	}()

	url := "http://127.0.0.1:" + strconv.FormatUint(port, 10) + "/metrics"
	var body string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, reqErr := http.Get(url) //nolint:gosec
		if reqErr == nil {
			raw, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr == nil && resp.StatusCode == http.StatusOK {
				body = string(raw)
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(body, MetricDeviceMemoryTotalBytesName) ||
		!strings.Contains(body, "kubex_gpu_process_exporter_build_info") {
		t.Fatalf("scraped /metrics missing expected series; len=%d", len(body))
	}

	// Verify OpenMetrics 1.0.0 content negotiation works without emitting synthetic *_created
	// lines that would double counter series cardinality across the registry.
	omReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("NewRequest OpenMetrics: %v", err)
	}
	omReq.Header.Set("Accept", "application/openmetrics-text;version=1.0.0;escaping=allow-utf-8,*/*;q=0.1")
	omResp, err := http.DefaultClient.Do(omReq)
	if err != nil {
		t.Fatalf("OpenMetrics scrape failed: %v", err)
	}
	omRaw, err := io.ReadAll(omResp.Body)
	_ = omResp.Body.Close()
	if err != nil {
		t.Fatalf("read OpenMetrics body: %v", err)
	}
	omContentType := omResp.Header.Get("Content-Type")
	if !strings.HasPrefix(omContentType, "application/openmetrics-text") {
		t.Fatalf("OpenMetrics Content-Type = %q, want application/openmetrics-text...", omContentType)
	}
	omBody := string(omRaw)
	if !strings.Contains(omBody, "kubex_gpu_device_xid_errors_total{") ||
		!strings.Contains(omBody, MetricSmUtilName) ||
		!strings.Contains(omBody, "# EOF") {
		t.Fatalf("OpenMetrics body missing counter series or # EOF:\n%s", omBody)
	}
	if strings.Contains(omBody, "_created{") || strings.Contains(omBody, "_created ") {
		t.Fatalf("OpenMetrics body unexpectedly emitted synthetic *_created series:\n%s", omBody)
	}

	cancel()
	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			t.Fatalf("ListenAndServe shutdown error = %v", serveErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ListenAndServe did not shut down within 3s")
	}
}
