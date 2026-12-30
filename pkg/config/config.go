// SPDX-License-Identifier: Apache-2.0

// Package config maintains the runtime configuration of this exporter
package config

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/densify-dev/gpu-process-exporter/pkg/value"
)

const (
	NodeNameEnvVar                    = "NODE_NAME"
	HostProcMountPointEnvVar          = "HOST_PROC_MOUNT_POINT"
	DefaultHostProcMountPoint         = "/host/proc"
	DriverPollIntervalEnvVar          = "DRIVER_POLL_INTERVAL"
	DefaultDriverPollInterval         = time.Second
	ScrapeIntervalEnvVar              = "SCRAPE_INTERVAL"
	DefaultScrapeInterval             = 60 * time.Second
	ExporterEndpointEnvVar            = "EXPORTER_ENDPOINT"
	DefaultExporterEndpoint           = "/metrics"
	ExporterPortEnvVar                = "EXPORTER_PORT"
	DefaultExporterPort               = uint64(9494)
	ReportZeroMediaUtilizationEnvVar  = "REPORT_ZERO_MEDIA_UTILIZATION"
	DefaultReportZeroMediaUtilization = false
	CollectDeviceMetricsEnvVar        = "COLLECT_DEVICE_METRICS"
	DefaultCollectDeviceMetrics       = true
	CollectGpmMetricsEnvVar           = "COLLECT_GPM_METRICS"
	DefaultCollectGpmMetrics          = true
	DeviceMetricsPollIntervalEnvVar   = "DEVICE_METRICS_POLL_INTERVAL"
	DefaultDeviceMetricsPollInterval  = 5 * time.Second
	minAllowedPort                    = uint64(1024)
	maxAllowedPort                    = uint64(65535)
)

type Config struct {
	NodeName                   string
	HostProcMountPoint         string
	DriverPollInterval         time.Duration
	ScrapeInterval             time.Duration
	ExporterEndpoint           string
	ExporterPort               uint64
	ReportZeroMediaUtilization bool
	CollectDeviceMetrics       bool
	CollectGpmMetrics          bool
	DeviceMetricsPollInterval  time.Duration
}

var config *Config
var configErr error

var configOnce sync.Once

func New() (*Config, error) {
	configOnce.Do(func() {
		config, configErr = loadConfig(value.EnvProvider())
	})
	return config, configErr
}

func loadConfig(provider value.Provider) (*Config, error) {
	nodeName, err := value.ParseValue[string](provider, NodeNameEnvVar)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", NodeNameEnvVar, err)
	}
	hostProcMountPoint := value.ParseValueOrDefault[string](
		provider,
		HostProcMountPointEnvVar,
		DefaultHostProcMountPoint,
	)
	driverPollInterval := value.ParseValueOrDefault[time.Duration](
		provider,
		DriverPollIntervalEnvVar,
		DefaultDriverPollInterval,
	)
	scrapeInterval := value.ParseValueOrDefault[time.Duration](provider, ScrapeIntervalEnvVar, DefaultScrapeInterval)
	exporterEndpoint := value.ParseValueOrDefault[string](provider, ExporterEndpointEnvVar, DefaultExporterEndpoint)
	exporterPort := value.ParseValueOrDefault[uint64](provider, ExporterPortEnvVar, DefaultExporterPort)
	reportZeroMediaUtilization := value.ParseValueOrDefault[bool](
		provider,
		ReportZeroMediaUtilizationEnvVar,
		DefaultReportZeroMediaUtilization,
	)
	collectDeviceMetrics := value.ParseValueOrDefault[bool](
		provider,
		CollectDeviceMetricsEnvVar,
		DefaultCollectDeviceMetrics,
	)
	collectGpmMetrics := value.ParseValueOrDefault[bool](
		provider,
		CollectGpmMetricsEnvVar,
		DefaultCollectGpmMetrics,
	)
	if err := validateIntervals(driverPollInterval, scrapeInterval); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	deviceMetricsPollInterval, err := parseDeviceMetricsPollInterval(
		provider,
		driverPollInterval,
		collectDeviceMetrics,
	)
	if err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	if err := validateExporterPort(exporterPort); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return &Config{
		NodeName:                   nodeName,
		HostProcMountPoint:         hostProcMountPoint,
		DriverPollInterval:         driverPollInterval,
		ScrapeInterval:             scrapeInterval,
		ExporterEndpoint:           exporterEndpoint,
		ExporterPort:               exporterPort,
		ReportZeroMediaUtilization: reportZeroMediaUtilization,
		CollectDeviceMetrics:       collectDeviceMetrics,
		CollectGpmMetrics:          collectGpmMetrics,
		DeviceMetricsPollInterval:  deviceMetricsPollInterval,
	}, nil
}

func parseDeviceMetricsPollInterval(
	provider value.Provider,
	driverPollInterval time.Duration,
	collectDeviceMetrics bool,
) (time.Duration, error) {
	raw := strings.TrimSpace(provider.GetValue(DeviceMetricsPollIntervalEnvVar))
	if raw == value.Empty {
		return max(DefaultDeviceMetricsPollInterval, driverPollInterval), nil
	}
	interval, err := value.Parse[time.Duration](raw)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", DeviceMetricsPollIntervalEnvVar, err)
	}
	if collectDeviceMetrics {
		if err := validateDeviceMetricsPollInterval(driverPollInterval, interval); err != nil {
			return 0, err
		}
	}
	return interval, nil
}

func validateDeviceMetricsPollInterval(driverPollInterval, deviceMetricsPollInterval time.Duration) error {
	if deviceMetricsPollInterval <= 0 {
		return fmt.Errorf("%s must be > 0, got %v", DeviceMetricsPollIntervalEnvVar, deviceMetricsPollInterval)
	}
	if deviceMetricsPollInterval < driverPollInterval {
		return fmt.Errorf(
			"%s (%v) must be >= %s (%v)",
			DeviceMetricsPollIntervalEnvVar,
			deviceMetricsPollInterval,
			DriverPollIntervalEnvVar,
			driverPollInterval,
		)
	}
	return nil
}

func validateIntervals(driverPollInterval, scrapeInterval time.Duration) error {
	if driverPollInterval <= 0 {
		return fmt.Errorf("%s must be > 0, got %v", DriverPollIntervalEnvVar, driverPollInterval)
	}
	if scrapeInterval <= 0 {
		return fmt.Errorf("%s must be > 0, got %v", ScrapeIntervalEnvVar, scrapeInterval)
	}
	if scrapeInterval%driverPollInterval != 0 {
		return fmt.Errorf(
			"%s (%v) must be an exact multiple of %s (%v)",
			ScrapeIntervalEnvVar,
			scrapeInterval,
			DriverPollIntervalEnvVar,
			driverPollInterval,
		)
	}
	return nil
}

var (
	portRange = fmt.Sprintf("between %d and %d", minAllowedPort, maxAllowedPort)
)

func validateExporterPort(exporterPort uint64) error {
	if exporterPort < minAllowedPort || exporterPort > maxAllowedPort {
		return fmt.Errorf("%s must be %s, got %d", ExporterPortEnvVar, portRange, exporterPort)
	}
	return nil
}
