// SPDX-License-Identifier: Apache-2.0

package model

import (
	"sync"
	"testing"

	"github.com/densify-dev/gpu-process-exporter/pkg/value"
	"k8s.io/apimachinery/pkg/types"
)

const (
	testContainerID   = "container-id"
	testNodeName      = "node-a"
	testNamespace     = "ns-a"
	testPodName       = "pod-a"
	testContainerName = "ctr-a"
	testGpuUUID       = "gpu-a"
	testModelName     = "model-a"
)

func TestGpuAllocationTypeString(t *testing.T) {
	if got := K8sResource.String(); got != "K8sResource" {
		t.Fatalf("K8sResource.String() = %q, want %q", got, "K8sResource")
	}
	if got := KaiScheduler.String(); got != "KaiScheduler" {
		t.Fatalf("KaiScheduler.String() = %q, want %q", got, "KaiScheduler")
	}
}

func TestGpuContainerKeyString(t *testing.T) {
	key := &GpuContainerKey{PodUid: types.UID("pod-uid"), ContainerId: testContainerID}
	if got := key.String(); got != "pod-uid/container-id" {
		t.Fatalf("GpuContainerKey.String() = %q, want %q", got, "pod-uid/container-id")
	}

	var nilKey *GpuContainerKey
	if got := nilKey.String(); got != "" {
		t.Fatalf("nil GpuContainerKey.String() = %q, want empty string", got)
	}
}

func TestGpuContainerLabelHelpers(t *testing.T) {
	gc := &GpuContainer{
		GpuContainerKey: &GpuContainerKey{ContainerId: testContainerID},
		NodeName:        testNodeName,
		Namespace:       testNamespace,
		PodName:         testPodName,
		ContainerName:   testContainerName,
		DeviceLabels: map[string]*DeviceModelFingerprint{
			testGpuUUID: {ModelName: testModelName},
			"gpu-b":     {ModelName: "model-b"},
		},
	}

	containerLabels := gc.GetContainerLabels()
	wantContainerLabels := []string{
		testNodeName,
		testNamespace,
		testPodName,
		testContainerName,
		testContainerID,
		K8sResource.String(),
	}
	if !equalStrings(containerLabels, wantContainerLabels) {
		t.Fatalf("GetContainerLabels() = %v, want %v", containerLabels, wantContainerLabels)
	}

	perDeviceLabels := gc.GetPerDeviceLabels(testGpuUUID)
	wantPerDeviceLabels := []string{
		testNodeName,
		testNamespace,
		testPodName,
		testContainerName,
		testContainerID,
		K8sResource.String(),
		testGpuUUID,
		testModelName,
	}
	if !equalStrings(perDeviceLabels, wantPerDeviceLabels) {
		t.Fatalf("GetPerDeviceLabels() = %v, want %v", perDeviceLabels, wantPerDeviceLabels)
	}
	gc.DeviceLabels[testGpuUUID].ConditionallySet(testGpuUUID, testModelName, containerLabels)
	if !equalStrings(gc.DeviceLabels[testGpuUUID].PerDeviceLabels, wantPerDeviceLabels) {
		t.Fatalf(
			"ConditionallySet() after GetPerDeviceLabels() = %v, want %v",
			gc.DeviceLabels[testGpuUUID].PerDeviceLabels,
			wantPerDeviceLabels,
		)
	}
	if got := gc.DeviceLabels[testGpuUUID].Fingerprint; got != value.Fingerprint(wantPerDeviceLabels) {
		t.Fatalf("Fingerprint = %d, want %d", got, value.Fingerprint(wantPerDeviceLabels))
	}

	all := gc.GetAllPerDeviceLabels()
	if len(all) != 2 {
		t.Fatalf("len(GetAllPerDeviceLabels()) = %d, want 2", len(all))
	}
}

func TestGpuContainerCalculateK8sResource(t *testing.T) {
	request := int64(2)
	limit := int64(3)
	gc := &GpuContainer{
		GpuRequest: &request,
		GpuLimit:   &limit,
	}
	devInfo := &DeviceInfo{TotalMemory: 16 * MiB}

	requests, limits, totalMemory, err := gc.calculate(devInfo)
	if err != nil {
		t.Fatalf("calculate() error = %v, want nil", err)
	}
	if requests != 2 || limits != 3 {
		t.Fatalf("calculate() requests/limits = %v/%v, want 2/3", requests, limits)
	}
	if totalMemory != float64(16*MiB) {
		t.Fatalf("calculate() totalMemory = %v, want %d", totalMemory, 16*MiB)
	}
}

func TestGpuContainerCalculateKaiFraction(t *testing.T) {
	fraction := 0.25
	numDevices := uint64(2)
	gc := &GpuContainer{
		GpuFraction:   &fraction,
		GPUNumDevices: &numDevices,
	}
	devInfo := &DeviceInfo{TotalMemory: 16 * MiB}

	requests, limits, totalMemory, err := gc.calculate(devInfo)
	if err != nil {
		t.Fatalf("calculate() error = %v, want nil", err)
	}
	if requests != 0.5 || limits != 0.5 {
		t.Fatalf("calculate() requests/limits = %v/%v, want 0.5/0.5", requests, limits)
	}
	if totalMemory != float64(4*MiB) {
		t.Fatalf("calculate() totalMemory = %v, want %d", totalMemory, 4*MiB)
	}
}

func TestGpuContainerCalculateKaiMemory(t *testing.T) {
	memory := uint64(4096)
	numDevices := uint64(2)
	gc := &GpuContainer{
		GpuMemory:     &memory,
		GPUNumDevices: &numDevices,
	}
	devInfo := &DeviceInfo{TotalMemory: 16384 * MiB}

	requests, limits, totalMemory, err := gc.calculate(devInfo)
	if err != nil {
		t.Fatalf("calculate() error = %v, want nil", err)
	}
	if requests != 0.5 || limits != 0.5 {
		t.Fatalf("calculate() requests/limits = %v/%v, want 0.5/0.5", requests, limits)
	}
	if totalMemory != float64(4096*MiB) {
		t.Fatalf("calculate() totalMemory = %v, want %d", totalMemory, 4096*MiB)
	}
}

func TestGpuContainerCalculateErrors(t *testing.T) {
	if _, _, _, err := (*GpuContainer)(nil).calculate(&DeviceInfo{TotalMemory: 1}); err == nil {
		t.Fatal("nil GpuContainer calculate() error = nil, want error")
	}
	if _, _, _, err := (&GpuContainer{}).calculate(nil); err == nil {
		t.Fatal("nil DeviceInfo calculate() error = nil, want error")
	}
	if _, _, _, err := (&GpuContainer{}).calculate(&DeviceInfo{}); err == nil {
		t.Fatal("zero total memory calculate() error = nil, want error")
	}
	if _, _, _, err := (&GpuContainer{}).calculate(&DeviceInfo{TotalMemory: 1}); err == nil {
		t.Fatal("missing allocation calculate() error = nil, want error")
	}
}

func TestGetCalculatedValuesCachesUnchangedAndRefreshesOnSameUuidCapacityTransitions(t *testing.T) {
	fraction := 0.5
	gc := &GpuContainer{GpuFraction: &fraction}

	first := gc.GetCalculatedValues(&DeviceInfo{Uuid: testGpuUUID, TotalMemory: 8 * MiB})
	if first == nil {
		t.Fatal("first GetCalculatedValues() = nil, want value")
	}
	// Identical (Uuid, TotalMemory) returns the cached pointer without recalculation.
	second := gc.GetCalculatedValues(&DeviceInfo{Uuid: testGpuUUID, TotalMemory: 8 * MiB})
	if second != first {
		t.Fatal("GetCalculatedValues() did not return cached pointer when capacity was unchanged")
	}

	// Same UUID transitioning known (8 MiB) -> unavailable (0) -> recovered (16 MiB) must refresh.
	if unavailable := gc.GetCalculatedValues(&DeviceInfo{Uuid: testGpuUUID, TotalMemory: 0}); unavailable != nil {
		t.Fatalf("KAI GetCalculatedValues() after capacity became 0 = %+v, want nil", unavailable)
	}
	recovered := gc.GetCalculatedValues(&DeviceInfo{Uuid: testGpuUUID, TotalMemory: 16 * MiB})
	if recovered == nil || recovered.TotalMemory != float64(8*MiB) {
		t.Fatalf("KAI GetCalculatedValues() after capacity change to 16 MiB = %+v, want TotalMemory=%d", recovered, 8*MiB)
	}

	// Whole-GPU K8sResource preserves Requests/Limits across known -> unavailable -> recovered while clearing TotalMemory.
	req, lim := int64(1), int64(2)
	k8sCtr := &GpuContainer{GpuRequest: &req, GpuLimit: &lim}
	if known := k8sCtr.GetCalculatedValues(&DeviceInfo{Uuid: testGpuUUID, TotalMemory: 8 * MiB}); known == nil ||
		known.TotalMemory != float64(8*MiB) {
		t.Fatalf("K8sResource known = %+v, want TotalMemory=%d", known, 8*MiB)
	}
	restricted := k8sCtr.GetCalculatedValues(&DeviceInfo{Uuid: testGpuUUID, TotalMemory: 0})
	if restricted == nil || restricted.Requests != 1 || restricted.Limits != 2 || restricted.TotalMemory != 0 {
		t.Fatalf("K8sResource restricted after known = %+v, want {1 2 0}", restricted)
	}
	k8sRecovered := k8sCtr.GetCalculatedValues(&DeviceInfo{Uuid: testGpuUUID, TotalMemory: 16 * MiB})
	if k8sRecovered == nil || k8sRecovered.Requests != 1 || k8sRecovered.Limits != 2 ||
		k8sRecovered.TotalMemory != float64(16*MiB) {
		t.Fatalf("K8sResource recovered = %+v, want {1 2 %d}", k8sRecovered, 16*MiB)
	}
}

func TestGpuContainerCalculateK8sResourceWithUnknownCapacityAndRecovery(t *testing.T) {
	request := int64(1)
	limit := int64(2)
	gc := &GpuContainer{
		GpuRequest: &request,
		GpuLimit:   &limit,
	}

	unknown := gc.GetCalculatedValues(&DeviceInfo{TotalMemory: 0})
	if unknown == nil {
		t.Fatal("GetCalculatedValues() with unknown memory = nil, want requests/limits")
	}
	if unknown.Requests != 1 || unknown.Limits != 2 || unknown.TotalMemory != 0 {
		t.Fatalf("GetCalculatedValues() with unknown memory = %+v, want {1 2 0}", unknown)
	}

	recovered := gc.GetCalculatedValues(&DeviceInfo{TotalMemory: 16 * MiB})
	if recovered == nil {
		t.Fatal("GetCalculatedValues() after recovery = nil, want value")
	}
	if recovered.Requests != 1 || recovered.Limits != 2 || recovered.TotalMemory != float64(16*MiB) {
		t.Fatalf("GetCalculatedValues() after recovery = %+v, want {1 2 %d}", recovered, 16*MiB)
	}
}

func TestGpuContainerCalculateKaiFractionUnknownCapacityRecovers(t *testing.T) {
	fraction := 0.5
	gc := &GpuContainer{GpuFraction: &fraction}

	if got := gc.GetCalculatedValues(&DeviceInfo{TotalMemory: 0}); got != nil {
		t.Fatalf("GetCalculatedValues() for KAI fraction with unknown capacity = %+v, want nil", got)
	}
	recovered := gc.GetCalculatedValues(&DeviceInfo{TotalMemory: 8 * MiB})
	if recovered == nil {
		t.Fatal("GetCalculatedValues() after capacity recovery = nil, want value")
	}
	if recovered.Requests != 0.5 || recovered.Limits != 0.5 || recovered.TotalMemory != float64(4*MiB) {
		t.Fatalf("recovered = %+v, want {0.5 0.5 %d}", recovered, 4*MiB)
	}
}

func TestGetCalculatedValuesConcurrentReset(t *testing.T) {
	fraction := 0.5
	gc := &GpuContainer{GpuFraction: &fraction}
	devInfo := &DeviceInfo{TotalMemory: 8 * MiB}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if got := gc.GetCalculatedValues(devInfo); got == nil {
				t.Error("GetCalculatedValues() = nil, want value")
			}
		}()
		go func() {
			defer wg.Done()
			gc.ResetCalculatedValues()
		}()
	}
	wg.Wait()
}

func TestMultiGpuHeterogeneousAndRestrictedMigCalculatedValues(t *testing.T) {
	fraction := 0.5
	kaiCtr := &GpuContainer{GpuFraction: &fraction}

	gpu80 := &DeviceInfo{Uuid: "GPU-80G", TotalMemory: 80 * 1024 * MiB}
	gpuMigRestricted := &DeviceInfo{Uuid: "GPU-MIG-RESTRICTED", TotalMemory: 0}
	gpu16 := &DeviceInfo{Uuid: "GPU-16G", TotalMemory: 16 * 1024 * MiB}

	got80 := kaiCtr.GetCalculatedValues(gpu80)
	if got80 == nil || got80.TotalMemory != float64(40*1024*MiB) {
		t.Fatalf("GPU-80G KAI calculated = %+v, want TotalMemory=%d", got80, 40*1024*MiB)
	}
	// Restricted MIG GPU on the same container must NOT inherit GPU-80G's 80 GiB capacity!
	if gotMig := kaiCtr.GetCalculatedValues(gpuMigRestricted); gotMig != nil {
		t.Fatalf("GPU-MIG-RESTRICTED KAI calculated = %+v, want nil (no cross-GPU cache poisoning)", gotMig)
	}
	// Heterogeneous 16 GiB GPU on the same container must compute against 16 GiB, not 80 GiB!
	got16 := kaiCtr.GetCalculatedValues(gpu16)
	if got16 == nil || got16.TotalMemory != float64(8*1024*MiB) {
		t.Fatalf("GPU-16G KAI calculated = %+v, want TotalMemory=%d", got16, 8*1024*MiB)
	}

	// Same isolation for K8sResource container + dynamic recovery on restricted MIG GPU.
	limitOnly := int64(2)
	k8sCtr := &GpuContainer{GpuLimit: &limitOnly}
	k8s80 := k8sCtr.GetCalculatedValues(gpu80)
	if k8s80 == nil || k8s80.Requests != 2 || k8s80.Limits != 2 || k8s80.TotalMemory != float64(80*1024*MiB) {
		t.Fatalf("GPU-80G limit-only K8sResource = %+v", k8s80)
	}
	k8sMig := k8sCtr.GetCalculatedValues(gpuMigRestricted)
	if k8sMig == nil || k8sMig.TotalMemory != 0 {
		t.Fatalf("GPU-MIG-RESTRICTED K8sResource = %+v, want TotalMemory=0", k8sMig)
	}
	k8sMigRecovered := k8sCtr.GetCalculatedValues(&DeviceInfo{Uuid: "GPU-MIG-RESTRICTED", TotalMemory: 40 * 1024 * MiB})
	if k8sMigRecovered == nil || k8sMigRecovered.TotalMemory != float64(40*1024*MiB) {
		t.Fatalf("GPU-MIG-RESTRICTED recovered K8sResource = %+v, want TotalMemory=%d", k8sMigRecovered, 40*1024*MiB)
	}

	// KAI whole-device pod with GPUNumDevices only.
	numDevs := uint64(2)
	kaiWhole := &GpuContainer{GPUNumDevices: &numDevs}
	wholeVals := kaiWhole.GetCalculatedValues(gpu16)
	if wholeVals == nil || wholeVals.Requests != 2 || wholeVals.Limits != 2 ||
		wholeVals.TotalMemory != float64(16*1024*MiB) {
		t.Fatalf("GPUNumDevices-only KAI calculated = %+v", wholeVals)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
