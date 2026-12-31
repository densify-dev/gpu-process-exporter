#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Unit tests for scripts/upgrade/upgrade-actions-and-tools.py."""

from __future__ import annotations

import importlib.util
import io
import sys
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest import mock

SHA_V2 = "2" * 40
SHA_V3_0 = "3" * 40
SHA_V3_1 = "a" * 40


def load_module():
    path = Path(__file__).with_name("upgrade-actions-and-tools.py")
    spec = importlib.util.spec_from_file_location("upgrade_actions_and_tools", path)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = mod
    spec.loader.exec_module(mod)
    return mod


MOD = load_module()


class UpgradeActionsAndToolsTests(unittest.TestCase):
    def _run_main(
        self,
        tmp_root: Path,
        argv: list[str],
        releases: dict[str, str],
        shas: dict[tuple[str, str], str],
    ) -> tuple[int, str]:
        buf = io.StringIO()
        with (
            mock.patch.object(MOD, "repo_root", return_value=tmp_root),
            mock.patch.object(
                MOD,
                "github_latest_release",
                side_effect=lambda repo, cache: releases[repo],
            ),
            mock.patch.object(
                MOD,
                "github_tag_commit_sha",
                side_effect=lambda repo, tag, cache: shas[(repo, tag)],
            ),
            mock.patch.object(MOD.subprocess, "run", return_value=mock.Mock(returncode=0)),
            mock.patch.object(sys, "argv", ["upgrade-actions-and-tools.py", *argv]),
            redirect_stdout(buf),
        ):
            rc = MOD.main()
        return rc, buf.getvalue()

    def test_mixed_action_versions_enforce_major_guard_per_occurrence(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            wf_dir = root / ".github" / "workflows"
            wf_dir.mkdir(parents=True)
            wf1 = wf_dir / "a.yml"
            wf2 = wf_dir / "b.yml"
            wf1.write_text(f"      - uses: actions/checkout@{SHA_V3_0} # v3.0.0\n")
            wf2.write_text(f"      - uses: actions/checkout@{SHA_V2} # v2.0.0\n")

            releases = {"actions/checkout": "v3.1.0"}
            shas = {("actions/checkout", "v3.1.0"): SHA_V3_1}

            # Without --allow-major: wf1 updates v3.0.0 -> v3.1.0, wf2 stays on v2.0.0, exit code 3.
            rc, out = self._run_main(root, ["--apply"], releases, shas)
            self.assertEqual(rc, 3, msg=out)
            self.assertIn(f"actions/checkout@{SHA_V3_1} # v3.1.0", wf1.read_text())
            self.assertIn(f"actions/checkout@{SHA_V2} # v2.0.0", wf2.read_text())
            self.assertIn("MAJOR!", out)

            # With --allow-major: wf2 also updates v2.0.0 -> v3.1.0, exit code 0.
            rc, out = self._run_main(root, ["--apply", "--allow-major"], releases, shas)
            self.assertEqual(rc, 0, msg=out)
            self.assertIn(f"actions/checkout@{SHA_V3_1} # v3.1.0", wf1.read_text())
            self.assertIn(f"actions/checkout@{SHA_V3_1} # v3.1.0", wf2.read_text())

    def test_first_workflow_up_to_date_still_checks_remaining_workflows(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            wf_dir = root / ".github" / "workflows"
            wf_dir.mkdir(parents=True)
            wf1 = wf_dir / "a.yml"
            wf2 = wf_dir / "b.yml"
            wf3 = wf_dir / "c.yml"
            wf1.write_text(f"      - uses: actions/checkout@{SHA_V3_1} # v3.1.0\n")
            wf2.write_text(f"      - uses: actions/checkout@{SHA_V2} # v2.0.0\n")
            wf3.write_text(f"      - uses: actions/checkout@{SHA_V3_0} # v3.0.0\n")

            releases = {"actions/checkout": "v3.1.0"}
            shas = {("actions/checkout", "v3.1.0"): SHA_V3_1}

            rc, out = self._run_main(root, ["--apply"], releases, shas)
            self.assertEqual(rc, 3, msg=out)
            self.assertIn(f"actions/checkout@{SHA_V3_1} # v3.1.0", wf1.read_text())
            self.assertIn(f"actions/checkout@{SHA_V2} # v2.0.0", wf2.read_text())
            self.assertIn(f"actions/checkout@{SHA_V3_1} # v3.1.0", wf3.read_text())

    def test_mixed_tool_and_go_major_versions_enforce_guard_per_occurrence(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            wf_dir = root / ".github" / "workflows"
            wf_dir.mkdir(parents=True)
            wf1 = wf_dir / "a.yml"
            wf2 = wf_dir / "b.yml"
            wf1.write_text(
                "        syft-version: v2.0.0\n"
                "        run: go install github.com/zricethezav/gitleaks/v9@v9.0.0\n"
            )
            wf2.write_text(
                "        syft-version: v1.0.0\n"
                "        run: go install github.com/zricethezav/gitleaks/v8@v8.1.0\n"
            )

            releases = {
                "anchore/syft": "v2.1.0",
                "gitleaks/gitleaks": "v9.1.0",
            }
            rc, out = self._run_main(root, ["--apply"], releases, {})
            self.assertEqual(rc, 3, msg=out)
            self.assertIn("syft-version: v2.1.0", wf1.read_text())
            self.assertIn("syft-version: v1.0.0", wf2.read_text())
            self.assertIn("gitleaks/v9@v9.1.0", wf1.read_text())
            self.assertIn("gitleaks/v8@v8.1.0", wf2.read_text())

            # Even with --allow-major, Go /vN major path bump remains skipped and returns exit code 3.
            rc, out = self._run_main(root, ["--apply", "--allow-major"], releases, {})
            self.assertEqual(rc, 3, msg=out)
            self.assertIn("syft-version: v2.1.0", wf2.read_text())
            self.assertIn("gitleaks/v8@v8.1.0", wf2.read_text())


if __name__ == "__main__":
    unittest.main()
