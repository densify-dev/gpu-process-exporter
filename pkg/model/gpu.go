// SPDX-License-Identifier: Apache-2.0

package model

const (
	MiB = 1024 * 1024
)

type DeviceInfo struct {
	Uuid              string
	ModelName         string
	Index             int
	DriverVersion     string
	CudaDriverVersion string
	PciBusId          string
	Serial            string
	Architecture      string
	MigEnabled        bool
	// TotalMemory is reported by NVML in bytes. Zero means unknown or restricted.
	TotalMemory       uint64
	AccountingEnabled bool
}
