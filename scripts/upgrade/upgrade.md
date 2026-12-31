# Repeatable Upgrade Scripts

Self-contained scripts for running full dependency, toolchain, and CI workflow upgrades in this repository.

## Purpose

Rather than cherry-picking or merging Dependabot PRs one by one, these scripts perform a **holistic, repeatable upgrade** across the entire repository while ensuring every open Dependabot PR (`gomod`, `github-actions`, and `docker`) is accounted for:

1. **Dependabot PR coverage**: Inspect all open Dependabot PRs up front and verify at the end that the updated repo files cover all of them (explicitly flagging any that are skipped or need manual follow-up, such as breaking major-version bumps).
2. **Go toolchain & build images**: Keep local Go, `go.mod`, local Go CLI tools (`golangci-lint`, `govulncheck`, `actionlint`, etc.), and the Go base image in `Dockerfile` / `build-docker-image.sh` (on Go minor bumps) aligned with the latest stable Go release.
3. **All Go dependencies**: Upgrade all direct, indirect, and test Go dependencies (`go get -u -t ./... && go mod tidy`), verify `k8s.io/api`, `k8s.io/apimachinery`, and `k8s.io/client-go` remain on the same `v0.X.Y` version, verify `github.com/NVIDIA/go-nvml` resolves cleanly, and run `./build.sh` immediately—automatically aligning `sigs.k8s.io/structured-merge-diff` (and `k8s.io/kube-openapi` if an unexpected major version such as `v7` vs. `v6` was pulled in) to the versions declared in `k8s.io/*`'s `go.mod` files if `./build.sh` fails.
4. **All GitHub Actions & pinned tools**: Upgrade every GitHub Action across `.github/workflows/*.yml` (`ci.yml`, `release.yml`, `dco.yml`)—preserving 40-character commit SHA pinning with matching `# vX.Y.Z` comments, keeping duplicate references consistent, and guarding against unreviewed major bumps—and keep pinned CLI/scanner versions in sync (`LINTER_VERSION` in `Makefile`, `govulncheck`, `gitleaks`, Trivy `version`, Syft `syft-version`, and `go-licenses/v2` in `Dockerfile`).
5. **CI-equivalent verification & reviewable handoff**: Validate the upgrade locally with `./build.sh`, `gofmt`, `make lint`, `go test ./...`, `go test -race ./...`, `govulncheck ./...`, `actionlint`, and a `docker build` smoke test, leaving all changes uncommitted in the working tree for review before committing with DCO sign-off.

## Requirements

### Core Runtime
- **OS**: Linux (`amd64` or `arm64`) — required by `upgrade-go.sh --install-only` / `--run-sudo-upgrade` and multi-arch Linux builds in `./build.sh`
- **Bash**: `bash` 4+ (with standard utilities: `awk`, `sed`, `tar`, `mktemp`)
- **Python**: `python3` 3.10+ (standard library only; no third-party `pip` packages required)
- **Git**: `git`
- **Make**: `make`
- **curl**: `curl` (fetches `https://go.dev/dl/?mode=json` and Go release tarballs)

### Toolchains & CLIs
- **Go**: `go` (and `sudo` only if installing/upgrading `/usr/local/go` via `upgrade-go.sh`; `$(go env GOPATH)/bin` should be on `PATH`)
- **GitHub CLI**: `gh`, authenticated (`gh auth status`) — used to list open Dependabot PRs and resolve GitHub release tags/commit SHAs via `gh api`
- **C cross-compilers** (required by `./build.sh`):
  - `gcc`
  - `aarch64-linux-gnu-gcc` (on `amd64` hosts) or `x86_64-linux-gnu-gcc` (on `arm64` hosts)
- **Go / workflow linters & scanners** (installed/upgraded automatically by `upgrade-gotools.sh`):
  - `golangci-lint`
  - `govulncheck`
  - `actionlint`
- **Docker**: `docker` CLI and running Docker daemon (required for the `Dockerfile` smoke test in `verify.sh`)

## Quick Start

Preview everything that would be upgraded without modifying files:

```bash
./scripts/upgrade/run-upgrade.sh --dry-run
```

Run the full upgrade end-to-end (leaves changes uncommitted for review):

```bash
./scripts/upgrade/run-upgrade.sh
```

If local Go is behind the latest stable release:
- If you manage Go via a `/usr/local/go` tarball install, pass `--run-sudo-upgrade` in an interactive terminal (or let the script exit with code `10`, run `./scripts/upgrade/upgrade-go.sh --install-only`, and re-run `./scripts/upgrade/run-upgrade.sh`).
- If you manage Go via a package/version manager (`apt`, `mise`, `asdf`, etc.), upgrade Go with that tool instead and then re-run `./scripts/upgrade/run-upgrade.sh`.

### Common Flags (`run-upgrade.sh`)
- `--dry-run`: Report available upgrades without modifying any files.
- `--run-sudo-upgrade`: Automatically install/upgrade `/usr/local/go` (with `sudo`) when local Go is outdated.
- `--allow-major`: Apply major-version bumps for GitHub Actions/tools (by default, major bumps are flagged and skipped so you can review release notes first).
- `--skip-local-tools`: Skip running `upgrade-gotools.sh`.

## Scripts

| Script | Purpose | Key Options |
|---|---|---|
| `run-upgrade.sh` | Runs the full upgrade workflow in order and prints Dependabot coverage + `git diff` summary | `--dry-run`, `--run-sudo-upgrade`, `--allow-major`, `--skip-local-tools` |
| `check-dependabot-prs.py` | Lists open Dependabot PRs and verifies current repo files cover them | `--verify`, `--json`, `--repo owner/name` |
| `upgrade-go.sh` | Checks latest stable Go, optionally installs/upgrades `/usr/local/go` (`sudo`), runs `upgrade-gotools.sh`, updates `go.mod`, and updates `Dockerfile` / `build-docker-image.sh` on Go minor bumps | `--dry-run`, `--install-only`, `--run-sudo-upgrade`, `--skip-local-tools` |
| `upgrade-gotools.sh` | Installs/upgrades local Go CLI tools required by this repo (`golangci-lint`, `govulncheck`, `actionlint`) into `GOPATH/bin` (no `sudo`) | `-h`, `--help` |
| `upgrade-go-deps.sh` | Runs `go get -u -t ./... && go mod tidy`, checks `k8s.io/*` alignment & `go-nvml`, verifies `./build.sh`, and auto-aligns `sigs.k8s.io/structured-merge-diff` (and `k8s.io/kube-openapi`) to `k8s.io/*` requirements on build failure | `--dry-run` |
| `upgrade-actions-and-tools.py` | Updates SHA-pinned GitHub Actions (`@<40-hex> # vX.Y.Z`) and pinned CLI tools (`golangci-lint`, `govulncheck`, `gitleaks`, Trivy, Syft, `go-licenses/v2`), then runs `actionlint` | `--dry-run` *(default)*, `--apply`, `--allow-major` |
| `verify.sh` | Runs `./build.sh`, `gofmt`, `make lint`, `go test ./...`, `go test -race ./...`, `govulncheck ./...`, `actionlint`, and `docker build` | `-h`, `--help` |

## Committing Changes

`run-upgrade.sh` intentionally leaves changes uncommitted so you can inspect `git diff` first. Because this repository enforces DCO sign-off, commit with `-s` (`--signoff`):

```bash
git add go.mod go.sum .github/workflows/ Makefile Dockerfile build-docker-image.sh
git commit -s -m "chore(deps): upgrade Go dependencies, scanners, and CI actions"
```
