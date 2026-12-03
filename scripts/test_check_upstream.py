#!/usr/bin/env python3
"""check_upstream.py 的离线单元测试（仅标准库）。"""

import contextlib
import importlib.util
import io
import json
import os
import tempfile
import unittest
from unittest import mock

MODULE_PATH = os.path.join(os.path.dirname(os.path.abspath(__file__)), "check_upstream.py")
SPEC = importlib.util.spec_from_file_location("check_upstream", MODULE_PATH)
check_upstream = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(check_upstream)

QBT_HASH_AMD64 = "a" * 64
QBT_HASH_ARM64 = "b" * 64
VUE_HASH = "c" * 64
OLD_VUE_HASH = "d" * 64


def qbt_release(qbt="5.3.1", libtorrent="2.1.3", hashes=None):
    hashes = hashes or (QBT_HASH_AMD64, QBT_HASH_ARM64)
    return {
        "tag_name": "release-%s_v%s" % (qbt, libtorrent),
        "published_at": "2026-11-24T09:31:34Z",
        "assets": [
            {"name": "x86_64-qbittorrent-nox", "digest": "sha256:" + hashes[0]},
            {"name": "aarch64-qbittorrent-nox", "digest": "sha256:" + hashes[1]},
        ],
    }


def vue_release(version="2.36.1", sha256=VUE_HASH):
    return {
        "tag_name": "v" + version,
        "published_at": "2026-09-29T08:16:28Z",
        "assets": [{"name": "vuetorrent.zip", "digest": "sha256:" + sha256}],
    }


class VersionTests(unittest.TestCase):
    def test_compare_versions(self):
        self.assertEqual(check_upstream.compare_versions("5.3.1", "5.3.1.0"), 0)
        self.assertEqual(check_upstream.compare_versions("5.3.2", "5.3.1"), 1)
        self.assertEqual(check_upstream.compare_versions("2.1.3", "2.1.10"), -1)

    def test_pick_latest_qbt_uses_libtorrent_tiebreaker(self):
        releases = [qbt_release("5.3.0", "9.0.0"), qbt_release("5.3.1", "2.1.2"),
                    qbt_release("5.3.1", "2.1.3")]
        picked = check_upstream.pick_latest_release(releases)
        self.assertEqual(picked["qbt"], "5.3.1")
        self.assertEqual(picked["libtorrent"], "2.1.3")

    def test_pick_latest_ignores_prerelease_when_stable_exists(self):
        stable = qbt_release("5.3.1")
        prerelease = qbt_release("5.4.0")
        prerelease["prerelease"] = True
        self.assertEqual(check_upstream.pick_latest_release([stable, prerelease])["qbt"], "5.3.1")

    def test_pick_latest_vue(self):
        picked = check_upstream.pick_latest_vue_release(vue_release())
        self.assertEqual(picked["version"], "2.36.1")
        self.assertEqual(picked["tag"], "v2.36.1")

    def test_missing_digest_downloads_official_asset(self):
        release = vue_release(sha256="")
        release["assets"][0]["digest"] = None
        release["assets"][0]["browser_download_url"] = (
            "https://github.com/VueTorrent/VueTorrent/releases/download/v2.37.0/vuetorrent.zip"
        )
        with mock.patch.object(check_upstream, "download_sha256", return_value=VUE_HASH) as download:
            self.assertEqual(check_upstream.asset_sha256(release, "vuetorrent.zip"), VUE_HASH)
        download.assert_called_once()

    def test_missing_asset_is_rejected(self):
        with self.assertRaises(RuntimeError):
            check_upstream.asset_sha256(vue_release(), "missing.zip")


class DecisionTests(unittest.TestCase):
    def setUp(self):
        self.upstream = check_upstream.pick_latest_release([qbt_release()])

    def test_qbt_upgrade_resets_revision(self):
        result = check_upstream.decide("5.3.0.7", "2.1.3", self.upstream,
                                       "2.36.0", "2.36.1")
        self.assertTrue(result["has_update"])
        self.assertEqual(result["new_version"], "5.3.1.0")

    def test_libtorrent_upgrade_increments_revision(self):
        result = check_upstream.decide("5.3.1.1", "2.1.2", self.upstream,
                                       "2.36.1", "2.36.1")
        self.assertEqual(result["new_version"], "5.3.1.2")

    def test_vue_only_upgrade_increments_revision(self):
        result = check_upstream.decide("5.3.1.1", "2.1.3", self.upstream,
                                       "2.35.0", "2.36.1")
        self.assertTrue(result["has_update"])
        self.assertEqual(result["new_version"], "5.3.1.2")
        self.assertIn("VueTorrent", result["reason"])

    def test_same_version_hash_change_increments_revision(self):
        result = check_upstream.decide("5.3.1.1", "2.1.3", self.upstream,
                                       "2.36.1", "2.36.1", assets_changed=True)
        self.assertEqual(result["new_version"], "5.3.1.2")

    def test_no_update_and_downgrade(self):
        result = check_upstream.decide("5.3.1.1", "2.1.3", self.upstream,
                                       "2.36.1", "2.36.1")
        self.assertFalse(result["has_update"])
        result = check_upstream.decide("5.3.1.1", "9.0.0", self.upstream,
                                       "9.0.0", "2.36.1")
        self.assertFalse(result["has_update"])

    def test_force_increments_revision(self):
        result = check_upstream.decide("5.3.1.1", "2.1.3", self.upstream,
                                       "2.36.1", "2.36.1", force=True)
        self.assertEqual(result["new_version"], "5.3.1.2")


class WriteTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.manifest = os.path.join(self.temp.name, "manifest")
        self.lock_path = os.path.join(self.temp.name, "upstream-versions.json")
        with open(self.manifest, "w", encoding="utf-8") as f:
            f.write("appname = qbittorrent\nversion = 5.3.1.1\n"
                    "changelog = old<br>libtorrent 2.1.3\n")
        self.lock = {
            "qbittorrent": {"version": "5.3.1", "libtorrent": "2.1.3",
                            "release_tag": "release-5.3.1_v2.1.3",
                            "sha256": {"amd64": OLD_VUE_HASH, "arm64": QBT_HASH_ARM64}},
            "vuetorrent": {"version": "2.36.0", "sha256": OLD_VUE_HASH},
            "fnpack": {"version": "1.2.3", "sha256": {"linux-amd64": "e" * 64}},
        }
        with open(self.lock_path, "w", encoding="utf-8") as f:
            json.dump(self.lock, f)

    def tearDown(self):
        self.temp.cleanup()

    def run_main(self, *extra):
        output = os.path.join(self.temp.name, "github-output")
        with mock.patch.object(check_upstream, "fetch_releases", return_value=[qbt_release()]), \
                mock.patch.object(check_upstream, "fetch_latest_vue_release", return_value=vue_release()), \
                contextlib.redirect_stdout(io.StringIO()):
            code = check_upstream.main(["--manifest", self.manifest,
                                        "--versions-file", self.lock_path,
                                        "--github-output", output, "--write", *extra])
        with open(output, encoding="utf-8") as f:
            outputs = dict(line.rstrip("\n").split("=", 1) for line in f if "=" in line)
        return code, outputs

    def test_write_updates_both_files_and_preserves_fnpack(self):
        code, outputs = self.run_main()
        self.assertEqual(code, 0)
        self.assertEqual(outputs["has_update"], "true")
        self.assertEqual(outputs["new_version"], "5.3.1.2")
        self.assertEqual(outputs["upstream_vue"], "2.36.1")
        with open(self.manifest, encoding="utf-8") as f:
            manifest = f.read()
        self.assertIn("version = 5.3.1.2", manifest)
        self.assertIn("Rust 网关", manifest)
        self.assertIn("VueTorrent 2.36.1", manifest)
        self.assertEqual(manifest.count("changelog ="), 1)
        with open(self.lock_path, encoding="utf-8") as f:
            lock = json.load(f)
        self.assertEqual(lock["vuetorrent"]["version"], "2.36.1")
        self.assertEqual(lock["qbittorrent"]["sha256"]["amd64"], QBT_HASH_AMD64)
        self.assertEqual(lock["fnpack"], self.lock["fnpack"])

    def test_missing_lock_returns_2(self):
        os.remove(self.lock_path)
        with mock.patch.object(check_upstream, "fetch_releases") as fetch, \
                contextlib.redirect_stdout(io.StringIO()):
            code = check_upstream.main(["--manifest", self.manifest,
                                        "--versions-file", self.lock_path, "--write"])
        self.assertEqual(code, 2)
        fetch.assert_not_called()

    def test_vue_fetch_failure_returns_5(self):
        with mock.patch.object(check_upstream, "fetch_releases", return_value=[qbt_release()]), \
                mock.patch.object(check_upstream, "fetch_latest_vue_release",
                                  side_effect=RuntimeError("offline")), \
                contextlib.redirect_stdout(io.StringIO()):
            code = check_upstream.main(["--manifest", self.manifest,
                                        "--versions-file", self.lock_path, "--write"])
        self.assertEqual(code, 5)


if __name__ == "__main__":
    unittest.main()
