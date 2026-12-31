# GPU Process Exporter

GPU Process Exporter is a Kubex Prometheus exporter for Kubernetes nodes with NVIDIA GPUs. It reads per-process GPU data through NVIDIA Management Library, maps host PIDs back to Kubernetes pods and containers, and exposes container-labelled metrics.

The project is owned by Evenkeel Inc. d/b/a Kubex and licensed under Apache License 2.0. The first supported open-source release is `v1.1.0`. Earlier image tags are pre-open-source builds and are supported by Kubex but do not have their source open.

![GPU Process Exporter Grafana dashboard](grafana/gpu-process-exporter-dashboard.png)

## When to use it

Use this exporter when you want both per-container GPU attribution (`kubex_gpu_container_*`) and core DCGM-default physical GPU device telemetry (`kubex_gpu_device_*`) from a single lightweight NVML DaemonSet without deploying `nv-hostengine`. It is designed for Linux Kubernetes nodes running NVIDIA GPUs and a container runtime that exposes host process and container metadata to privileged DaemonSet pods.

With `COLLECT_DEVICE_METRICS=true` (the default), this exporter covers the enabled default metric set of DCGM Exporter (`4.8.4` default/DCP, `4.9.0`, and `4.10.0`), except `DCGM_FI_DEV_VGPU_LICENSE_STATUS` (intentionally omitted hypervisor vGPU license state) and architecture/mode-scoped gaps noted below. Keep DCGM Exporter alongside it only when you need per-metric fallback for MIG slice-level telemetry, pre-Hopper/Ada DCP profiling fields (`gr_engine_active`, `tensor_active`, `dram_active` on Volta/Turing/Ampere/Ada), or non-default diagnostic DCGM fields.

## Assumptions

- NVIDIA GPU nodes with NVML available on the host.
- Linux nodes.
- Kubernetes pods and containers visible through the host `/proc` tree.
- A deployment model that can mount host paths and run with the permissions needed to inspect host processes.
- Container IDs that can be resolved from cgroup data under the mounted host `/proc` tree.

## Helm

Helm is the easiest way to use this exporter. [Get the chart here](https://github.com/densify-dev/helm-charts/tree/master/charts/gpu-process-exporter).

## Configuration

| Variable | Default | Required | Description |
| --- | --- | --- | --- |
| `NODE_NAME` | none | yes | Kubernetes node name to use in metric labels and pod lookups. |
| `HOST_PROC_MOUNT_POINT` | `/host/proc` | no | Host `/proc` mount inside the exporter container. |
| `DRIVER_POLL_INTERVAL` | `1s` | no | How often the exporter polls NVML. |
| `SCRAPE_INTERVAL` | `60s` | no | Exporter's expected matching interval for Prometheus scrapes. It does not configure Prometheus and must be a multiple of `DRIVER_POLL_INTERVAL`. |
| `EXPORTER_ENDPOINT` | `/metrics` | no | HTTP path for Prometheus metrics. |
| `EXPORTER_PORT` | `9494` | no | Metrics port. Must be between 1024 and 65535. |
| `REPORT_ZERO_MEDIA_UTILIZATION` | `false` | no | Report zero utilization counters for media engines (`enc`, `dec`, `ofa`, `jpg`) when NVML utilization queries succeed for an idle process. |
| `COLLECT_DEVICE_METRICS` | `true` | no | Collect DCGM-default physical GPU device telemetry (`kubex_gpu_device_*`). When `false`, `kubex_gpu_device_memory_total_bytes` (with slow-tier validity refreshes) and `kubex_gpu_container_*` collection remain active (including `GetSamples`-bracketed container utilization and MPS/Confidential Compute attribution). |
| `COLLECT_GPM_METRICS` | `true` | no | Collect Hopper+ NVML GPM profiling counters (`gr_engine_active`, `tensor_active`, `dram_active`) and GPM interval-averaged PCIe throughput when `COLLECT_DEVICE_METRICS=true`. When `false`, PCIe throughput still falls back to NVML `GetPcieThroughput`. |
| `DEVICE_METRICS_POLL_INTERVAL` | `max(5s, DRIVER_POLL_INTERVAL)` | no | Slow-tier polling interval for point-in-time device gauges, batched NVML field values, and 2-sample GPM (staggered across GPUs). Must be `>= DRIVER_POLL_INTERVAL` when `COLLECT_DEVICE_METRICS=true`; no divisibility requirement against `SCRAPE_INTERVAL`. Quantized to the driver tick grid by rounding **up** (`ceil(DEVICE_METRICS_POLL_INTERVAL / DRIVER_POLL_INTERVAL) * DRIVER_POLL_INTERVAL`, e.g., `2s` driver / `7s` device runs every `4` driver polls = `8s`; because cadence is counted in completed polls, wall-clock slow-tier intervals stretch proportionally if driver polls overrun `DRIVER_POLL_INTERVAL`). |
| `NVML_SEARCH_PATH` | auto-detect | no | Host path containing `libnvidia-ml.so` if auto-detection does not find it. |

## Metrics

Container metrics (`kubex_gpu_container_*`) use Kubernetes container labels. Container metrics reported per GPU also include GPU UUID and model. The device capacity and build information metrics use their own labels, described below.

Container labels:

- `node`
- `namespace`
- `pod`
- `container`
- `container_id`
- `gpu_allocation_type`

Per-GPU container labels add:

- `gpu_uuid`
- `gpu_model`

Exported metrics:

| Metric | Type | Description |
| --- | --- | --- |
| `kubex_gpu_container_requests` | gauge | Requested GPUs or GPU fractions. |
| `kubex_gpu_container_limits` | gauge | GPU limits or GPU fractions. |
| `kubex_gpu_container_memory_bytes` | gauge | GPU memory used by the container on a GPU. |
| `kubex_gpu_container_memory_total_bytes` | gauge | Memory available to the container on the GPU. Can reflect a workload memory limit. |
| `kubex_gpu_container_memory_footprint_percent` | gauge | Container memory use as a percent of the memory available to it on the GPU. |
| `kubex_gpu_container_sm_utilization_percent_seconds_total` | counter | Accumulated SM utilization. |
| `kubex_gpu_container_memory_utilization_percent_seconds_total` | counter | Accumulated memory r/w activity utilization. |
| `kubex_gpu_container_enc_utilization_percent_seconds_total` | counter | Accumulated encoder utilization. |
| `kubex_gpu_container_dec_utilization_percent_seconds_total` | counter | Accumulated decoder utilization. |
| `kubex_gpu_container_ofa_utilization_percent_seconds_total` | counter | Accumulated OFA utilization. |
| `kubex_gpu_container_jpg_utilization_percent_seconds_total` | counter | Accumulated JPG utilization. |
| `kubex_gpu_container_protected_memory_bytes` | gauge | Protected memory reported by NVML. |
| `kubex_gpu_container_accounting_gpu_percent` | gauge | NVML accounting GPU utilization. |
| `kubex_gpu_container_accounting_memory_percent` | gauge | NVML accounting memory utilization. |
| `kubex_gpu_container_accounting_max_memory_bytes` | gauge | Maximum memory from NVML accounting. |
| `kubex_gpu_container_accounting_time_us` | gauge | Accounting runtime in microseconds. |
| `kubex_gpu_container_accounting_start_time_us` | gauge | Accounting start time in microseconds since epoch. |
| `kubex_gpu_container_accounting_is_running` | gauge | `1` if the process is still running, `0` otherwise. |
| `kubex_gpu_device_memory_total_bytes` | gauge | Physical GPU memory capacity from NVML, with one series per GPU, including idle GPUs. Always exported when capacity is known (even if `COLLECT_DEVICE_METRICS=false`). Labels: `node`, `gpu_uuid`, and `gpu_model`. |
| `kubex_gpu_device_memory_used_bytes` | gauge | Used physical GPU framebuffer memory in bytes (passed through verbatim from `nvmlDeviceGetMemoryInfo_v2().Used`, matching `DCGM_FI_DEV_FB_USED` / `DCGM_FI_DEV_FB_USED_BYTES`; observed R595/R620 drivers report `Used + Free + Reserved == Total` in `Memory_v2`, while `Memory` v1 folds reserved memory into `Used`). |
| `kubex_gpu_device_memory_free_bytes` | gauge | Free physical GPU framebuffer memory in bytes. |
| `kubex_gpu_device_memory_reserved_bytes` | gauge | Driver/firmware reserved framebuffer memory in bytes (omitted when only `Memory` v1 is supported). |
| `kubex_gpu_device_sm_utilization_percent_seconds_total` | counter | Accumulated GPU SM utilization percent-seconds (fast tier `1s`). |
| `kubex_gpu_device_memory_utilization_percent_seconds_total` | counter | Accumulated GPU memory controller utilization percent-seconds (fast tier `1s`). |
| `kubex_gpu_device_enc_utilization_percent_seconds_total` | counter | Accumulated GPU video encoder utilization percent-seconds (obeys `REPORT_ZERO_MEDIA_UTILIZATION`). |
| `kubex_gpu_device_dec_utilization_percent_seconds_total` | counter | Accumulated GPU video decoder utilization percent-seconds (obeys `REPORT_ZERO_MEDIA_UTILIZATION`). |
| `kubex_gpu_device_sm_clock_hertz` | gauge | Current GPU SM clock frequency in hertz. |
| `kubex_gpu_device_memory_clock_hertz` | gauge | Current GPU memory clock frequency in hertz. |
| `kubex_gpu_device_temperature_celsius` | gauge | Current GPU core temperature in degrees Celsius. |
| `kubex_gpu_device_memory_temperature_celsius` | gauge | Current GPU memory temperature in degrees Celsius (HBM / supported GPUs). |
| `kubex_gpu_device_power_usage_watts` | gauge | Current GPU power usage in watts. |
| `kubex_gpu_device_energy_consumption_joules_total` | counter | Total GPU energy consumption in joules since driver load (Volta+). |
| `kubex_gpu_device_pcie_tx_bytes_per_second` | gauge | PCIe transmit throughput in bytes/sec (GPM slow-tier interval average on Hopper+ when GPM is enabled; 20ms NVML `GetPcieThroughput` sample otherwise). |
| `kubex_gpu_device_pcie_rx_bytes_per_second` | gauge | PCIe receive throughput in bytes/sec (GPM slow-tier interval average on Hopper+ when GPM is enabled; 20ms NVML `GetPcieThroughput` sample otherwise). |
| `kubex_gpu_device_nvlink_tx_bytes_total` | counter | Total NVLink transmitted payload bytes across active links (`FI_DEV_NVLINK_THROUGHPUT_DATA_TX` or per-link `FI_DEV_NVLINK_COUNT_XMIT_BYTES`, matching DCGM; aggregate throughput = `rate(tx) + rate(rx)`). |
| `kubex_gpu_device_nvlink_rx_bytes_total` | counter | Total NVLink received payload bytes across active links (`FI_DEV_NVLINK_THROUGHPUT_DATA_RX` or per-link `FI_DEV_NVLINK_COUNT_RCV_BYTES`, matching DCGM). |
| `kubex_gpu_device_pcie_replay_total` | counter | Total PCIe replay error count. |
| `kubex_gpu_device_xid_errors_total` | counter | Lazy exporter-local count of NVML XID critical error events observed since registration. Labels: `node`, `gpu_uuid`, `gpu_model`, `xid`. |
| `kubex_gpu_device_power_violation_seconds_total` | counter | Cumulative seconds throttled by power policy. |
| `kubex_gpu_device_thermal_violation_seconds_total` | counter | Cumulative seconds throttled by thermal policy. |
| `kubex_gpu_device_sync_boost_violation_seconds_total` | counter | Cumulative seconds throttled by sync boost policy. |
| `kubex_gpu_device_board_limit_violation_seconds_total` | counter | Cumulative seconds throttled by board limit policy. |
| `kubex_gpu_device_low_util_violation_seconds_total` | counter | Cumulative seconds throttled by low utilization policy. |
| `kubex_gpu_device_reliability_violation_seconds_total` | counter | Cumulative seconds throttled by reliability policy. |
| `kubex_gpu_device_clock_throttle_reasons_bitmask` | gauge | Current GPU clock throttle/event reasons bitmask. |
| `kubex_gpu_device_row_remap_correctable_total` | counter | Total memory rows remapped due to correctable errors (Ampere+). |
| `kubex_gpu_device_row_remap_uncorrectable_total` | counter | Total memory rows remapped due to uncorrectable errors (Ampere+). |
| `kubex_gpu_device_row_remap_failed` | gauge | `1` if GPU memory row remapping has failed, `0` otherwise (Ampere+). |
| `kubex_gpu_device_gr_engine_active_percent_seconds_total` | counter | Accumulated GPU graphics engine active utilization percent-seconds (NVML GPM, Hopper+ only). |
| `kubex_gpu_device_tensor_active_percent_seconds_total` | counter | Accumulated GPU tensor core active utilization percent-seconds across all tensor pipes (`NVML_GPM_METRIC_ANY_TENSOR_UTIL`, matching `DCGM_FI_PROF_PIPE_TENSOR_ACTIVE` / `DCGM_FI_PROF_TENSOR_UTIL_RATIO`; Hopper+ only). |
| `kubex_gpu_device_dram_active_percent_seconds_total` | counter | Accumulated GPU DRAM bandwidth active utilization percent-seconds (NVML GPM, Hopper+ only). |
| `kubex_gpu_device_info` | gauge | Static GPU metadata with constant value `1`. Labels: `node`, `gpu_uuid`, `gpu_model`, `gpu_index`, `driver_version`, `cuda_driver_version`, `pci_bus_id`, `serial`, `architecture`, `mig_enabled`. |
| `kubex_gpu_process_exporter_build_info` | gauge | Exporter build information, with a constant value of `1`. Uses only the build labels below, not container or per-device labels. |

### Device metrics behavior & fallback notes

- **Architecture & MIG support (per-metric fallback):** NVML GPM profiling (`gr_engine_active`, `tensor_active`, `dram_active`) is supported on **Hopper and newer GPUs only** (`H100`, `H200`, `B100`, `B200`, `GB200`); pre-Hopper and Ada Lovelace GPUs (`V100`, `T4`, `A100`, `A10G`, `L4`, `L40S`) emit all standard NVML device metrics while omitting GPM counters. On MIG-enabled GPUs (`mig_enabled="true"`), physical hardware health metrics (`temperature`, `power`, `energy`, `clocks`, `row_remap`, `xid`, `kubex_gpu_device_info{mig_enabled="true"}`) are exported while parent-level utilization and GPM counters (plus restricted parent memory) are omitted, preserving accumulated totals internally across MIG toggles without publishing frozen parent series. Consumers should fall back to DCGM Exporter **per metric** where a physical-GPU series is absent (`GPU_I_ID=""`), and keep MIG slice queries (`GPU_I_ID!=""`) separate from whole-GPU physical fallback rules.
- **XID error alerting & OpenMetrics negotiation:** `kubex_gpu_device_xid_errors_total` is a lazy exporter-local counter (NVML only records events after registration and does not replay events across exporter restarts or `EventSet` rebuilds). The HTTP `/metrics` endpoint negotiates OpenMetrics 1.0.0 (`# EOF`) and Prometheus native protobuf `CreatedTimestamp` when requested via `Accept`, in addition to classic Prometheus text `0.0.4`, without emitting synthetic `*_created` text lines across registry counters. On GPU bus-drop faults (e.g., XID 79 during device handle or UUID lookup), the XID counter series is retained for `1.5 * SCRAPE_INTERVAL` while dead capacity and hardware gauges expire immediately, and every XID event is logged. Because a lazy counter first appearing at `1` has no preceding `0` in text scrapes and a single-scrape bus-drop XID series expires after `1.5 * SCRAPE_INTERVAL`, configure XID alert rule evaluation at `<= SCRAPE_INTERVAL` or use `max_over_time` so single-scrape events remain visible across longer rule evaluation intervals:

```promql
(
  max_over_time(kubex_gpu_device_xid_errors_total[5m]) > 0
  unless max_over_time(kubex_gpu_device_xid_errors_total[5m] offset 5m) > 0
)
or
(
  max_over_time(kubex_gpu_device_xid_errors_total[5m])
  != max_over_time(kubex_gpu_device_xid_errors_total[5m] offset 5m)
)
or
(
  resets(kubex_gpu_device_xid_errors_total[5m]) > 0
)
```

- **MPS & Confidential Compute per-client attribution:** Regular MPS client memory (`nvmlDeviceGetMPSComputeRunningProcesses_v3`), Hopper+ Confidential Compute protected memory (mode-aware `nvmlDeviceGetRunningProcessDetailList`, tolerating prohibited `GRAPHICS`/`MPS` modes in CC mode), and per-process utilization are attributed directly to client workload containers without summing `nvidia-cuda-mps-server` rollups or misattributing untracked client activity to a shared MPS server container. On NVIDIA drivers (verified on R620 / `620.85.02`) where NVML `GetProcessUtilization` reports MPS compute utilization under the `nvidia-cuda-mps-server` PID rather than individual `M+C` client PIDs, single-container intra-container MPS workloads receive their private daemon's utilization while shared multi-pod MPS deployments omit per-container SM/MEM utilization rather than misattributing shared daemon activity (`kubex_gpu_device_*` utilization and per-client `kubex_gpu_container_memory_bytes` remain exact).

### Fraction of physical GPU memory

Join container usage to physical GPU capacity to get a fraction that keeps its meaning when a workload resizes:

```promql
kubex_gpu_container_memory_bytes
  / on (node, gpu_uuid) group_left
    kubex_gpu_device_memory_total_bytes
```

Container memory usage and footprint series can be absent for two reasons: no GPU process was observed for the container on that GPU, or the exporter could not measure the container's full GPU memory usage. Prometheus percentiles skip missing samples, so idle gaps can raise a percentile compared with recording those periods as zero. Avoid filling all gaps with zero because that also hides collection failures.

This exporter provides the capacity gauge because DCGM Exporter added its 
`DCGM_FI_DEV_FB_CAPACITY_BYTES` to be collected by default only in a [recent release](https://github.com/NVIDIA/dcgm-exporter/releases/tag/4.9.0), and as DCGM exporter is part of the infrastructure there's no guarantee this metric is available.

### Build information labels

`kubex_gpu_process_exporter_build_info` exposes one series per exporter instance with these labels:

| Label | Description |
| --- | --- |
| `goarch` | Target Go architecture, such as `amd64` or `arm64`. |
| `goos` | Target Go operating system, such as `linux`. |
| `goversion` | Go toolchain version used for the build. |
| `revision` | Commit hash supplied at build time, falling back to Go's recorded VCS revision or `unknown`. |
| `version` | Version supplied at build time, or empty for plain Go builds. |
| `branch` | Branch supplied at build time, or empty when unset. |
| `tags` | Build tags recorded by Go, or `unknown` when unavailable. |

The metric uses the Prometheus version collector (`collectors/version.NewCollector`) and `github.com/prometheus/common/version`. Version and revision are injected with linker flags into that package. Release images use the same version and revision for the metric and OCI image labels. The metric does not include the standard container or per-device labels.

## Grafana dashboard

Import [`grafana/gpu-process-exporter-dashboard.json`](grafana/gpu-process-exporter-dashboard.json) into Grafana 10 or newer:

1. Open **Dashboards** and select **New > Import**.
2. Upload the JSON file, or paste its contents.
3. Select the Prometheus datasource used to scrape GPU Process Exporter when Grafana asks for `Prometheus`.
4. Select **Import**.

The dashboard starts with the last hour of data and refreshes every minute. Its workload filters are populated from `kubex_gpu_container_memory_total_bytes` and support node, namespace, pod, container, and GPU UUID selections.

The utilization panels use Grafana's `$__rate_interval`. Configure Prometheus separately with the scrape interval used for the exporter, then set `SCRAPE_INTERVAL` to that same value. A mismatch can make rate queries return gaps or no data. `SCRAPE_INTERVAL` only sets the exporter's expected matching interval and defaults to 60 seconds.

## Build and test

```bash
go test ./...
go test -race ./...
go build ./...
```

Build local binaries for amd64 and arm64:

```bash
./build.sh
```

Make targets and `build.sh` default to `git describe --tags --always --dirty` for the version and the full `HEAD` commit hash for the revision. Override these with `VERSION` and `REVISION`. No generation step or Git metadata is required for plain Go builds or tests.

Build a container image without pushing:

```bash
DOCKERHUB_TAG=1.1.0 ./build-docker-image.sh
```

Push requires an explicit confirmation:

```bash
PUSH_IMAGE=true CONFIRM_PUSH=yes DOCKERHUB_TAG=1.1.0 ./build-docker-image.sh
```

## Container runtime requirements

A Kubernetes deployment must mount at least:

- Host `/proc` at `/host/proc`, or set `HOST_PROC_MOUNT_POINT` to the mount path you use.
- Host root at `/host/root`, so `entrypoint.sh` can locate NVML libraries.

The pod needs permissions to read host process metadata and NVIDIA driver libraries. In practice this usually means a privileged DaemonSet or an equivalent security context with the required host mounts.

## Support

Support is best effort. Kubex does not provide an SLA or a backport promise for this exporter unless otherwise agreed.
