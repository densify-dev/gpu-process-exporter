# GPU Process Exporter

GPU Process Exporter is a Kubex Prometheus exporter for Kubernetes nodes with NVIDIA GPUs. It reads per-process GPU data through NVIDIA Management Library, maps host PIDs back to Kubernetes pods and containers, and exposes container-labelled metrics.

The project is owned by Evenkeel Inc. d/b/a Kubex and licensed under Apache License 2.0. The first supported open-source release is `v1.1.0`. Earlier image tags are pre-open-source builds and are supported by Kubex but do not have their source open.

![GPU Process Exporter Grafana dashboard](grafana/gpu-process-exporter-dashboard.png)

## When to use it

Use this exporter when node-level or device-level GPU metrics are not enough and you need per-container attribution. It is designed for Linux Kubernetes nodes running NVIDIA GPUs and a container runtime that exposes host process and container metadata to privileged DaemonSet pods.

DCGM Exporter is still useful for device health and broad GPU telemetry. This exporter focuses on the process-to-container mapping path.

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
| `kubex_gpu_device_memory_total_bytes` | gauge | Physical GPU memory capacity from NVML, with one series per GPU, including idle GPUs. Labels: `node`, `gpu_uuid`, and `gpu_model`. |
| `kubex_gpu_process_exporter_build_info` | gauge | Exporter build information, with a constant value of `1`. Uses only the build labels below, not container or per-device labels. |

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
