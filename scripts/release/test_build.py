"""Offline authored tests for build.py. These tests have NOT been executed.

No real git/npm/go process or network is used, including in orchestration tests.
Run only after explicit authorization, on Linux with Python 3.12+.
"""
from __future__ import annotations

import contextlib
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import stat
import sys
import tarfile
import tempfile
import unittest
from unittest import mock
import zipfile

SPEC = importlib.util.spec_from_file_location("agentrepo_release_build", Path(__file__).with_name("build.py"))
build = importlib.util.module_from_spec(SPEC)
assert SPEC and SPEC.loader
SPEC.loader.exec_module(build)

COMMIT = "a" * 40
EPOCH = 1700000000
TIME = "2023-11-14T22:13:20Z"
POLICY = {"format_version": 1, "go": "1.27.3", "node": "24.22.2"}
TOOLS = {"go": "go1.27.3", "node": "v24.22.2", "npm": "11.0.0", "python": "3.12.0"}


def info(system="linux", arch="amd64"):
    return {"format_version": 1, "version": "1.2.3", "commit": COMMIT,
            "build_time": TIME, "source_state": "clean", "go_version": "go1.27.3",
            "os": system, "arch": arch, "frontend_sha256": "b" * 64}


def archive_source_bytes():
    variables = "\n".join("    " + name + ' = "development"' for name in build.INJECTED_VARS)
    return {
        "scripts/release/toolchain.json": build.json_bytes(POLICY),
        "cmd/agentrepo/version.go": ("package main\nvar (\n" + variables + "\n)\n").encode(),
        "web/package-lock.json": b'{"lockfileVersion":3}\n',
        "web/package.json": b'{"scripts":{"build":"fixture-only"}}\n',
        "web/dist/index.html": b"STALE EXPORTED FRONTEND MUST BE REMOVED",
    }


class RefTests(unittest.TestCase):
    def test_fixed_refs_only(self):
        good = ["a" * 40, "b" * 64, "v0.0.0", "v1.2.3", "v1.2.3-rc.1"]
        for value in good:
            with self.subTest(ref=value):
                self.assertTrue(build.valid_ref(value))
        bad = ["main", "origin/main", "HEAD", "HEAD~1", "v1", "v1.2", "refs/tags/v1.2.3",
               "v01.2.3", "v1.2.3-01", "v1.2.3-rc..1", "v1.2.3+build.5", "v1.2.3;id", "a" * 39,
               "A" * 40, "a" * 40 + "^{commit}", "v1.2.3\n", "--help", "../main", ""]
        for value in bad:
            with self.subTest(ref=value):
                self.assertFalse(build.valid_ref(value))

    def test_archive_names_cover_six_targets(self):
        names = [build.artifact_filename("1.2.3", *target) for target in build.TARGETS]
        self.assertEqual(len(set(names)), 6)
        self.assertEqual(sum(name.endswith(".zip") for name in names), 2)
        self.assertEqual(sum(name.endswith(".tar.gz") for name in names), 4)
        self.assertEqual(build.artifact_filename("dev-" + "a" * 12, "windows", "arm64"),
                         "agentrepo_dev-aaaaaaaaaaaa_windows_arm64.zip")
        for version in ("../escape", "1.2.3/evil", "v1.2.3", "1.2.3\n"):
            with self.assertRaises(build.BuildError):
                build.artifact_filename(version, "linux", "amd64")
        with self.assertRaises(build.BuildError):
            build.artifact_filename("1.2.3", "linux", "386")


class PackagingTests(unittest.TestCase):
    def package(self, root, system, epoch=EPOCH):
        data = info(system)
        binary = root / "input-binary"
        binary.write_bytes(b"compiled bytes only\x00\xff")
        destination = root / build.artifact_filename(data["version"], system, "amd64")
        build.package_binary(binary, data, build.INSTALL_TEXT, destination, epoch)
        return destination, data

    def test_tar_is_deterministic_and_exact_whitelist(self):
        with tempfile.TemporaryDirectory() as name:
            root = Path(name)
            first = root / "first"
            second = root / "second"
            first.mkdir()
            second.mkdir()
            archive, metadata = self.package(first, "linux")
            again, _ = self.package(second, "linux")
            self.assertEqual(archive.read_bytes(), again.read_bytes())
            with tarfile.open(archive, "r:gz") as stream:
                self.assertEqual(stream.getnames(), ["BUILDINFO.json", "INSTALL.txt", "agentrepo"])
                for member in stream.getmembers():
                    self.assertTrue(member.isfile())
                    self.assertEqual((member.uid, member.gid, member.uname, member.gname), (0, 0, "", ""))
                    self.assertEqual(member.mtime, EPOCH)
                    self.assertEqual(member.mode, 0o755 if member.name == "agentrepo" else 0o644)
                self.assertEqual(json.load(stream.extractfile("BUILDINFO.json")), metadata)
                self.assertEqual(stream.extractfile("agentrepo").read(), b"compiled bytes only\x00\xff")

    def test_zip_is_deterministic_exact_whitelist_and_1980_clamped(self):
        with tempfile.TemporaryDirectory() as name:
            root = Path(name)
            first, second = root / "first", root / "second"
            first.mkdir()
            second.mkdir()
            archive, metadata = self.package(first, "windows", epoch=0)
            again, _ = self.package(second, "windows", epoch=0)
            self.assertEqual(archive.read_bytes(), again.read_bytes())
            with zipfile.ZipFile(archive) as stream:
                self.assertEqual(stream.namelist(), ["BUILDINFO.json", "INSTALL.txt", "agentrepo.exe"])
                for member in stream.infolist():
                    self.assertEqual(member.date_time, (1980, 1, 1, 0, 0, 0))
                    self.assertEqual(stat.S_IMODE(member.external_attr >> 16), 0o644)
                    self.assertFalse(member.is_dir())
                self.assertEqual(json.loads(stream.read("BUILDINFO.json")), metadata)
                self.assertEqual(set(metadata), build.INFO_KEYS)

    def test_packaging_refuses_existing_archive_and_extra_metadata(self):
        with tempfile.TemporaryDirectory() as name:
            root = Path(name)
            archive, metadata = self.package(root, "linux")
            with self.assertRaises(build.BuildError):
                build.package_binary(root / "input-binary", metadata, build.INSTALL_TEXT, archive, EPOCH)
            bad = dict(metadata, home="/private/user/path")
            with self.assertRaises(build.BuildError):
                build.validate_info(bad)

    def test_checksums_sorted_without_self_or_complete(self):
        with tempfile.TemporaryDirectory() as name:
            root = Path(name)
            names = [build.artifact_filename("1.2.3", *target) for target in build.TARGETS]
            names += ["release-manifest.json"]
            for item in names:
                (root / item).write_bytes(item.encode())
            (root / "COMPLETE").write_bytes(b"format_version=1\n")
            build.write_checksums(root, list(reversed(names)))
            lines = (root / "SHA256SUMS").read_text().splitlines()
            self.assertEqual([line.split("  ", 1)[1] for line in lines], sorted(names))
            self.assertEqual(len(lines), 7)
            for line in lines:
                digest, item = line.split("  ", 1)
                self.assertEqual(digest, hashlib.sha256(item.encode()).hexdigest())
            self.assertNotIn("COMPLETE", "\n".join(lines))
            with self.assertRaises(build.BuildError):
                build.write_checksums(root, ["../outside"])


class SourceSafetyTests(unittest.TestCase):
    def test_frontend_digest_has_documented_framing_and_order(self):
        with tempfile.TemporaryDirectory() as name:
            root = Path(name)
            (root / "assets").mkdir()
            (root / "index.html").write_bytes(b"page")
            (root / "assets" / "z.js").write_bytes(b"javascript")
            expected = hashlib.sha256()
            for filename, content in [("assets/z.js", b"javascript"), ("index.html", b"page")]:
                expected.update(b"file\0" + filename.encode() + b"\0" + str(len(content)).encode() + b"\0" + content + b"\0")
            self.assertEqual(build.frontend_digest(root), expected.hexdigest())
            (root / "assets" / "z.js").write_bytes(b"different")
            self.assertNotEqual(build.frontend_digest(root), expected.hexdigest())

    @unittest.skipUnless(sys.platform.startswith("linux"), "symlink semantics are for supported Linux host")
    def test_frontend_and_output_symlinks_are_rejected(self):
        with tempfile.TemporaryDirectory() as name:
            root = Path(name)
            web = root / "web"
            web.mkdir()
            (web / "index.html").write_bytes(b"page")
            (web / "leak").symlink_to(root / "outside")
            with self.assertRaises(build.BuildError):
                build.frontend_digest(web)
            real_parent = root / "actual"
            real_parent.mkdir()
            (root / "linked").symlink_to(real_parent, target_is_directory=True)
            with self.assertRaises(build.BuildError):
                build.output_path(str(root / "linked" / "release"), root)

    def test_actual_env_files_rejected_but_examples_allowed(self):
        with tempfile.TemporaryDirectory() as name:
            web = Path(name)
            for example in (".env.example", ".env.local.sample"):
                (web / example).write_text("documented placeholder")
            build.check_dotenv(web)
            (web / ".env.production").write_text("VITE_SECRET=not-for-release")
            with self.assertRaises(build.BuildError):
                build.check_dotenv(web)

    def test_exported_source_requires_matching_policy_and_metadata_cli(self):
        with tempfile.TemporaryDirectory() as name:
            root = Path(name)
            (root / "scripts" / "release").mkdir(parents=True)
            (root / "web").mkdir()
            (root / "cmd" / "agentrepo").mkdir(parents=True)
            policy_file = root / "scripts" / "release" / "toolchain.json"
            policy_file.write_bytes(build.json_bytes(POLICY))
            (root / "web" / "package-lock.json").write_text("{}")
            with self.assertRaises(build.BuildError):
                build.exported_contract(root, POLICY)
            (root / "cmd" / "agentrepo" / "version.go").write_bytes(archive_source_bytes()["cmd/agentrepo/version.go"])
            build.exported_contract(root, POLICY)
            policy_file.write_bytes(build.json_bytes(dict(POLICY, node="0.0.0")))
            with self.assertRaises(build.BuildError):
                build.exported_contract(root, POLICY)

    def test_tar_data_filter_blocks_escaping_source(self):
        with tempfile.TemporaryDirectory() as name:
            root = Path(name)
            archive = root / "source.tar"
            with tarfile.open(archive, "w") as stream:
                entry = tarfile.TarInfo("../../escape")
                entry.size = 1
                stream.addfile(entry, io.BytesIO(b"x"))
            source = root / "source"
            source.mkdir()
            with self.assertRaises(tarfile.FilterError):
                build.extract_archive(archive, source)

    def test_pinned_tool_paths_precede_system_git_directory(self):
        from types import SimpleNamespace
        locations = {"go": "/pinned/go/bin/go", "node": "/pinned/node/bin/node",
                     "npm": "/pinned/node/bin/npm", "git": "/usr/bin/git"}
        # All path inspection is mocked, so this test creates/runs no tools.
        with mock.patch.object(build.shutil, "which", side_effect=lambda name, path: locations[name]), \
             mock.patch.object(Path, "resolve", autospec=True, side_effect=lambda path, strict=True: path), \
             mock.patch.object(Path, "is_file", return_value=True), \
             mock.patch.object(Path, "is_dir", return_value=True), \
             mock.patch.object(Path, "stat", return_value=SimpleNamespace(st_uid=0, st_mode=0o755)), \
             mock.patch.object(build.os, "access", return_value=True):
            entries = build.trusted_path().split(os.pathsep)
        self.assertLess(entries.index("/pinned/go/bin"), entries.index("/usr/bin"))
        self.assertLess(entries.index("/pinned/node/bin"), entries.index("/usr/bin"))

    def test_clean_environment_does_not_forward_secrets(self):
        with mock.patch.dict(os.environ, {"VITE_SECRET": "secret", "GITHUB_TOKEN": "secret",
                                          "NPM_TOKEN": "secret", "NODE_OPTIONS": "bad", "GOFLAGS": "bad"}):
            result = build.base_environment("/usr/bin")
        for key in ("VITE_SECRET", "GITHUB_TOKEN", "NPM_TOKEN", "NODE_OPTIONS"):
            self.assertNotIn(key, result)
        self.assertEqual(result["GOFLAGS"], "")
        self.assertEqual(result["GOTOOLCHAIN"], "local")
        self.assertEqual(result["GOENV"], "off")
        self.assertEqual(result["CGO_ENABLED"], "0")

    def test_existing_or_source_outputs_rejected(self):
        with tempfile.TemporaryDirectory() as name:
            repo = Path(name)
            existing = repo / "dist" / "release"
            existing.mkdir(parents=True)
            with self.assertRaises(build.BuildError):
                build.output_path("dist/release", repo)
            for destination in ("web/dist/new", ".git/new", "../escape", "dist/.hidden"):
                with self.subTest(destination=destination), self.assertRaises(build.BuildError):
                    build.output_path(destination, repo)


@unittest.skipUnless(sys.platform.startswith("linux") and sys.version_info >= (3, 12),
                     "orchestration requires supported Linux/Python host")
class OrchestrationTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.repo = Path(self.temp.name) / "repo"
        self.repo.mkdir()
        self.policy = self.repo / "driver-policy.json"
        self.policy.write_bytes(build.json_bytes(POLICY))
        self.target = self.repo / "dist" / "release"
        self.source_meta = {"ref": "v1.2.3", "commit": COMMIT, "tag": "v1.2.3",
                            "source_state": "clean", "commit_time": TIME, "epoch": EPOCH,
                            "version": "1.2.3"}
        self.commands = []

    def fake_git(self, repo, args, env):
        self.assertEqual(args[0], "archive")
        self.assertEqual(args[-1], COMMIT)
        path = Path(next(item.partition("=")[2] for item in args if item.startswith("--output=")))
        with tarfile.open(path, "w") as stream:
            for name, contents in archive_source_bytes().items():
                member = tarfile.TarInfo(name)
                member.size = len(contents)
                stream.addfile(member, io.BytesIO(contents))
        return b""

    def fake_run(self, args, cwd, env, capture=True):
        self.commands.append((list(args), dict(env)))
        for forbidden in ("VITE_SECRET", "GITHUB_TOKEN", "NPM_TOKEN", "NODE_OPTIONS"):
            self.assertNotIn(forbidden, env)
        if args[:2] == ["npm", "ci"]:
            self.assertFalse((cwd / "dist").exists(), "exported stale frontend must be removed before npm")
        elif args == ["npm", "run", "build"]:
            (cwd / "dist").mkdir()
            (cwd / "dist" / "index.html").write_bytes(b"rebuilt exact commit frontend")
        elif args[:2] == ["go", "build"]:
            self.assertIn("-trimpath", args)
            self.assertIn("-buildvcs=false", args)
            self.assertEqual(env["GOTOOLCHAIN"], "local")
            self.assertEqual(env["CGO_ENABLED"], "0")
            flags = args[args.index("-ldflags") + 1]
            for symbol in build.INJECTED_VARS:
                self.assertIn("-X main." + symbol + "=", flags)
            Path(args[args.index("-o") + 1]).write_bytes((env["GOOS"] + "/" + env["GOARCH"]).encode())
        else:
            self.fail("unexpected build subprocess")
        return b""

    def patches(self, runner=None, repository=None):
        # Explicit context manager stack avoids invoking even version subprocesses.
        stack = contextlib.ExitStack()
        stack.enter_context(mock.patch.object(build, "trusted_path", return_value="/usr/bin"))
        stack.enter_context(mock.patch.object(build, "repository", side_effect=repository or (lambda *_: None)))
        stack.enter_context(mock.patch.object(build, "resolve_ref", return_value=self.source_meta))
        stack.enter_context(mock.patch.object(build, "git", side_effect=self.fake_git))
        stack.enter_context(mock.patch.object(build, "versions", return_value=TOOLS))
        stack.enter_context(mock.patch.object(build, "run", side_effect=runner or self.fake_run))
        # This is only a private fresh temporary test directory; production uses
        # renameat2(RENAME_NOREPLACE), never this test-only filesystem stand-in.
        stack.enter_context(mock.patch.object(build, "_rename_noreplace", side_effect=lambda a, b: os.rename(a, b)))
        stack.enter_context(mock.patch.object(build.subprocess, "run", side_effect=AssertionError("no actual process allowed")))
        return stack

    def test_mocked_complete_release_has_exact_manifest_and_whitelist(self):
        with self.patches():
            actual = build.build_release(self.repo, "v1.2.3", "dist/release", self.policy)
        self.assertEqual(actual, self.target)
        manifest = json.loads((actual / "release-manifest.json").read_text())
        self.assertEqual(set(manifest), {"format_version", "version", "source", "toolchain", "frontend", "build", "artifacts"})
        self.assertEqual(manifest["source"], {key: self.source_meta[key] for key in
                                            ("ref", "commit", "tag", "source_state", "commit_time")})
        self.assertEqual(len(manifest["artifacts"]), 6)
        self.assertEqual(manifest["build"]["platform_validation"], "not-run")
        self.assertEqual(manifest["build"]["native_agent_acceptance"], "not-run")
        self.assertEqual((actual / "COMPLETE").read_bytes(), b"format_version=1\n")
        self.assertEqual(set(path.name for path in actual.iterdir()),
                         {item["filename"] for item in manifest["artifacts"]}
                         | {"release-manifest.json", "SHA256SUMS", "COMPLETE"})
        self.assertEqual(sum(args[:2] == ["go", "build"] for args, _ in self.commands), 6)
        for item in manifest["artifacts"]:
            self.assertEqual(item["sha256"], build.checksum_file(actual / item["filename"]))
            content = (item["os"] + "/" + item["arch"]).encode()
            self.assertEqual(item["binary_sha256"], hashlib.sha256(content).hexdigest())
        self.assertEqual(len((actual / "SHA256SUMS").read_text().splitlines()), 7)

    def test_target_failure_never_publishes_final_directory(self):
        def failure(args, cwd, env, capture=True):
            if env.get("GOOS") == "windows" and env.get("GOARCH") == "arm64":
                raise build.BuildError("simulated target failure")
            return self.fake_run(args, cwd, env, capture)
        with self.patches(runner=failure), self.assertRaises(build.BuildError):
            build.build_release(self.repo, "v1.2.3", "dist/release", self.policy)
        self.assertFalse(self.target.exists())
        self.assertEqual(list(self.target.parent.iterdir()), [])

    def test_publication_collision_never_overwrites_newcomer(self):
        def collide(stage, target):
            target.mkdir()
            (target / "keep").write_text("other invocation")
            raise build.BuildError("output appeared during build")
        with self.patches(), mock.patch.object(build, "_rename_noreplace", side_effect=collide):
            with self.assertRaises(build.BuildError):
                build.build_release(self.repo, "v1.2.3", "dist/release", self.policy)
        self.assertEqual((self.target / "keep").read_text(), "other invocation")
        self.assertEqual(set(path.name for path in self.target.iterdir()), {"keep"})
        self.assertFalse(any(path.name.startswith(".agentrepo-") for path in self.target.parent.iterdir()))

    def test_dirty_guard_runs_before_output_directories_are_created(self):
        def dirty(*_):
            self.assertFalse(self.target.parent.exists())
            raise build.BuildError("dirty checkout")
        with self.patches(repository=dirty), self.assertRaises(build.BuildError):
            build.build_release(self.repo, "v1.2.3", "dist/release", self.policy)
        self.assertFalse(self.target.parent.exists())
        self.assertEqual(self.commands, [])

    def test_caller_frontend_and_node_modules_are_never_rebuilt(self):
        web = self.repo / "web"
        (web / "dist").mkdir(parents=True)
        (web / "node_modules").mkdir()
        sentinel = web / "dist" / "index.html"
        sentinel.write_bytes(b"CALLER FRONTEND")
        dependency = web / "node_modules" / "sentinel"
        dependency.write_bytes(b"CALLER DEPENDENCY")
        with self.patches():
            build.build_release(self.repo, "v1.2.3", "dist/release", self.policy)
        self.assertEqual(sentinel.read_bytes(), b"CALLER FRONTEND")
        self.assertEqual(dependency.read_bytes(), b"CALLER DEPENDENCY")

    def test_atomic_publish_refuses_an_existing_directory_before_rename(self):
        stage = self.repo / ".stage"
        stage.mkdir()
        (stage / "COMPLETE").write_bytes(b"format_version=1\n")
        final = self.repo / "existing"
        final.mkdir()
        (final / "keep").write_text("preserve")
        with mock.patch.object(build, "_rename_noreplace") as rename:
            with self.assertRaises(build.BuildError):
                build.atomic_publish(stage, final)
            rename.assert_not_called()
        self.assertEqual((final / "keep").read_text(), "preserve")


if __name__ == "__main__":
    unittest.main()
