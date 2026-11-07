"""Offline publisher tests. Authored only; not executed as part of this change."""
import hashlib
import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest
import zipfile

import publish


def digest(data):
    return hashlib.sha256(data).hexdigest()


class BundleTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.bundle = self.root / "release"
        self.bundle.mkdir()
        self.policy = self.root / "toolchain.json"
        self.policy.write_text(json.dumps({"format_version": 1, "go": "1.27.3", "node": "24.22.2"}), encoding="utf-8")
        self.manifest = {
            "format_version": 1, "version": "1.2.3", "source": {
                "ref": "v1.2.3", "commit": "a" * 40, "tag": "v1.2.3", "source_state": "clean",
                "commit_time": "2026-11-06T00:00:00Z"},
            "toolchain": {"go": "go1.27.3", "node": "v24.22.2", "npm": "10.0.0", "python": "3.12.0"},
            "frontend": {"sha256": "b" * 64, "lockfile_sha256": "c" * 64},
            "build": {"cgo_enabled": False, "trimpath": True, "buildvcs": False,
                      "build_time": "2026-11-06T00:00:00Z", "platform_validation": "not-run",
                      "native_agent_acceptance": "not-run"}, "artifacts": []}
        for system, arch in publish.TARGETS:
            binary = "agentrepo.exe" if system == "windows" else "agentrepo"
            binary_data = (system + arch + " synthetic fixture, NOT a real executable").encode()
            info = {"format_version": 1, "version": "1.2.3", "commit": "a" * 40,
                    "build_time": "2026-11-06T00:00:00Z", "source_state": "clean",
                    "go_version": "go1.27.3", "os": system, "arch": arch, "frontend_sha256": "b" * 64}
            members = {binary: binary_data, "BUILDINFO.json": json.dumps(info).encode(),
                       "INSTALL.txt": b"Unsigned synthetic test fixture. Do not execute."}
            name = publish.filename("1.2.3", system, arch)
            path = self.bundle / name
            if system == "windows":
                with zipfile.ZipFile(path, "w") as archive:
                    for member_name, contents in members.items():
                        archive.writestr(member_name, contents)
            else:
                with tarfile.open(path, "w:gz") as archive:
                    for member_name, contents in members.items():
                        entry = tarfile.TarInfo(member_name)
                        entry.size = len(contents)
                        archive.addfile(entry, io.BytesIO(contents))
            self.manifest["artifacts"].append({"os": system, "arch": arch, "filename": name,
                                               "sha256": publish.checksum(path), "binary_sha256": digest(binary_data),
                                               "binary_name": binary})
        (self.bundle / "COMPLETE").write_bytes(b"format_version=1\n")
        self.seal()

    def seal(self):
        path = self.bundle / "release-manifest.json"
        path.write_text(json.dumps(self.manifest), encoding="utf-8")
        names = sorted([item["filename"] for item in self.manifest["artifacts"]] + [path.name])
        (self.bundle / "SHA256SUMS").write_text("".join(publish.checksum(self.bundle / name) + "  " + name + "\n" for name in names), encoding="ascii")

    def validate(self):
        return publish.validate_bundle(self.bundle, "v1.2.3", self.policy)

    def test_complete_synthetic_bundle_validates_without_executing_members(self):
        manifest, files, validated_hashes = self.validate()
        self.assertEqual(manifest["source"]["commit"], "a" * 40)
        self.assertEqual(len(files), 9)
        self.assertEqual(set(validated_hashes), {path.name for path in files})

    def test_missing_marker_refuses(self):
        (self.bundle / "COMPLETE").unlink()
        with self.assertRaises((publish.Failure, OSError)):
            self.validate()

    def test_extra_sensitive_file_refuses(self):
        (self.bundle / ".env").write_text("fake-secret", encoding="utf-8")
        with self.assertRaises(publish.Failure):
            self.validate()

    def test_corrupt_archive_refuses(self):
        path = self.bundle / self.manifest["artifacts"][0]["filename"]
        path.write_bytes(b"corrupt")
        with self.assertRaises(publish.Failure):
            self.validate()

    def test_duplicate_target_refuses(self):
        self.manifest["artifacts"][-1] = dict(self.manifest["artifacts"][0])
        self.seal()
        with self.assertRaises(publish.Failure):
            self.validate()

    def test_metadata_disagreement_refuses_even_with_updated_outer_checksums(self):
        self.manifest["frontend"]["sha256"] = "d" * 64
        self.seal()
        with self.assertRaises(publish.Failure):
            self.validate()

    def test_traversal_member_refuses_without_extracting(self):
        item = self.manifest["artifacts"][0]
        path = self.bundle / item["filename"]
        with tarfile.open(path, "w:gz") as archive:
            entry = tarfile.TarInfo("../escape")
            entry.size = 1
            archive.addfile(entry, io.BytesIO(b"x"))
        item["sha256"] = publish.checksum(path)
        self.seal()
        with self.assertRaises(publish.Failure):
            self.validate()
        self.assertFalse((self.root / "escape").exists())

    def test_mutation_after_validation_refuses_before_api(self):
        manifest, files, validated = self.validate()
        files[0].write_bytes(b"replaced after validation")
        client = publish.GitHub("example/repo", "fake-token-not-sent")
        client.call = lambda *args, **kwargs: self.fail("API must not be called")
        with self.assertRaises(publish.Failure):
            client.publish("v1.2.3", manifest, files, validated)


class TagTests(unittest.TestCase):
    def test_only_semantic_version_tags(self):
        for tag in ("v0.0.0", "v1.2.3", "v1.2.3-rc.1"):
            self.assertTrue(publish.valid_tag(tag))
        for tag in ("main", "1.2.3", "v01.2.3", "v1.2.3-01", "v1.2.3+build", "v1.2.3\n", "v1.2.3/../main"):
            self.assertFalse(publish.valid_tag(tag))


class GitHubPolicyTests(unittest.TestCase):
    def test_existing_draft_refuses_without_write(self):
        client = publish.GitHub("example/repo", "fake-token-not-sent")
        calls = []
        def api(method, url, *args, **kwargs):
            calls.append(method)
            return [{"tag_name": "v1.2.3", "draft": True}]
        client.call = api
        with self.assertRaises(publish.Failure):
            client.ensure_no_release("v1.2.3")
        self.assertEqual(calls, ["GET"])

    def test_remote_tag_mismatch_prevents_draft_creation(self):
        client = publish.GitHub("example/repo", "fake-token-not-sent")
        client.tagged_commit = lambda tag: "b" * 40
        client.call = lambda *args, **kwargs: self.fail("no release should be created")
        with self.assertRaises(publish.Failure):
            client.publish("v1.2.3", {"source": {"commit": "a" * 40}}, [], {})

    def test_upload_failure_retains_draft_without_delete_or_publication(self):
        with tempfile.TemporaryDirectory() as name:
            path = Path(name) / "COMPLETE"
            path.write_bytes(b"format_version=1\n")
            client = publish.GitHub("example/repo", "fake-token-not-sent")
            client.tagged_commit = lambda tag: "a" * 40
            client.ensure_no_release = lambda tag: None
            calls = []
            def api(method, url, payload=None, *args, **kwargs):
                calls.append((method, url, payload))
                if url.endswith("/releases"):
                    self.assertIs(payload["draft"], True)
                    return {"id": 123, "draft": True}
                raise publish.Failure("simulated failed asset upload")
            client.call = api
            with self.assertRaises(publish.Failure):
                client.publish("v1.2.3", {"source": {"commit": "a" * 40}}, [path], {path.name: publish.checksum(path)})
            self.assertEqual([call[0] for call in calls], ["POST", "POST"])
            self.assertFalse(any(method in ("PATCH", "DELETE") for method, _, _ in calls))


if __name__ == "__main__":
    unittest.main()
