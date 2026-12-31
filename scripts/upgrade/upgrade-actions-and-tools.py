#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Check and update pinned GitHub Actions (40-char SHA + # vX.Y.Z) and CLI tools."""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path

ACTION_RE = re.compile(
    r"(uses:\s*)([^@\s]+)@([0-9a-f]{40})(\s*#\s*)(v?[^\s]+)"
)
MAKEFILE_LINTER_RE = re.compile(r"^(LINTER_VERSION\s*\?=\s*)(v?\S+)", re.MULTILINE)
GOVULNCHECK_RE = re.compile(r"(golang\.org/x/vuln/cmd/govulncheck@)(v\S+)")
GITLEAKS_RE = re.compile(r"(github\.com/zricethezav/gitleaks/v(\d+)@)(v\S+)")
GO_LICENSES_RE = re.compile(r"(github\.com/google/go-licenses/v(\d+)@)(v\S+)")
TRIVY_VERSION_RE = re.compile(
    r"(uses:\s*aquasecurity/trivy-action@[^\n]+\n\s+with:\n"
    r"(?:[ \t][^\n]*\n|\n)*?[ \t]+version:\s*)(v\S+)"
)
SYFT_VERSION_RE = re.compile(r"(\bsyft-version:\s*)(v\S+)")


@dataclass
class Change:
    category: str
    name: str
    old_ver: str
    new_ver: str
    old_sha: str | None = None
    new_sha: str | None = None
    major_bump: bool = False
    major_skipped: bool = False
    applied: bool = False
    note: str = ""


def repo_root() -> Path:
    res = subprocess.run(
        ["git", "rev-parse", "--show-toplevel"],
        capture_output=True,
        text=True,
        check=True,
    )
    return Path(res.stdout.strip())


def gh_api(path: str) -> dict:
    res = subprocess.run(
        ["gh", "api", path],
        capture_output=True,
        text=True,
        check=True,
    )
    return json.loads(res.stdout)


def go_latest_module_version(module_path: str) -> str:
    res = subprocess.run(
        ["go", "list", "-m", "-f", "{{.Version}}", f"{module_path}@latest"],
        capture_output=True,
        text=True,
        check=True,
    )
    return res.stdout.strip()


def major_version(ver: str) -> int | None:
    m = re.match(r"^v?(\d+)", ver)
    return int(m.group(1)) if m else None


def is_major_bump(old_ver: str, new_ver: str) -> bool:
    o = major_version(old_ver)
    n = major_version(new_ver)
    return o is not None and n is not None and n > o


def github_latest_release(repo: str, cache: dict[str, str]) -> str:
    if repo not in cache:
        rel = gh_api(f"repos/{repo}/releases/latest")
        cache[repo] = rel["tag_name"]
    return cache[repo]


def github_tag_commit_sha(repo: str, tag: str, cache: dict[tuple[str, str], str]) -> str:
    key = (repo, tag)
    if key not in cache:
        commit = gh_api(f"repos/{repo}/commits/{tag}")
        cache[key] = commit["sha"]
    return cache[key]


def update_versioned_tool(
    name: str,
    pattern: re.Pattern[str],
    files: list[Path],
    file_texts: dict[Path, str],
    latest_fn,
    apply_changes: bool,
    allow_major: bool,
    changes: list[Change],
    major_note: str = "SKIPPED major bump",
) -> None:
    seen_versions = sorted(
        {m.group(2) for p in files if p in file_texts for m in pattern.finditer(file_texts[p])}
    )
    if not seen_versions:
        return
    latest = latest_fn()
    updates: dict[str, str] = {}
    for cur in seen_versions:
        major = is_major_bump(cur, latest)
        major_skipped = major and not allow_major
        should_apply = apply_changes and (cur != latest) and not major_skipped
        note = major_note if major_skipped else ""
        if should_apply:
            updates[cur] = latest
        changes.append(
            Change(
                "tool",
                name,
                cur,
                latest,
                major_bump=major,
                major_skipped=major_skipped,
                applied=should_apply,
                note=note,
            )
        )
    if not updates:
        return
    for p in files:
        if p not in file_texts:
            continue
        file_texts[p] = pattern.sub(
            lambda m: f"{m.group(1)}{updates[m.group(2)]}" if m.group(2) in updates else m.group(0),
            file_texts[p],
        )


def update_go_major_tool(
    name: str,
    pattern: re.Pattern[str],
    files: list[Path],
    file_texts: dict[Path, str],
    latest_fn,
    apply_changes: bool,
    changes: list[Change],
) -> None:
    seen_versions = sorted(
        {
            (int(m.group(2)), m.group(3))
            for p in files
            if p in file_texts
            for m in pattern.finditer(file_texts[p])
        }
    )
    if not seen_versions:
        return
    latest = latest_fn()
    latest_maj = major_version(latest)
    updates: dict[tuple[int, str], str] = {}
    for mod_major, cur in seen_versions:
        major = latest_maj is not None and latest_maj > mod_major
        should_apply = apply_changes and (cur != latest) and not major
        note = "SKIPPED major bump (Go module path /vN must also change)" if major else ""
        if should_apply:
            updates[(mod_major, cur)] = latest
        changes.append(
            Change(
                "tool",
                name,
                cur,
                latest,
                major_bump=major,
                major_skipped=major,
                applied=should_apply,
                note=note,
            )
        )
    if not updates:
        return
    for p in files:
        if p not in file_texts:
            continue
        file_texts[p] = pattern.sub(
            lambda m: (
                f"{m.group(1)}{updates[(int(m.group(2)), m.group(3))]}"
                if (int(m.group(2)), m.group(3)) in updates
                else m.group(0)
            ),
            file_texts[p],
        )


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument(
        "--dry-run",
        action="store_true",
        help="Check for updates without modifying files (default)",
    )
    mode.add_argument(
        "--apply",
        action="store_true",
        help="Apply updates to workflow files, Makefile, and Dockerfile",
    )
    parser.add_argument(
        "--allow-major",
        action="store_true",
        help="Also apply major-version bumps (default: warn and skip major bumps)",
    )
    args = parser.parse_args()
    apply_changes = args.apply

    root = repo_root()
    wf_files = sorted((root / ".github" / "workflows").glob("*.yml"))
    makefile = root / "Makefile"
    dockerfile = root / "Dockerfile"

    rel_cache: dict[str, str] = {}
    sha_cache: dict[tuple[str, str], str] = {}
    changes: list[Change] = []

    file_texts: dict[Path, str] = {}
    for p in [*wf_files, makefile, dockerfile]:
        if p.exists():
            file_texts[p] = p.read_text()

    # 1. Discover and check every distinct SHA-pinned GitHub Action (ref, version, SHA) across workflows.
    seen_actions: set[tuple[str, str, str]] = set()
    for wf in wf_files:
        for m in ACTION_RE.finditer(file_texts[wf]):
            seen_actions.add((m.group(2), m.group(5), m.group(3)))

    action_updates: dict[tuple[str, str, str], tuple[str, str]] = {}
    for action_ref, cur_ver, cur_sha in sorted(seen_actions):
        parts = action_ref.split("/")
        gh_repo = f"{parts[0]}/{parts[1]}"
        latest_tag = github_latest_release(gh_repo, rel_cache)
        latest_sha = github_tag_commit_sha(gh_repo, latest_tag, sha_cache)
        major = is_major_bump(cur_ver, latest_tag)
        needs_update = (latest_tag != cur_ver) or (latest_sha != cur_sha)
        if not needs_update:
            changes.append(
                Change("action", action_ref, cur_ver, latest_tag, cur_sha, latest_sha)
            )
            continue

        major_skipped = major and not args.allow_major
        should_apply = apply_changes and not major_skipped
        note = ""
        if major_skipped:
            note = "SKIPPED major bump (review release notes; pass --allow-major to apply)"
        if should_apply:
            action_updates[(action_ref, cur_ver, cur_sha)] = (latest_tag, latest_sha)
        changes.append(
            Change(
                "action",
                action_ref,
                cur_ver,
                latest_tag,
                cur_sha,
                latest_sha,
                major_bump=major,
                major_skipped=major_skipped,
                applied=should_apply,
                note=note,
            )
        )

    for wf in wf_files:
        if not action_updates:
            break

        def _replace_action(m: re.Match[str]) -> str:
            key = (m.group(2), m.group(5), m.group(3))
            if key not in action_updates:
                return m.group(0)
            new_tag, new_sha = action_updates[key]
            return f"{m.group(1)}{m.group(2)}@{new_sha}{m.group(4)}{new_tag}"

        file_texts[wf] = ACTION_RE.sub(_replace_action, file_texts[wf])

    # 2. Pinned tools
    # 2a. golangci-lint in Makefile
    update_versioned_tool(
        "golangci-lint",
        MAKEFILE_LINTER_RE,
        [makefile],
        file_texts,
        lambda: github_latest_release("golangci/golangci-lint", rel_cache),
        apply_changes,
        args.allow_major,
        changes,
        major_note="SKIPPED major bump (update v2 module path in Makefile too)",
    )

    # 2b. govulncheck in workflows
    update_versioned_tool(
        "govulncheck",
        GOVULNCHECK_RE,
        wf_files,
        file_texts,
        lambda: go_latest_module_version("golang.org/x/vuln"),
        apply_changes,
        args.allow_major,
        changes,
    )

    # 2c. gitleaks in workflows
    update_go_major_tool(
        "gitleaks",
        GITLEAKS_RE,
        wf_files,
        file_texts,
        lambda: github_latest_release("gitleaks/gitleaks", rel_cache),
        apply_changes,
        changes,
    )

    # 2d. Trivy CLI version in workflows
    update_versioned_tool(
        "aquasecurity/trivy",
        TRIVY_VERSION_RE,
        wf_files,
        file_texts,
        lambda: github_latest_release("aquasecurity/trivy", rel_cache),
        apply_changes,
        args.allow_major,
        changes,
    )

    # 2e. Syft CLI version in workflows
    update_versioned_tool(
        "anchore/syft",
        SYFT_VERSION_RE,
        wf_files,
        file_texts,
        lambda: github_latest_release("anchore/syft", rel_cache),
        apply_changes,
        args.allow_major,
        changes,
    )

    # 2f. go-licenses/v2 in Dockerfile
    update_go_major_tool(
        "google/go-licenses",
        GO_LICENSES_RE,
        [dockerfile],
        file_texts,
        lambda: github_latest_release("google/go-licenses", rel_cache),
        apply_changes,
        changes,
    )

    # Write modified files when --apply is enabled
    if apply_changes:
        for p, new_text in file_texts.items():
            if new_text != p.read_text():
                p.write_text(new_text)

    # Print summary table
    skipped_major = 0
    for c in changes:
        changed = (c.old_ver != c.new_ver) or (c.old_sha != c.new_sha)
        if not changed:
            status = "OK"
        elif c.applied:
            status = "UPDATED"
        elif c.major_skipped:
            status = "MAJOR!"
            skipped_major += 1
        else:
            status = "UPDATE"
        sha_info = f" ({c.new_sha[:12]})" if c.new_sha else ""
        note_info = f" -- {c.note}" if c.note else ""
        print(
            f"{status:7} [{c.category:6}] {c.name:35} "
            f"{c.old_ver:10} -> {c.new_ver:10}{sha_info}{note_info}"
        )

    if apply_changes:
        print("\nRunning actionlint...")
        subprocess.run(["actionlint"], cwd=root, check=True)
        print("actionlint: OK")

    return 3 if skipped_major else 0


if __name__ == "__main__":
    sys.exit(main())
