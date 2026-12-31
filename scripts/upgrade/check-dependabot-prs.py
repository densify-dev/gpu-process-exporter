#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""List open Dependabot PRs and optionally verify repo files cover them."""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
from pathlib import Path

DEFAULT_REPO = "densify-dev/gpu-process-exporter"
BUMP_RE = re.compile(r"\bbump\s+(\S+)\s+from\s+(\S+)\s+to\s+(\S+)", re.IGNORECASE)


def repo_root() -> Path:
    res = subprocess.run(
        ["git", "rev-parse", "--show-toplevel"],
        capture_output=True,
        text=True,
        check=True,
    )
    return Path(res.stdout.strip())


def detect_gh_repo() -> str:
    try:
        res = subprocess.run(
            ["git", "remote", "get-url", "origin"],
            capture_output=True,
            text=True,
            check=True,
        )
        url = res.stdout.strip()
        m = re.search(r"github\.com[:/]([^/]+/[^/.]+?)(?:\.git)?$", url)
        if m:
            return m.group(1)
    except subprocess.CalledProcessError:
        pass
    return DEFAULT_REPO


HEX_SHA_RE = re.compile(r"^[0-9a-fA-F]{7,40}$")
SEMVER_RE = re.compile(
    r"^v?(\d+)(?:\.(\d+))?(?:\.(\d+))?(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$"
)
DOCKER_VARIANT_RE = re.compile(r"^v?(\d+)(?:\.(\d+))?(?:\.(\d+))?-([A-Za-z][A-Za-z0-9._-]*)$")
SEMVER_PRERELEASE_PREFIXES = (
    "alpha",
    "beta",
    "rc",
    "pre",
    "dev",
    "snapshot",
    "nightly",
    "canary",
    "next",
)


def fetch_dependabot_prs(repo: str) -> list[dict]:
    res = subprocess.run(
        [
            "gh",
            "api",
            "--paginate",
            "--slurp",
            f"repos/{repo}/pulls?state=open&per_page=100",
        ],
        capture_output=True,
        text=True,
        check=True,
    )
    pages = json.loads(res.stdout) if res.stdout.strip() else []
    prs = [pr for page in pages for pr in page]
    result: list[dict] = []
    for pr in prs:
        login = (pr.get("user") or {}).get("login") or ""
        if "dependabot" not in login.lower():
            continue
        result.append(
            {
                "number": pr["number"],
                "title": pr["title"],
                "author": {"login": login},
                "headRefName": (pr.get("head") or {}).get("ref", ""),
                "url": pr["html_url"],
            }
        )
    return result


def _is_prerelease_suffix(suffix: str) -> bool:
    first = suffix.split(".", 1)[0].lower()
    if first.isdigit():
        return True
    return any(
        first == p or (first.startswith(p) and len(first) > len(p) and first[len(p)].isdigit())
        for p in SEMVER_PRERELEASE_PREFIXES
    )


def _parse_docker_variant_tag(ver: str) -> tuple[tuple[int, int, int], str] | None:
    if HEX_SHA_RE.match(ver):
        return None
    m = DOCKER_VARIANT_RE.match(ver)
    if not m:
        return None
    suffix = m.group(4)
    if _is_prerelease_suffix(suffix):
        return None
    major = int(m.group(1))
    minor = int(m.group(2)) if m.group(2) is not None else 0
    patch = int(m.group(3)) if m.group(3) is not None else 0
    return (major, minor, patch), suffix


def parse_semver(
    ver: str,
) -> tuple[int, int, int, int, tuple[tuple[int, int | str], ...]] | None:
    """Parse strict SemVer 2.0.0 into a total-order comparison key.

    Tuple layout: (major, minor, patch, is_final, prerelease_ids)
    - is_final is 1 for final releases and 0 for prereleases (so final > prerelease).
    - Each prerelease identifier is (0, int(id)) if numeric else (1, id) per SemVer 2.0.0 §11.4.3.
    - Hex commit SHAs (7-40 hex chars) are rejected and return None.
    """
    if HEX_SHA_RE.match(ver):
        return None
    m = SEMVER_RE.match(ver)
    if not m:
        return None
    major = int(m.group(1))
    minor = int(m.group(2)) if m.group(2) is not None else 0
    patch = int(m.group(3)) if m.group(3) is not None else 0
    prerelease = m.group(4)
    if prerelease is None:
        return (major, minor, patch, 1, ())
    ids: list[tuple[int, int | str]] = []
    for ident in prerelease.split("."):
        if not ident:
            return None
        if ident.isdigit():
            ids.append((0, int(ident)))
        else:
            ids.append((1, ident))
    return (major, minor, patch, 0, tuple(ids))


def version_covers(current: str, target: str) -> bool:
    if current == target:
        return True
    if HEX_SHA_RE.match(current) or HEX_SHA_RE.match(target):
        return False

    cur_docker = _parse_docker_variant_tag(current)
    tgt_docker = _parse_docker_variant_tag(target)
    if cur_docker is not None or tgt_docker is not None:
        if cur_docker is None or tgt_docker is None:
            return False
        cur_num, cur_variant = cur_docker
        tgt_num, tgt_variant = tgt_docker
        return cur_variant == tgt_variant and cur_num >= tgt_num

    cur_sv = parse_semver(current)
    tgt_sv = parse_semver(target)
    if cur_sv is not None and tgt_sv is not None:
        return cur_sv >= tgt_sv
    return False


def collect_repo_versions(root: Path) -> dict[str, set[str]]:
    versions: dict[str, set[str]] = {}

    go_mod = root / "go.mod"
    if go_mod.exists():
        for line in go_mod.read_text().splitlines():
            m = re.match(r"^\s*([^\s/]+/\S+)\s+(v\S+)", line)
            if m:
                versions.setdefault(m.group(1), set()).add(m.group(2))

    wf_dir = root / ".github" / "workflows"
    if wf_dir.is_dir():
        for wf in sorted(wf_dir.glob("*.yml")):
            for line in wf.read_text().splitlines():
                m = re.search(
                    r"uses:\s*([^@\s]+)@[0-9a-f]{40}\s*#\s*(\S+)", line
                )
                if m:
                    versions.setdefault(m.group(1), set()).add(m.group(2))
                else:
                    m2 = re.search(r"uses:\s*([^@\s]+)@(\S+)", line)
                    if m2:
                        versions.setdefault(m2.group(1), set()).add(m2.group(2))

    dockerfile = root / "Dockerfile"
    if dockerfile.exists():
        for line in dockerfile.read_text().splitlines():
            m = re.search(r"(?:ARG\s+\w+IMAGE=|FROM\s+)([^\s:]+):([^\s]+)", line)
            if m:
                versions.setdefault(m.group(1), set()).add(m.group(2))

    return versions


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo", default=detect_gh_repo(), help="GitHub owner/repo")
    parser.add_argument(
        "--verify",
        action="store_true",
        help="Verify that current repo files cover every open Dependabot PR",
    )
    parser.add_argument("--json", action="store_true", help="Output raw JSON")
    args = parser.parse_args()

    try:
        prs = fetch_dependabot_prs(args.repo)
    except subprocess.CalledProcessError as exc:
        print(f"ERROR: failed to list PRs via gh: {exc.stderr.strip()}", file=sys.stderr)
        return 1

    if args.json:
        print(json.dumps(prs, indent=2))
        return 0

    if not prs:
        print(f"No open Dependabot PRs in {args.repo}.")
        return 0

    print(f"Open Dependabot PRs in {args.repo} ({len(prs)}):")
    repo_versions = collect_repo_versions(repo_root()) if args.verify else {}
    uncovered = 0

    for pr in prs:
        num = pr["number"]
        title = pr["title"]
        url = pr["url"]
        if not args.verify:
            print(f"  #{num}: {title} ({url})")
            continue

        m = BUMP_RE.search(title)
        if not m:
            print(f"  [MANUAL]  #{num}: {title} (could not parse package/version)")
            uncovered += 1
            continue

        pkg, _old_ver, new_ver = m.groups()
        current_vers = sorted(repo_versions.get(pkg, set()))
        if current_vers and all(version_covers(c, new_ver) for c in current_vers):
            print(
                f"  [COVERED] #{num}: {pkg} -> {new_ver} "
                f"(repo has {', '.join(current_vers)})"
            )
        else:
            found = ", ".join(current_vers) if current_vers else "not found"
            print(
                f"  [MISSING] #{num}: {pkg} -> {new_ver} (repo has {found})"
            )
            uncovered += 1

    if args.verify and uncovered:
        print(
            f"\n{uncovered} Dependabot PR(s) not covered automatically.",
            file=sys.stderr,
        )
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
