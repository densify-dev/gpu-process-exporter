#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Install or upgrade local Go CLI tools into GOPATH/bin.
set -euo pipefail

usage() {
    cat <<'EOF'
Usage: upgrade-gotools.sh [-h|--help]

Installs or upgrades the local Go CLI tools required by this repository
(golangci-lint, govulncheck, actionlint) into GOPATH/bin.
EOF
}

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
    usage
    exit 0
fi

upgrade_go_tool() {
    local package_path="${1}"
    local binary_name="${2:-${package_path##*/}}"
    local bin_path mod_path local_version remote_version

    # 1. Check if binary is installed
    bin_path="$(command -v "${binary_name}" 2>/dev/null || true)"

    if [[ -z "${bin_path}" ]]; then
        echo "Installing ${binary_name} (new)..."
        go install "${package_path}@latest"
        return
    fi

    # 2. Extract module path and local version from the installed binary
    read -r mod_path local_version < <(go version -m "${bin_path}" | awk '$1 == "mod" {print $2, $3}')

    if [[ -z "${mod_path}" ]]; then
        echo "Warning: could not determine module path for ${binary_name}. Reinstalling..."
        go install "${package_path}@latest"
        return
    fi

    # 3. Get remote version using the detected module path
    remote_version="$(go list -m -f '{{.Version}}' "${mod_path}@latest" 2>/dev/null || true)"
    if [[ -z "${remote_version}" ]]; then
        echo "Warning: could not determine latest remote version for ${mod_path}; skipping ${binary_name}." >&2
        return 1
    fi

    # 4. Compare and install
    if [[ "${local_version}" != "${remote_version}" && "v${local_version}" != "${remote_version}" ]]; then
        echo "Upgrading ${binary_name} (${local_version} -> ${remote_version})..."
        go install "${package_path}@latest"
    else
        echo "${binary_name} is up to date (${local_version})."
    fi
}

upgrade_go_tool github.com/golangci/golangci-lint/v2/cmd/golangci-lint
upgrade_go_tool golang.org/x/vuln/cmd/govulncheck
upgrade_go_tool github.com/rhysd/actionlint/cmd/actionlint
