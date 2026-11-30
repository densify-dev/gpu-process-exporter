# Changelog

For a stable release, set the first `##` heading to the release tag and date (for example, `## v1.2.3 - 2027-01-01`) and list the changes under it before tagging. The release workflow prepends those changes to GitHub's generated notes and copies them into the Helm chart changelog.

## v1.1.6 — 2026-11-30

### [GitHub release notes](https://github.com/densify-dev/gpu-process-exporter/releases/tag/v1.1.6)

- Added `kubex_gpu_device_memory_total_bytes` for physical GPU memory capacity, including idle GPUs.
- Fixed container GPU memory usage to sum distinct GPU processes in the same container.
- Stable releases now require a matching changelog entry and prepend it to the generated GitHub release notes.
- Helm chart updates now include the exporter release notes in the chart changelog.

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
