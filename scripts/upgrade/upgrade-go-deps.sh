#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Upgrade all Go dependencies, verify k8s.io/* alignment, and run ./build.sh.
set -euo pipefail

DRY_RUN=false

usage() {
    cat <<'EOF'
Usage: upgrade-go-deps.sh [options]

Options:
  --dry-run   Show available direct/indirect module updates without editing go.mod
  -h, --help  Show this help
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --dry-run) DRY_RUN=true ;;
        -h|--help) usage; exit 0 ;;
        *) echo "Unknown option: $1" >&2; usage >&2; exit 2 ;;
    esac
    shift
done

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "${REPO_ROOT}"

if [[ "${DRY_RUN}" == "true" ]]; then
    echo "==> Checking available Go module updates for go.mod (dry run)..."
    python3 - <<'PY'
import json
import re
import subprocess
from pathlib import Path

in_gomod = set()
for line in Path("go.mod").read_text().splitlines():
    m = re.match(r"^\s*([^\s/]+(?:/[^\s]+)+)\s+(v\S+)", line)
    if m:
        in_gomod.add(m.group(1))

res = subprocess.run(
    ["go", "list", "-m", "-u", "-json", "all"],
    capture_output=True,
    text=True,
    check=True,
)
dec = json.JSONDecoder()
idx = 0
text = res.stdout
found = 0
while idx < len(text):
    while idx < len(text) and text[idx].isspace():
        idx += 1
    if idx >= len(text):
        break
    obj, idx = dec.raw_decode(text, idx)
    path = obj.get("Path")
    upd = obj.get("Update")
    if path in in_gomod and upd:
        suffix = " (indirect)" if obj.get("Indirect") else ""
        print(f"  {path}: {obj['Version']} -> {upd['Version']}{suffix}")
        found += 1
if found == 0:
    print("  All modules in go.mod are up to date.")
PY
    exit 0
fi

echo "==> Running go get -u -t ./... && go mod tidy"
go get -u -t ./...
go mod tidy

echo "==> Checking k8s.io/* version alignment and go-nvml version"
python3 - <<'PY'
import re
import sys
from pathlib import Path

mods = {}
for line in Path("go.mod").read_text().splitlines():
    m = re.match(r"^\s*([^\s/]+(?:/[^\s]+)+)\s+(v\S+)", line)
    if m:
        mods[m.group(1)] = m.group(2)

k8s_keys = ["k8s.io/api", "k8s.io/apimachinery", "k8s.io/client-go"]
k8s_vers = {k: mods.get(k, "MISSING") for k in k8s_keys}
for k, v in k8s_vers.items():
    print(f"  {k}: {v}")

if len(set(k8s_vers.values())) != 1:
    print("ERROR: k8s.io/* direct modules are NOT aligned to the same version!", file=sys.stderr)
    sys.exit(1)

print(f"  github.com/NVIDIA/go-nvml: {mods.get('github.com/NVIDIA/go-nvml', 'MISSING')}")
PY

echo "==> Verifying multi-arch build via ./build.sh"
if ! ./build.sh; then
    echo "" >&2
    echo "ERROR: ./build.sh failed after Go dependency upgrade." >&2
    echo "Check if k8s.io/api or k8s.io/apimachinery conflicts with sigs.k8s.io/structured-merge-diff" >&2
    echo "in go.mod/go.sum, fix the version pin, and re-run ./build.sh." >&2
    exit 1
fi

echo "==> go.mod diff:"
git diff go.mod || true
