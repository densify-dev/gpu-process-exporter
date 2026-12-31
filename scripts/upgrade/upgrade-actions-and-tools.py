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

    # 1. Discover and check all SHA-pinned GitHub Actions across workflows.
    seen_actions: dict[str, tuple[str, str]] = {}
    for wf in wf_files:
        for m in ACTION_RE.finditer(file_texts[wf]):
            action_ref = m.group(2)
            # Handle sub-path actions like owner/repo/path
            parts = action_ref.split("/")
            gh_repo = f"{parts[0]}/{parts[1]}"
            seen_actions.setdefault(action_ref, (m.group(5), m.group(3)))

    action_updates: dict[str, tuple[str, str]] = {}
    for action_ref, (cur_ver, cur_sha) in sorted(seen_actions.items()):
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

        should_apply = apply_changes and (not major or args.allow_major)
        note = ""
        if major and not args.allow_major:
            note = "SKIPPED major bump (review release notes; pass --allow-major to apply)"
        if should_apply:
            action_updates[action_ref] = (latest_tag, latest_sha)
        changes.append(
            Change(
                "action",
                action_ref,
                cur_ver,
                latest_tag,
                cur_sha,
                latest_sha,
                major_bump=major,
                applied=should_apply,
                note=note,
            )
        )

    for wf in wf_files:
        if not action_updates:
            break

        def _replace_action(m: re.Match[str]) -> str:
            ref = m.group(2)
            if ref not in action_updates:
                return m.group(0)
            new_tag, new_sha = action_updates[ref]
            return f"{m.group(1)}{ref}@{new_sha}{m.group(4)}{new_tag}"

        file_texts[wf] = ACTION_RE.sub(_replace_action, file_texts[wf])

    # 2. Pinned tools
    # 2a. golangci-lint in Makefile
    if makefile in file_texts:
        m = MAKEFILE_LINTER_RE.search(file_texts[makefile])
        if m:
            cur = m.group(2)
            latest = github_latest_release("golangci/golangci-lint", rel_cache)
            major = is_major_bump(cur, latest)
            should_apply = apply_changes and (cur != latest) and (not major or args.allow_major)
            note = "SKIPPED major bump (update v2 module path in Makefile too)" if (major and not args.allow_major) else ""
            if should_apply:
                file_texts[makefile] = MAKEFILE_LINTER_RE.sub(
                    rf"\g<1>{latest}", file_texts[makefile]
                )
            changes.append(Change("tool", "golangci-lint", cur, latest, major_bump=major, applied=should_apply, note=note))

    # 2b. govulncheck in workflows
    govuln_cur = None
    for wf in wf_files:
        m = GOVULNCHECK_RE.search(file_texts[wf])
        if m:
            govuln_cur = m.group(2)
            break
    if govuln_cur:
        latest = go_latest_module_version("golang.org/x/vuln")
        major = is_major_bump(govuln_cur, latest)
        should_apply = apply_changes and (govuln_cur != latest) and (not major or args.allow_major)
        note = "SKIPPED major bump" if (major and not args.allow_major) else ""
        if should_apply:
            for wf in wf_files:
                file_texts[wf] = GOVULNCHECK_RE.sub(rf"\g<1>{latest}", file_texts[wf])
        changes.append(Change("tool", "govulncheck", govuln_cur, latest, major_bump=major, applied=should_apply, note=note))

    # 2c. gitleaks in workflows
    gitleaks_cur = None
    gitleaks_mod_major = None
    for wf in wf_files:
        m = GITLEAKS_RE.search(file_texts[wf])
        if m:
            gitleaks_mod_major = int(m.group(2))
            gitleaks_cur = m.group(3)
            break
    if gitleaks_cur:
        latest = github_latest_release("gitleaks/gitleaks", rel_cache)
        latest_maj = major_version(latest)
        major = latest_maj is not None and gitleaks_mod_major is not None and latest_maj > gitleaks_mod_major
        should_apply = apply_changes and (gitleaks_cur != latest) and not major
        note = "SKIPPED major bump (Go module path /vN must also change)" if major else ""
        if should_apply:
            for wf in wf_files:
                file_texts[wf] = GITLEAKS_RE.sub(rf"\g<1>{latest}", file_texts[wf])
        changes.append(Change("tool", "gitleaks", gitleaks_cur, latest, major_bump=major, applied=should_apply, note=note))

    # 2d. Trivy CLI version in workflows
    trivy_cur = None
    for wf in wf_files:
        m = TRIVY_VERSION_RE.search(file_texts[wf])
        if m:
            trivy_cur = m.group(2)
            break
    if trivy_cur:
        latest = github_latest_release("aquasecurity/trivy", rel_cache)
        major = is_major_bump(trivy_cur, latest)
        should_apply = apply_changes and (trivy_cur != latest) and (not major or args.allow_major)
        note = "SKIPPED major bump" if (major and not args.allow_major) else ""
        if should_apply:
            for wf in wf_files:
                file_texts[wf] = TRIVY_VERSION_RE.sub(rf"\g<1>{latest}", file_texts[wf])
        changes.append(Change("tool", "aquasecurity/trivy", trivy_cur, latest, major_bump=major, applied=should_apply, note=note))

    # 2e. Syft CLI version in workflows
    syft_cur = None
    for wf in wf_files:
        m = SYFT_VERSION_RE.search(file_texts[wf])
        if m:
            syft_cur = m.group(2)
            break
    if syft_cur:
        latest = github_latest_release("anchore/syft", rel_cache)
        major = is_major_bump(syft_cur, latest)
        should_apply = apply_changes and (syft_cur != latest) and (not major or args.allow_major)
        note = "SKIPPED major bump" if (major and not args.allow_major) else ""
        if should_apply:
            for wf in wf_files:
                file_texts[wf] = SYFT_VERSION_RE.sub(rf"\g<1>{latest}", file_texts[wf])
        changes.append(Change("tool", "anchore/syft", syft_cur, latest, major_bump=major, applied=should_apply, note=note))

    # 2f. go-licenses/v2 in Dockerfile
    if dockerfile in file_texts:
        m = GO_LICENSES_RE.search(file_texts[dockerfile])
        if m:
            mod_major = int(m.group(2))
            cur = m.group(3)
            latest = github_latest_release("google/go-licenses", rel_cache)
            latest_maj = major_version(latest)
            major = latest_maj is not None and latest_maj > mod_major
            should_apply = apply_changes and (cur != latest) and not major
            note = "SKIPPED major bump (Go module path /vN must also change)" if major else ""
            if should_apply:
                file_texts[dockerfile] = GO_LICENSES_RE.sub(
                    rf"\g<1>{latest}", file_texts[dockerfile]
                )
            changes.append(Change("tool", "google/go-licenses", cur, latest, major_bump=major, applied=should_apply, note=note))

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
        elif c.major_bump and not args.allow_major:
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
