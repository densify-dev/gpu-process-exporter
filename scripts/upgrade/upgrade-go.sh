#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Check/upgrade local Go toolchain, local Go tools, go.mod, and Docker Go base image.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DRY_RUN=false
INSTALL_ONLY=false
RUN_SUDO_UPGRADE=false
SKIP_LOCAL_TOOLS=false
UPGRADE_GOTOOLS_SCRIPT="${UPGRADE_GOTOOLS_SCRIPT:-${SCRIPT_DIR}/upgrade-gotools.sh}"
GO_TARGET="/usr/local/go"

usage() {
    cat <<'EOF'
Usage: upgrade-go.sh [options]

Options:
  --dry-run           Check versions and report planned changes without modifying files
  --install-only      Only download and install latest stable Go into /usr/local/go (requires sudo)
  --run-sudo-upgrade  Install/upgrade /usr/local/go automatically if local Go is outdated (requires sudo)
  --skip-local-tools  Skip running upgrade-gotools.sh
  -h, --help          Show this help
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --dry-run) DRY_RUN=true ;;
        --install-only) INSTALL_ONLY=true ;;
        --run-sudo-upgrade) RUN_SUDO_UPGRADE=true ;;
        --skip-local-tools) SKIP_LOCAL_TOOLS=true ;;
        -h|--help) usage; exit 0 ;;
        *) echo "Unknown option: $1" >&2; usage >&2; exit 2 ;;
    esac
    shift
done

install_latest_go() {
    local remote_version="$1"
    local expected_sha256="${2:-}"
    local arch remote_file work_folder filename extracted_version backup=""

    case "$(uname -m)" in
        x86_64|amd64) arch="amd64" ;;
        aarch64|arm64) arch="arm64" ;;
        *)
            echo "Unsupported architecture: $(uname -m)" >&2
            exit 1
            ;;
    esac

    remote_file="${remote_version}.linux-${arch}.tar.gz"
    work_folder="$(mktemp -d /tmp/go_upgrade.XXXXXX)"
    # shellcheck disable=SC2064
    trap "rm -rf '${work_folder}'" RETURN
    filename="${work_folder}/${remote_file}"

    echo "==> Downloading ${remote_file}..."
    curl -fsSL --output "${filename}" "https://dl.google.com/go/${remote_file}"
    if [[ ! -r "${filename}" ]]; then
        echo "Downloaded file ${filename} does not exist" >&2
        exit 1
    fi
    if [[ -n "${expected_sha256}" ]] && command -v sha256sum >/dev/null 2>&1; then
        echo "${expected_sha256}  ${filename}" | sha256sum -c - >/dev/null
    fi

    # Extract and verify the new toolchain BEFORE touching the existing /usr/local/go installation.
    tar -C "${work_folder}" -xzf "${filename}"
    if [[ ! -x "${work_folder}/go/bin/go" ]]; then
        echo "Extracted archive does not contain a runnable go binary" >&2
        exit 1
    fi
    extracted_version="$("${work_folder}/go/bin/go" version | awk '{print $3}')"
    if [[ "${extracted_version}" != "${remote_version}" ]]; then
        echo "Extracted Go version (${extracted_version}) does not match expected (${remote_version})" >&2
        exit 1
    fi

    if [[ -e "${GO_TARGET}" ]]; then
        backup="${GO_TARGET}.bak.$$"
        sudo rm -rf "${backup}"
        sudo mv "${GO_TARGET}" "${backup}"
    fi
    if ! sudo mv "${work_folder}/go" "${GO_TARGET}"; then
        if [[ -n "${backup}" && -e "${backup}" ]]; then
            sudo mv "${backup}" "${GO_TARGET}" || true
        fi
        echo "Failed to move extracted Go toolchain into ${GO_TARGET}" >&2
        exit 1
    fi
    if [[ -n "${backup}" ]]; then
        sudo rm -rf "${backup}"
    fi
    echo "Go upgraded to ${remote_version} in ${GO_TARGET}."
}

echo "==> Checking latest stable Go release at https://go.dev/dl/?mode=json"
HOST_ARCH="$(uname -m)"
read -r LATEST_GO_RAW LATEST_GO_SHA256 < <(curl -fsSL "https://go.dev/dl/?mode=json" | python3 -c '
import json, sys
arch_raw = sys.argv[1]
arch = "amd64" if arch_raw in ("x86_64", "amd64") else ("arm64" if arch_raw in ("aarch64", "arm64") else "")
for rel in json.load(sys.stdin):
    if rel.get("stable"):
        ver = rel["version"]
        sha = ""
        target = f"{ver}.linux-{arch}.tar.gz"
        for f in rel.get("files", []):
            if f.get("filename") == target:
                sha = f.get("sha256", "")
                break
        print(ver, sha)
        sys.exit(0)
sys.exit(1)
' "${HOST_ARCH}")
LATEST_GO="${LATEST_GO_RAW#go}"
LATEST_MINOR="$(echo "${LATEST_GO}" | awk -F. '{print $1 "." $2}')"

LOCAL_GO=""
if command -v go >/dev/null 2>&1; then
    LOCAL_GO="$(go version | awk '{print $3}' | sed 's/^go//')"
elif [[ -x "${GO_TARGET}/bin/go" ]]; then
    LOCAL_GO="$("${GO_TARGET}/bin/go" version | awk '{print $3}' | sed 's/^go//')"
fi

if [[ "${INSTALL_ONLY}" == "true" ]]; then
    if [[ "${LOCAL_GO}" == "${LATEST_GO}" ]]; then
        echo "Go is up to date (${LOCAL_GO})."
        exit 0
    fi
    if [[ "${DRY_RUN}" == "true" ]]; then
        echo "[DRY-RUN] Would install Go ${LATEST_GO_RAW} into ${GO_TARGET} (current: ${LOCAL_GO:-none})."
        exit 0
    fi
    install_latest_go "${LATEST_GO_RAW}" "${LATEST_GO_SHA256:-}"
    exit 0
fi

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "${REPO_ROOT}"
MOD_GO="$(awk '$1 == "go" {print $2; exit}' go.mod)"

echo "  Latest stable Go : ${LATEST_GO}"
echo "  Local Go         : ${LOCAL_GO:-none}"
echo "  go.mod Go        : ${MOD_GO}"

if [[ "${LOCAL_GO}" != "${LATEST_GO}" ]]; then
    if [[ "${DRY_RUN}" == "true" ]]; then
        echo "  [DRY-RUN] Local Go is outdated (${LOCAL_GO:-none} -> ${LATEST_GO}). Would require --run-sudo-upgrade or --install-only."
    elif [[ "${RUN_SUDO_UPGRADE}" == "true" ]]; then
        install_latest_go "${LATEST_GO_RAW}" "${LATEST_GO_SHA256:-}"
        LOCAL_GO="$(go version | awk '{print $3}' | sed 's/^go//')"
        if [[ "${LOCAL_GO}" != "${LATEST_GO}" ]]; then
            echo "ERROR: Local Go is still ${LOCAL_GO} after install (expected ${LATEST_GO})." >&2
            exit 1
        fi
    else
        echo "" >&2
        echo "ACTION REQUIRED: Local Go (${LOCAL_GO:-none}) is behind latest stable (${LATEST_GO})." >&2
        echo "Please run:" >&2
        echo "  ${SCRIPT_DIR}/upgrade-go.sh --install-only" >&2
        echo "and then re-run this script (or re-run with --run-sudo-upgrade in an interactive terminal)." >&2
        exit 10
    fi
else
    echo "  Local Go is up to date."
fi

if [[ "${SKIP_LOCAL_TOOLS}" == "false" ]]; then
    if [[ -x "${UPGRADE_GOTOOLS_SCRIPT}" ]]; then
        if [[ "${DRY_RUN}" == "true" ]]; then
            echo "  [DRY-RUN] Would run ${UPGRADE_GOTOOLS_SCRIPT}"
        else
            echo "==> Running ${UPGRADE_GOTOOLS_SCRIPT}..."
            "${UPGRADE_GOTOOLS_SCRIPT}"
        fi
    else
        echo "  Note: ${UPGRADE_GOTOOLS_SCRIPT} not found or not executable; skipping local tool upgrades."
    fi
fi

if [[ "${MOD_GO}" != "${LATEST_GO}" ]]; then
    if [[ "${DRY_RUN}" == "true" ]]; then
        echo "  [DRY-RUN] Would update go.mod: go ${MOD_GO} -> ${LATEST_GO}"
    else
        echo "==> Updating go.mod to go ${LATEST_GO}"
        go mod edit -go="${LATEST_GO}"
    fi
else
    echo "  go.mod is already at go ${LATEST_GO}."
fi

# Check whether Dockerfile / build-docker-image.sh match the Go major.minor version.
python3 - "${LATEST_MINOR}" "${DRY_RUN}" <<'PY'
import re
import sys
from pathlib import Path

target_minor = sys.argv[1]
dry_run = sys.argv[2] == "true"

files = [Path("Dockerfile"), Path("build-docker-image.sh")]
pattern = re.compile(r"(golang:)(\d+\.\d+)(-trixie)")

for path in files:
    if not path.exists():
        continue
    text = path.read_text()
    matches = sorted(set(m.group(2) for m in pattern.finditer(text)))
    if not matches or matches == [target_minor]:
        continue
    if dry_run:
        print(f"  [DRY-RUN] Would update {path}: golang:{','.join(matches)}-trixie -> golang:{target_minor}-trixie")
    else:
        new_text = pattern.sub(rf"\g<1>{target_minor}\g<3>", text)
        path.write_text(new_text)
        print(f"==> Updated {path}: golang:{','.join(matches)}-trixie -> golang:{target_minor}-trixie")
PY
