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


def fetch_dependabot_prs(repo: str) -> list[dict]:
    res = subprocess.run(
        [
            "gh",
            "pr",
            "list",
            "--repo",
            repo,
            "--state",
            "open",
            "--json",
            "number,title,author,headRefName,url",
        ],
        capture_output=True,
        text=True,
        check=True,
    )
    prs = json.loads(res.stdout)
    return [
        pr
        for pr in prs
        if "dependabot" in (pr.get("author", {}).get("login") or "").lower()
    ]


def parse_semver(ver: str) -> tuple[int, ...] | None:
    v = ver.lstrip("v")
    m = re.match(r"^(\d+)(?:\.(\d+))?(?:\.(\d+))?(?:-(\d+))?", v)
    if not m:
        return None
    parts = [int(p) for p in m.groups() if p is not None]
    return tuple(parts)


def version_covers(current: str, target: str) -> bool:
    if current.lstrip("v") == target.lstrip("v"):
        return True
    cur_t = parse_semver(current)
    tgt_t = parse_semver(target)
    if cur_t is not None and tgt_t is not None:
        max_len = max(len(cur_t), len(tgt_t))
        cur_p = cur_t + (0,) * (max_len - len(cur_t))
        tgt_p = tgt_t + (0,) * (max_len - len(tgt_t))
        return cur_p >= tgt_p
    return False


def collect_repo_versions(root: Path) -> dict[str, set[str]]:
    versions: dict[str, set[str]] = {}

    go_mod = root / "go.mod"
    if go_mod.exists():
        for line in go_mod.read_text().splitlines():
            m = re.match(r"^\s*([^\s/]+(?:/[^\s]+)+)\s+(v\S+)", line)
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
