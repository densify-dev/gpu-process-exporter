#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# End-to-end repeatable upgrade orchestrator.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "${REPO_ROOT}"

DRY_RUN=false
ALLOW_MAJOR=false
SKIP_LOCAL_TOOLS=false
RUN_SUDO_UPGRADE=false

usage() {
    cat <<'EOF'
Usage: run-upgrade.sh [options]

Runs the full upgrade workflow:
  1. List open Dependabot PRs
  2. Check/upgrade Go, local Go tools, go.mod, and Docker Go base image
  3. Upgrade all Go dependencies and verify ./build.sh
  4. Upgrade pinned tools and GitHub Actions (SHA-pinned) + actionlint
  5. Run full verification suite (build, gofmt, lint, tests, race, govulncheck, actionlint, docker)
  6. Verify Dependabot PR coverage and print git diff summary

Options:
  --dry-run           Check what would be upgraded without modifying files
  --allow-major       Also apply major-version bumps for GitHub Actions/tools
  --skip-local-tools  Skip running local upgrade-gotools.sh
  --run-sudo-upgrade  Install/upgrade /usr/local/go interactively via upgrade-go.sh if Go is outdated
  -h, --help          Show this help
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --dry-run) DRY_RUN=true ;;
        --allow-major) ALLOW_MAJOR=true ;;
        --skip-local-tools) SKIP_LOCAL_TOOLS=true ;;
        --run-sudo-upgrade) RUN_SUDO_UPGRADE=true ;;
        -h|--help) usage; exit 0 ;;
        *) echo "Unknown option: $1" >&2; usage >&2; exit 2 ;;
    esac
    shift
done

if [[ "${DRY_RUN}" == "false" ]]; then
    if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
        echo "ERROR: Docker CLI and a running Docker daemon are required." >&2
        exit 1
    fi
fi

echo "============================================================"
echo "Step 1: Open Dependabot PRs"
echo "============================================================"
python3 "${SCRIPT_DIR}/check-dependabot-prs.py"

echo ""
echo "============================================================"
echo "Step 2: Go & Local Go Tools"
echo "============================================================"
GO_ARGS=()
[[ "${DRY_RUN}" == "true" ]] && GO_ARGS+=(--dry-run)
[[ "${SKIP_LOCAL_TOOLS}" == "true" ]] && GO_ARGS+=(--skip-local-tools)
[[ "${RUN_SUDO_UPGRADE}" == "true" ]] && GO_ARGS+=(--run-sudo-upgrade)
"${SCRIPT_DIR}/upgrade-go.sh" "${GO_ARGS[@]}"

echo ""
echo "============================================================"
echo "Step 3: Go Dependencies"
echo "============================================================"
DEPS_ARGS=()
[[ "${DRY_RUN}" == "true" ]] && DEPS_ARGS+=(--dry-run)
"${SCRIPT_DIR}/upgrade-go-deps.sh" "${DEPS_ARGS[@]}"

echo ""
echo "============================================================"
echo "Step 4: Pinned Tools & GitHub Actions"
echo "============================================================"
ACTIONS_ARGS=()
if [[ "${DRY_RUN}" == "true" ]]; then
    ACTIONS_ARGS+=(--dry-run)
else
    ACTIONS_ARGS+=(--apply)
fi
[[ "${ALLOW_MAJOR}" == "true" ]] && ACTIONS_ARGS+=(--allow-major)
ACTIONS_RC=0
python3 "${SCRIPT_DIR}/upgrade-actions-and-tools.py" "${ACTIONS_ARGS[@]}" || ACTIONS_RC=$?
if [[ "${ACTIONS_RC}" -ne 0 && "${ACTIONS_RC}" -ne 3 ]]; then
    exit "${ACTIONS_RC}"
fi

if [[ "${DRY_RUN}" == "true" ]]; then
    echo ""
    echo "Dry run complete (no files modified)."
    exit 0
fi

echo ""
echo "============================================================"
echo "Step 5: Verification Suite"
echo "============================================================"
"${SCRIPT_DIR}/verify.sh"

echo ""
echo "============================================================"
echo "Step 6: Dependabot PR Coverage & Diff Summary"
echo "============================================================"
COV_RC=0
python3 "${SCRIPT_DIR}/check-dependabot-prs.py" --verify || COV_RC=$?
if [[ "${COV_RC}" -ne 0 && "${COV_RC}" -ne 2 ]]; then
    exit "${COV_RC}"
fi

echo ""
echo "==> git status -s"
git status -s
echo ""
echo "==> git diff --stat"
git diff --stat

if [[ "${ACTIONS_RC}" -eq 3 ]]; then
    echo ""
    echo "NOTE: One or more major-version Action/tool bumps were skipped. Review release notes and re-run with --allow-major if desired."
fi
if [[ "${COV_RC}" -eq 2 ]]; then
    echo ""
    echo "NOTE: One or more open Dependabot PRs were not covered automatically (see above)."
fi

echo ""
echo "Changes are left uncommitted for review. When ready, commit with DCO sign-off:"
echo "  git commit -s"
