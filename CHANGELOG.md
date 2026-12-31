# Changelog

For a stable release, set the first `##` heading to the release tag and date (for example, `## v1.2.3 — 2027-01-01`) and list user-facing changes under it before tagging. The release workflow skips the `GitHub release notes` self-link when copying the changes into the GitHub release and Helm chart changelog.

## v1.2.0 — Unreleased

### [GitHub release notes](https://github.com/densify-dev/gpu-process-exporter/releases/tag/v1.2.0)

#### Device metrics (`kubex_gpu_device_*`)

- Added a scrape-decoupled, `atomic.Pointer`-backed `DeviceCollector` exporting physical GPU device telemetry mapped to DCGM Exporter's enabled default CSVs (`4.8.4` default/DCP, `4.9.0`, and `4.10.0`, intentionally omitting `DCGM_FI_DEV_VGPU_LICENSE_STATUS`) using device-only labels (`{node, gpu_uuid, gpu_model}`), without adding new Kubernetes informers or expanding RBAC:
  - **Framebuffer memory:** `kubex_gpu_device_memory_total_bytes` (migrated onto `DeviceCollector` and kept unconditionally enabled with slow-tier validity refreshes for Autotuner compatibility when `COLLECT_DEVICE_METRICS=false`), `kubex_gpu_device_memory_used_bytes` (passed through verbatim from `nvmlDeviceGetMemoryInfo_v2().Used`, matching `DCGM_FI_DEV_FB_USED`), `kubex_gpu_device_memory_free_bytes`, and `kubex_gpu_device_memory_reserved_bytes` (omitted when only `Memory` v1 is supported).
  - **Coarse engine utilization (fast tier `1s`, cumulative counters):** `kubex_gpu_device_{sm,memory,enc,dec}_utilization_percent_seconds_total` backed by `nvmlDeviceGetSamples` with legacy fallbacks, idle counter retention across `0%` periods, mixed-sentinel interval consumption without over-attribution, spec-compliant `ts > since` timestamp-regression recovery probes, MIG parent omission while `mig_enabled="true"`, and `REPORT_ZERO_MEDIA_UTILIZATION` support.
  - **Clocks, temperatures, power & energy:** `kubex_gpu_device_{sm,memory}_clock_hertz`, `kubex_gpu_device_temperature_celsius`, `kubex_gpu_device_memory_temperature_celsius`, `kubex_gpu_device_power_usage_watts`, and `kubex_gpu_device_energy_consumption_joules_total` via a self-pruning batched `nvmlDeviceGetFieldValues` call per GPU with legacy fallbacks.
  - **Interconnect throughput:** `kubex_gpu_device_pcie_{tx,rx}_bytes_per_second` (GPM interval average on Hopper+ when GPM is enabled and MIG is disabled; 20ms `GetPcieThroughput` fallback otherwise, including when `COLLECT_GPM_METRICS=false`) and `kubex_gpu_device_nvlink_{tx,rx}_bytes_total` (lifetime-locked per-device source selecting either aggregate `FI_DEV_NVLINK_THROUGHPUT_DATA_{TX,RX}` or complete active-link sums via `FI_DEV_NVLINK_COUNT_{XMIT,RCV}_BYTES` only after `GetNvLinkState` topology completes across all lanes, omitting incomplete lane aggregates).
  - **Errors, throttling violations & row remapper:** `kubex_gpu_device_pcie_replay_total`, `kubex_gpu_device_{power,thermal,sync_boost,board_limit,low_util,reliability}_violation_seconds_total`, `kubex_gpu_device_clock_throttle_reasons_bitmask`, `kubex_gpu_device_row_remap_{correctable,uncorrectable}_total`, and `kubex_gpu_device_row_remap_failed`.
  - **Hopper+ NVML GPM profiling:** Zero-sleep two-sample `kubex_gpu_device_{gr_engine,tensor,dram}_active_percent_seconds_total` counters on non-MIG GPUs (using `NVML_GPM_METRIC_ANY_TENSOR_UTIL` across all tensor pipes to match `DCGM_FI_PROF_PIPE_TENSOR_ACTIVE` / `DCGM_FI_PROF_TENSOR_UTIL_RATIO`, omitted while `mig_enabled="true"` while preserving accumulated totals internally) reusing `(prev, curr)` `GpmSample` handles with `>100ms` spacing, measured elapsed-time weighting, per-metric status/NaN checks, stall rebaselining, and handle cleanup on GPU removal/shutdown.
  - **XID critical errors:** Lazy exporter-local `kubex_gpu_device_xid_errors_total{node,gpu_uuid,gpu_model,xid}` counter driven by a bounded non-blocking NVML `EventSet` (`Wait(0)` capped at 1024 events/tick), cached handle-to-UUID resolution (never calling `GetUUID()` on faulted handles), structured XID event logging, HTTP OpenMetrics 1.0.0 negotiation (`EnableOpenMetrics` without synthetic `*_created` text series proliferation, plus native `CreatedTimestamp` in Prometheus protobuf scrapes), per-device memoization of `NVML_ERROR_NOT_SUPPORTED` on `RegisterEvents`, immediate freeing of undefined `EventSet` handles on `RegisterEvents` `NVML_ERROR_UNKNOWN`, rate-limited `EventSet` rebuilds on `NVML_ERROR_GPU_IS_LOST` or unexpected `Wait(0)`/`EventSetCreate` errors without fabricating synthetic XID codes, and `1.5 * SCRAPE_INTERVAL` retention on GPU bus-drop removal (including when `nvmlDeviceGetCount_v2` stays constant while `nvmlDeviceGetHandleByIndex` or `nvmlDeviceGetUUID` returns `NVML_ERROR_GPU_IS_LOST`) while dead capacity and hardware gauges expire immediately with rate-limited error logs.
  - **Static device metadata:** `kubex_gpu_device_info` exposing `gpu_index`, `driver_version`, `cuda_driver_version`, `pci_bus_id`, `serial`, `architecture`, and `mig_enabled`.
- Added staggered two-tier polling (fast tier always runs first; slow tier quantized by ceiling division `ceil(DEVICE_METRICS_POLL_INTERVAL / DRIVER_POLL_INTERVAL)` and staggered by `gpuIndex % slowTicks` after initial priming), fast-tier per-device capability memoization, unconditional slow-tier `GetMigMode` checks (restoring container utilization on `MIG: on -> off` even when `COLLECT_DEVICE_METRICS=false`), system-wide Confidential Compute gating (`nvmlSystemGetConfComputeState` and `nvmlSystemGetConfComputeSettings.multiGpuMode` skipping protected-memory detail RPCs only when both single-GPU CC and multi-GPU Protected PCIe/NVLE are disabled), overdue-poll tracking, centralized failure-path omission (expiring capacity, `info`, gauges, and stale utilization/GPM counters on `DeviceGetCount` failures, `ERROR_RESET_REQUIRED`, or persistent sample/GPM errors while preserving accumulated counter totals internally, keeping `ERROR_NOT_FOUND` idle counters visible, reusing previous model names across transient `GetName` glitches, retrying transient GPM support probe failures on subsequent slow ticks, and exiting for pod recovery after sustained `DeviceGetCount` failures), and slow-tier anti-thrash backoff.
- Hardened unknown-capacity (`TotalMemory == 0`) and multi-GPU container handling so restricted MIG GPUs register without log spam, per-container resource/capacity calculations are cached per `(gpu_uuid, capacity)` (preventing cross-GPU cache poisoning and refreshing cleanly across `known -> unavailable -> recovered` capacity transitions on both device and container paths), whole-GPU `K8sResource` containers preserve `Requests`/`Limits` and raw process memory while omitting capacity-dependent `MemoryTotalBytes` and `MemoryFootprint`, and all metrics recover cleanly once capacity becomes available.

#### NVML utilization accuracy & CGO bridge

- Eliminated post-idle utilization weight inflation and startup ring-buffer spikes by priming cursors on first observation and unifying `nvmlDeviceGetSamples(GPU_UTILIZATION_SAMPLES, since)` into a single shared bracket per GPU per tick (`2` wrapper calls / up to `4` CGO calls on polls returning sample data, down from `5` / `10`) across `GetProcessUtilization`, `GetProcessesUtilizationInfo`, and fast-tier device SM utilization (remaining active for container utilization even when `COLLECT_DEVICE_METRICS=false`), advancing cursors across idle windows only after full-slice timestamp equality with one immediate retry on mid-poll tick arrival.
- Replaced chained per-PID timestamp splitting with jitter-immune `newestTs - since` window integration (capped at `[5s, 10s]` below NVML's `~14s` sample buffer) and median sample-period estimation across post-gap boundaries, tracked utilization availability per container and per engine (omitting unavailable `> 100` / `NVML_VALUE_NOT_AVAILABLE` engines and unattributable shared-MPS client utilization — including mixed containers with both a shared-MPS client and regular processes — instead of inventing `0` or partial series), filtered `pid == 0`, added slow-tier-throttled `since = 0` timestamp-regression recovery probes across consecutive `ERROR_NOT_FOUND` reads (sharing the `GPU_UTILIZATION_SAMPLES` probe result so SM is never probed twice per poll), and bounded unsupported-`GetSamples` fallbacks.
- Added an inline-buffered `dlsym` CGO bridge (`pkg/nvml/cgo_bridge.go`) for `nvmlDeviceGetHandleByUUID`, `nvmlSystemGetConfComputeState`, `nvmlSystemGetConfComputeSettings`, `nvmlDeviceGetProcessUtilization`, `nvmlDeviceGetProcessesUtilizationInfo` (forwarding `lastSeenTimeStamp`), and mode-aware `nvmlDeviceGetRunningProcessDetailList` (forwarding `mode`) with zero steady-state C-heap allocations across the full `0..32` process inline range, `max(2*count, 16)` dynamic C-heap fallback headroom above 32 processes, one bounded resize retry, zero nested Go pointers, ABI layout/version verification on `amd64` and `arm64`, and explicit legacy `go-nvml` fallback when symbols are absent.

#### MPS & Confidential Compute attribution, process mapping & lifecycle safety

- Added `GetMPSComputeRunningProcesses()` (`Volta+`) for regular per-client MPS memory, `nvmlSystemGetConfComputeState` / `nvmlSystemGetConfComputeSettings` gating on non-CC systems, and mode-aware `ProcessDetailList` (`COMPUTE`, `GRAPHICS`, `MPS`) for Hopper+ Confidential Compute protected memory, preserving valid `COMPUTE` protected memory when Confidential Compute prohibits `GRAPHICS`/`MPS` modes while withholding on transient partial mode failures.
- Upgraded `(pid, inode)`-verified process resolution in `pkg/process/mapper.go` to perform a single `/proc/<pid>` stat on cache hit, detect `nvidia-cuda-mps-server` via `/proc/<pid>/exe`, bounded `/proc/<pid>/cmdline`, and `/proc/<pid>/comm` zombie-process disambiguation, negative-cache non-Kubernetes cgroups without error log spam, and periodically prune stale PIDs to strictly bound cache memory.
- Implemented source-preserving per-container memory and utilization aggregation that attributes MPS client activity directly to workload containers without summing `nvidia-cuda-mps-server` rollups or misattributing shared MPS server pods, suppresses private intra-container `nvidia-cuda-mps-server` utilization only when an actual MPS client PID has an overlapping utilization record (preserving private daemon utilization alongside unrelated regular CUDA workers while omitting unattributable shared-MPS client utilization even in mixed containers), retains zeroed gauges for the full `1.5 * SCRAPE_INTERVAL` after container termination (even after long graceful pod drains), and serializes TTL container purges with metric reporting to prevent zombie Prometheus series.

#### Configuration & documentation

- Added `COLLECT_DEVICE_METRICS` (default `true`), `COLLECT_GPM_METRICS` (default `true`), and `DEVICE_METRICS_POLL_INTERVAL` (default `max(5s, DRIVER_POLL_INTERVAL)` when unset; validated `> 0` and `>= DRIVER_POLL_INTERVAL` when `COLLECT_DEVICE_METRICS=true`, rounded up to the `DRIVER_POLL_INTERVAL` tick grid, with no `SCRAPE_INTERVAL` divisibility requirement).
- Updated `README.md` with new configuration flags, intentional vGPU license omission, ceiling slow-tier cadence, device metrics reference, separate physical vs. MIG-slice fallback guidance, staleness-safe XID PromQL alert rule, and MPS attribution notes.

#### Dependencies, CI & maintenance

- Upgraded Go dependencies: `k8s.io/api`, `k8s.io/apimachinery`, and `k8s.io/client-go` (`v0.37.4` -> `v0.38.0`), `github.com/NVIDIA/go-nvml` (`v0.13.5-0` -> `v0.13.5-1`), `github.com/prometheus/common` (`v0.74.0` -> `v0.75.0`), and transitive modules (`sigs.k8s.io/structured-merge-diff/v7` `v7.0.1`, `github.com/go-openapi/swag/*` `v0.31.0`, `k8s.io/kube-openapi`).
- Upgraded CI security scanners and GitHub Actions: `govulncheck` (`v1.7.0` -> `v1.11.0`), `Trivy` (`v0.74.0` -> `v0.77.0`), `Syft` (`v1.51.0` -> `v1.58.0`), and `actions/create-github-app-token` (`v3.4.0` -> `v3.5.0`).
- Added repeatable holistic dependency, toolchain, and GitHub Action upgrade scripts and documentation under `scripts/upgrade/` (with shell and Python syntax verification in CI and release workflows).

## v1.1.7 — 2026-12-14

### [GitHub release notes](https://github.com/densify-dev/gpu-process-exporter/releases/tag/v1.1.7)

- Report `0` for `kubex_gpu_container_sm_utilization_percent_seconds_total` and `kubex_gpu_container_memory_utilization_percent_seconds_total` on idle GPU processes when NVML process utilization queries are supported, while omitting them when unsupported (such as MIG).
- Added `REPORT_ZERO_MEDIA_UTILIZATION` (default `false`) to optionally report zero utilization counters for media engines (`enc`, `dec`, `ofa`, `jpg`) when supported by NVML.
- Fixed `kubex_gpu_container_protected_memory_bytes` to aggregate `GetRunningProcessDetailList` directly per container, handle `NVML_VALUE_NOT_AVAILABLE`, and clear stale series on query failures or process exits.
- Fixed NVML accounting metrics (`kubex_gpu_container_accounting_*`) to avoid emitting fake zeros on failed queries, filter `NVML_VALUE_NOT_AVAILABLE` readings, suppress zero start times, and clear stale gauges when queries fail or fields become unavailable.
- Upgraded Go (`1.27.5`), dependencies (`go-nvml`, Kubernetes client libraries, `golang.org/x/*`), `golangci-lint`, and CI actions to address CVEs.

## v1.1.6 — 2026-11-30

### [GitHub release notes](https://github.com/densify-dev/gpu-process-exporter/releases/tag/v1.1.6)

- Added `kubex_gpu_device_memory_total_bytes` for physical GPU memory capacity, including idle GPUs.
- Fixed container GPU memory usage to sum distinct GPU processes in the same container.

## v1.1.5 — 2026-11-26

### [GitHub release notes](https://github.com/densify-dev/gpu-process-exporter/releases/tag/v1.1.5)

#### NvFractions GPU metrics

The GPU Process Exporter now reports GPU requests and limits separately for KAI Scheduler NvFractions workloads.

- Reads native per-container `nvidia.com/container.<name>.gpu-memory.request` and `nvidia.com/container.<name>.gpu-memory.limit` annotations from [KAI v0.18.0](https://github.com/kai-scheduler/KAI-Scheduler/blob/v0.18.0/docs/gpu-sharing/README.md#L247-L281), and the optional `gpu-memory.limit` and `gpu-fraction.limit` shorthand annotations from [KAI v0.19.0](https://github.com/kai-scheduler/KAI-Scheduler/releases/tag/v0.19.0).
- Prefers native annotations when both forms are present. A lone native request or limit supplies both values before rounding. The exporter rounds the request down and the runtime limit up to whole MiB, so a single non-whole-MiB quantity can yield different gauges. A shorthand request without a limit still supplies both values.
- Skips allocations with invalid native memory annotations, including values below the runtime minimum of 1 MiB. An invalid request does not default to the limit.
- Supports named run-to-completion init containers with either annotation form. Both GPU metrics scale with the number of allocated devices.

#### Metric changes

- `kubex_gpu_container_limits` can now exceed `kubex_gpu_container_requests` for KAI workloads. Review consumers that assume the two gauges are always equal.
- For a workload with an explicit limit, `kubex_gpu_container_memory_total_bytes` reports the memory limit per device. `kubex_gpu_container_memory_footprint_percent` uses that limit as its denominator. With the same usage and a limit above the request, the reported footprint is lower.

#### Maintenance

- Updated Go dependencies and GitHub Actions pins.
- Migrated the DCO v4 configuration so Dependabot remains the only exempt bot.

#### Verification

- Tested metrics on a KAI demo cluster.
- Passed local lint and race tests.

#### What's Changed

**Full Changelog**: https://github.com/densify-dev/gpu-process-exporter/compare/v1.1.4...v1.1.5

## v1.1.4 — 2026-11-13

### [GitHub release notes](https://github.com/densify-dev/gpu-process-exporter/releases/tag/v1.1.4)

- Changed build info implementation to use standard Prometheus version collector

#### What's Changed

**Full Changelog**: https://github.com/densify-dev/gpu-process-exporter/compare/v1.1.3...v1.1.4

## v1.1.3 — 2026-11-11

### [GitHub release notes](https://github.com/densify-dev/gpu-process-exporter/releases/tag/v1.1.3)

- Added `kubex_gpu_process_exporter_build_info` build info metric
- Updated Go packages + Github actions

#### What's Changed

**Full Changelog**: https://github.com/densify-dev/gpu-process-exporter/compare/v1.1.2...v1.1.3

## v1.1.2 — 2026-10-21

### [GitHub release notes](https://github.com/densify-dev/gpu-process-exporter/releases/tag/v1.1.2)

- Updated Go packages + Github actions

#### What's Changed

**Full Changelog**: https://github.com/densify-dev/gpu-process-exporter/compare/v1.1.1...v1.1.2

## v1.1.1 — 2026-08-31

### [GitHub release notes](https://github.com/densify-dev/gpu-process-exporter/releases/tag/v1.1.1)

- Updated documentation
- Added Grafana dashboards
- Updated Go packages + Github actions

#### What's Changed

**Full Changelog**: https://github.com/densify-dev/gpu-process-exporter/compare/v1.1.0...v1.1.1

## v1.1.0 — 2026-08-26

### [GitHub release notes](https://github.com/densify-dev/gpu-process-exporter/releases/tag/v1.1.0)

- Initial open-source release of the gpu-process-exporter

#### What's Changed

**Full Changelog**: https://github.com/densify-dev/gpu-process-exporter/commits/v1.1.0
