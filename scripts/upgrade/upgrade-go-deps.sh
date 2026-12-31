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

align_k8s_structured_merge_diff() {
    python3 - <<'PY'
import re
import subprocess
import sys
from pathlib import Path

k8s_mods = ["k8s.io/apimachinery", "k8s.io/api", "k8s.io/client-go"]
res = subprocess.run(
    ["go", "list", "-m", "-f", "{{.GoMod}}", *k8s_mods],
    capture_output=True,
    text=True,
    check=True,
)

req_re = re.compile(r"^\s*(?:require\s+)?(sigs\.k8s\.io/structured-merge-diff(?:/v\d+)?|k8s\.io/kube-openapi)\s+(v\S+)")
expected_smd: dict[str, list[str]] = {}
expected_openapi: list[str] = []

for mod_path_str in res.stdout.splitlines():
    mod_file = Path(mod_path_str.strip())
    if not mod_file.exists():
        continue
    for line in mod_file.read_text().splitlines():
        m = req_re.match(line)
        if not m:
            continue
        mod, ver = m.group(1), m.group(2)
        if mod == "k8s.io/kube-openapi":
            expected_openapi.append(ver)
        else:
            expected_smd.setdefault(mod, []).append(ver)

if not expected_smd:
    print("  No sigs.k8s.io/structured-merge-diff requirement found in k8s.io/* go.mod files.", file=sys.stderr)
    sys.exit(1)

def ver_key(v: str):
    parts = re.split(r"[.\-+]", v.lstrip("v"))
    return tuple((0, int(p)) if p.isdigit() else (1, p) for p in parts)

# Current structured-merge-diff and kube-openapi entries in repo go.mod
current_mods: dict[str, str] = {}
for line in Path("go.mod").read_text().splitlines():
    m = req_re.match(line)
    if m:
        current_mods[m.group(1)] = m.group(2)

expected_pins: list[str] = []
for mod, vers in sorted(expected_smd.items()):
    ver = max(vers, key=ver_key)
    expected_pins.append(f"{mod}@{ver}")

unexpected_smd = [
    m for m in sorted(current_mods)
    if m.startswith("sigs.k8s.io/structured-merge-diff") and m not in expected_smd
]

# Include k8s.io/kube-openapi pin if an unexpected structured-merge-diff major version
# (e.g., v7 while k8s.io/* expects v6) was pulled in or if kube-openapi drifted ahead.
openapi_pin = None
if expected_openapi:
    openapi_pin = f"k8s.io/kube-openapi@{max(expected_openapi, key=ver_key)}"

# Stage 1: Pin structured-merge-diff (and drop unexpected major paths + align kube-openapi if cross-major)
stage1 = list(expected_pins)
if unexpected_smd:
    if openapi_pin:
        stage1.append(openapi_pin)
    stage1.extend(f"{m}@none" for m in unexpected_smd)

def apply_and_build(args: list[str]) -> bool:
    print(f"  Running: go get {' '.join(args)} && go mod tidy")
    if subprocess.run(["go", "get", *args]).returncode != 0:
        return False
    if subprocess.run(["go", "mod", "tidy"]).returncode != 0:
        return False
    return subprocess.run(["./build.sh"]).returncode == 0

if apply_and_build(stage1):
    sys.exit(0)

# Stage 2: If Stage 1 didn't already pin kube-openapi, try aligning it too.
if openapi_pin and openapi_pin not in stage1:
    stage2 = [*expected_pins, openapi_pin]
    if apply_and_build(stage2):
        sys.exit(0)

sys.exit(1)
PY
}

echo "==> Verifying multi-arch build via ./build.sh"
if ! ./build.sh; then
    echo ""
    echo "==> ./build.sh failed; aligning sigs.k8s.io/structured-merge-diff to k8s.io/* requirements..."
    if ! align_k8s_structured_merge_diff; then
        echo "" >&2
        echo "ERROR: ./build.sh still fails after aligning sigs.k8s.io/structured-merge-diff with k8s.io/*." >&2
        echo "Inspect the build error above and resolve the dependency conflict manually." >&2
        exit 1
    fi
    echo "==> ./build.sh succeeded after aligning sigs.k8s.io/structured-merge-diff with k8s.io/*."
fi

echo "==> go.mod diff:"
git diff go.mod || true
