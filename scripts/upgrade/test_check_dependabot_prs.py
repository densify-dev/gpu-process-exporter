#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Unit tests for scripts/upgrade/check-dependabot-prs.py."""

from __future__ import annotations

import importlib.util
import json
import os
import shutil
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock


def load_module():
    path = Path(__file__).with_name("check-dependabot-prs.py")
    spec = importlib.util.spec_from_file_location("check_dependabot_prs", path)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


MOD = load_module()


class CheckDependabotPrsTests(unittest.TestCase):
    def test_semver_prerelease_ordering(self):
        # Prereleases never cover the corresponding final release.
        self.assertFalse(MOD.version_covers("v0.13.5-1", "v0.13.5"))
        self.assertFalse(MOD.version_covers("v1.2.3-rc.1", "v1.2.3"))
        self.assertFalse(MOD.version_covers("v1.2.3-rc1", "v1.2.3"))

        # Final releases cover prereleases of the same version.
        self.assertTrue(MOD.version_covers("v0.13.5", "v0.13.5-1"))
        self.assertTrue(MOD.version_covers("v1.2.3", "v1.2.3-rc.1"))

        # Prerelease-to-prerelease ordering compares numeric identifiers numerically.
        self.assertTrue(MOD.version_covers("v0.13.5-1", "v0.13.5-0"))
        self.assertFalse(MOD.version_covers("v0.13.5-0", "v0.13.5-1"))
        self.assertTrue(MOD.version_covers("v1.2.3-rc.10", "v1.2.3-rc.2"))
        self.assertFalse(MOD.version_covers("v1.2.3-rc.2", "v1.2.3-rc.10"))

        # Standard SemVer releases.
        self.assertTrue(MOD.version_covers("v0.38.0", "v0.37.4"))
        self.assertTrue(MOD.version_covers("v3.5.0", "v3"))
        self.assertFalse(MOD.version_covers("v3.4.0", "v3.5.0"))

    def test_hex_sha_requires_exact_match(self):
        self.assertFalse(MOD.version_covers("0abc123", "0def456"))
        self.assertFalse(MOD.version_covers("9abc123", "v5.0.0"))
        self.assertFalse(MOD.version_covers("v5.0.0", "0abc123"))
        self.assertTrue(MOD.version_covers("0abc123", "0abc123"))

    def test_docker_variant_suffix_handling(self):
        self.assertTrue(MOD.version_covers("1.28-trixie", "1.27-trixie"))
        self.assertFalse(MOD.version_covers("1.27-trixie", "1.28-trixie"))
        self.assertFalse(MOD.version_covers("1.28-alpine", "1.27-trixie"))
        self.assertFalse(MOD.version_covers("1.28-trixie", "1.28"))

    def test_fetch_dependabot_prs_paginates_all_pages(self):
        page1 = [
            {
                "number": i,
                "title": f"Regular PR {i}",
                "user": {"login": "alice"},
                "head": {"ref": f"feat/{i}"},
                "html_url": f"https://example/pull/{i}",
            }
            for i in range(1, 35)
        ]
        page2 = [
            {
                "number": 99,
                "title": "Bump foo/bar from 1.0.0 to 1.1.0",
                "user": {"login": "dependabot[bot]"},
                "head": {"ref": "dependabot/go_modules/foo/bar-1.1.0"},
                "html_url": "https://example/pull/99",
            }
        ]
        fake_res = mock.Mock(stdout=json.dumps([page1, page2]))
        with mock.patch.object(MOD.subprocess, "run", return_value=fake_res) as run_mock:
            prs = MOD.fetch_dependabot_prs("org/repo")
        self.assertEqual(len(prs), 1)
        self.assertEqual(prs[0]["number"], 99)
        self.assertEqual(prs[0]["author"]["login"], "dependabot[bot]")
        cmd = run_mock.call_args.args[0]
        self.assertIn("--paginate", cmd)
        self.assertIn("--slurp", cmd)


class RunUpgradeCoverageExitTests(unittest.TestCase):
    def _run_orchestrator_with_verify_rc(self, verify_rc: int) -> subprocess.CompletedProcess[str]:
        run_upgrade_src = Path(__file__).with_name("run-upgrade.sh")
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            scripts_dir = tmp_path / "scripts"
            bin_dir = tmp_path / "bin"
            scripts_dir.mkdir()
            bin_dir.mkdir()

            def write_exec(path: Path, content: str) -> None:
                path.write_text(content)
                path.chmod(path.stat().st_mode | stat.S_IXUSR)

            # Copy the real run-upgrade.sh under test into the isolated script directory.
            run_upgrade_dst = scripts_dir / "run-upgrade.sh"
            shutil.copy2(run_upgrade_src, run_upgrade_dst)

            # Minimal git repo + stub docker CLI and sibling scripts.
            subprocess.run(["git", "init", "-q"], cwd=tmp_path, check=True)
            write_exec(bin_dir / "docker", "#!/usr/bin/env bash\nexit 0\n")
            write_exec(scripts_dir / "upgrade-go.sh", "#!/usr/bin/env bash\nexit 0\n")
            write_exec(scripts_dir / "upgrade-go-deps.sh", "#!/usr/bin/env bash\nexit 0\n")
            write_exec(scripts_dir / "verify.sh", "#!/usr/bin/env bash\nexit 0\n")
            write_exec(scripts_dir / "upgrade-actions-and-tools.py", "import sys; sys.exit(0)\n")
            write_exec(
                scripts_dir / "check-dependabot-prs.py",
                (
                    "import sys\n"
                    f"if '--verify' in sys.argv: sys.exit({verify_rc})\n"
                    "sys.exit(0)\n"
                ),
            )

            env = os.environ.copy()
            env["PATH"] = f"{bin_dir}:{env.get('PATH', '')}"
            return subprocess.run(
                ["bash", str(run_upgrade_dst)],
                cwd=tmp_path,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )

    def test_operational_failure_rc1_propagates(self):
        res = self._run_orchestrator_with_verify_rc(1)
        self.assertEqual(res.returncode, 1, msg=res.stdout + res.stderr)
        self.assertNotIn("not covered automatically", res.stdout)

    def test_uncovered_prs_rc2_prints_note_and_exits_zero(self):
        res = self._run_orchestrator_with_verify_rc(2)
        self.assertEqual(res.returncode, 0, msg=res.stdout + res.stderr)
        self.assertIn("not covered automatically", res.stdout)

    def test_covered_rc0_exits_zero_without_note(self):
        res = self._run_orchestrator_with_verify_rc(0)
        self.assertEqual(res.returncode, 0, msg=res.stdout + res.stderr)
        self.assertNotIn("not covered automatically", res.stdout)


if __name__ == "__main__":
    unittest.main()
