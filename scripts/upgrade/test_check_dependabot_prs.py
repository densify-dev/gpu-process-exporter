#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Unit tests for scripts/upgrade/check-dependabot-prs.py."""

from __future__ import annotations

import importlib.util
import json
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


if __name__ == "__main__":
    unittest.main()
