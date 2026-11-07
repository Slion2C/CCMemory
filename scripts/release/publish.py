#!/usr/bin/env python3
"""Validate a complete six-target bundle, then create a NEW GitHub draft release.

This is never called automatically on push/tag/PR. The workflow's protected
publish job supplies GH_TOKEN only for this step. No downloaded code is executed.
A failed partial upload leaves a draft for manual investigation; it is not deleted
or overwritten on retry. Checksums detect corruption, not malicious provenance.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import sys
import tarfile
from urllib import error, parse, request
import zipfile

TARGETS = tuple((system, arch) for system in ("linux", "windows", "darwin")
                for arch in ("amd64", "arm64"))
TAG = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?\Z")
SHA = re.compile(r"[0-9a-f]{64}\Z")
COMMIT = re.compile(r"(?:[0-9a-f]{40}|[0-9a-f]{64})\Z")
MAX_ARCHIVE = 256 * 1024 * 1024
MAX_META = 128 * 1024
META_KEYS = {"format_version", "version", "commit", "build_time", "source_state",
             "go_version", "os", "arch", "frontend_sha256"}


class Failure(Exception):
    pass


def require(value, message):
    if not value:
        raise Failure(message)


def valid_tag(value):
    match = TAG.fullmatch(value) if isinstance(value, str) else None
    if match is None:
        return False
    prerelease = match.group(4)
    return not prerelease or all(not (part.isdigit() and len(part) > 1 and part[0] == "0")
                                 for part in prerelease.split("."))


def unique_pairs(items):
    result = {}
    for key, value in items:
        require(key not in result, "duplicate JSON key")
        result[key] = value
    return result


def json_bytes(data):
    return json.loads(data.decode("utf-8"), object_pairs_hook=unique_pairs)


def read_small(path):
    require(path.is_file() and not path.is_symlink(), "metadata must be a regular file")
    require(path.stat().st_size <= MAX_META, "metadata exceeds size limit")
    return path.read_bytes()


def checksum(path):
    result = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            result.update(chunk)
    return result.hexdigest()


def filename(version, system, arch):
    return "agentrepo_{}_{}_{}.{}".format(version, system, arch,
                                          "zip" if system == "windows" else "tar.gz")


def read_member(stream, size, limit, capture=False):
    require(0 <= size <= limit, "archive member exceeds size limit")
    sha = hashlib.sha256()
    total = 0
    saved = bytearray()
    while True:
        chunk = stream.read(1024 * 1024)
        if not chunk:
            break
        total += len(chunk)
        require(total <= size and total <= limit, "archive member size mismatch")
        sha.update(chunk)
        if capture:
            saved.extend(chunk)
    require(total == size, "truncated archive member")
    return bytes(saved) if capture else sha.hexdigest()


def validate_archive(path, item, expected):
    binary_name = "agentrepo.exe" if item["os"] == "windows" else "agentrepo"
    require(item["binary_name"] == binary_name, "unexpected binary name")
    names = {binary_name, "BUILDINFO.json", "INSTALL.txt"}
    seen = set()
    metadata = None
    binary_sha = None

    def consume(name, size, stream):
        nonlocal metadata, binary_sha
        require(name in names and name not in seen, "non-whitelisted/duplicate archive member")
        seen.add(name)
        with stream:
            if name == binary_name:
                binary_sha = read_member(stream, size, MAX_ARCHIVE)
            else:
                contents = read_member(stream, size, MAX_META, capture=True)
                if name == "BUILDINFO.json":
                    metadata = json_bytes(contents)
                else:
                    require(bool(contents) and b"\x00" not in contents,
                            "installation notice must be nonempty plain text")
                    contents.decode("utf-8")

    if item["os"] == "windows":
        with zipfile.ZipFile(path) as archive:
            entries = archive.infolist()
            require(len(entries) == 3, "archive must have exactly three files")
            for member in entries:
                mode = (member.external_attr >> 16) & 0xFFFF
                require(not member.is_dir() and not member.flag_bits & 1
                        and stat.S_IFMT(mode) in (0, stat.S_IFREG), "ZIP contains a link/special/encrypted entry")
                consume(member.filename, member.file_size, archive.open(member))
    else:
        with tarfile.open(path, mode="r:gz") as archive:
            for member in archive:
                require(member.isfile() and not member.linkname, "tar contains a link or special file")
                stream = archive.extractfile(member)
                require(stream is not None, "archive member unavailable")
                consume(member.name, member.size, stream)
    require(seen == names, "archive is incomplete")
    require(binary_sha == item["binary_sha256"], "binary digest mismatch")
    require(isinstance(metadata, dict) and set(metadata) == META_KEYS
            and type(metadata.get("format_version")) is int and metadata["format_version"] == 1,
            "unsupported BUILDINFO format")
    wanted = dict(expected, os=item["os"], arch=item["arch"])
    require(all(metadata.get(key) == value for key, value in wanted.items()),
            "BUILDINFO differs from release manifest")


def validate_bundle(directory, tag, toolchain_path):
    require(valid_tag(tag), "publish requires a semantic version tag, not a commit or branch")
    directory = Path(os.path.abspath(directory))
    require(directory.is_dir() and directory.resolve() == directory
            and not directory.name.startswith("."), "use a final, canonical non-hidden bundle directory")
    children = list(directory.iterdir())
    require(all(path.is_file() and not path.is_symlink() for path in children),
            "bundle must contain regular files only")
    marker = read_small(directory / "COMPLETE")
    require(marker == b"format_version=1\n", "bundle completion marker is invalid")
    manifest_blob = read_small(directory / "release-manifest.json")
    manifest = json_bytes(manifest_blob)
    require(isinstance(manifest, dict)
            and set(manifest) == {"format_version", "version", "source", "toolchain", "frontend", "build", "artifacts"}
            and type(manifest.get("format_version")) is int
            and manifest["format_version"] == 1, "unsupported release manifest")
    version = tag[1:]
    require(manifest.get("version") == version, "version/tag mismatch")
    source = manifest.get("source", {})
    require(isinstance(source, dict)
            and set(source) == {"ref", "commit", "tag", "source_state", "commit_time"}
            and source.get("ref") == tag and source.get("tag") == tag
            and source.get("source_state") == "clean"
            and isinstance(source.get("commit"), str) and COMMIT.fullmatch(source["commit"]),
            "publish requires a clean tagged source snapshot")
    toolchain = json_bytes(read_small(toolchain_path))
    tools = manifest.get("toolchain", {})
    require(isinstance(tools, dict) and set(tools) == {"go", "node", "npm", "python"}
            and tools.get("go") == "go" + toolchain["go"]
            and tools.get("node") == "v" + toolchain["node"], "toolchain pin mismatch")
    for key in ("npm", "python"):
        require(isinstance(tools.get(key), str) and 0 < len(tools[key]) <= 80
                and not any(ord(c) < 32 for c in tools[key]), "invalid toolchain metadata")
    frontend = manifest.get("frontend", {})
    require(isinstance(frontend, dict) and set(frontend) == {"sha256", "lockfile_sha256"}
            and isinstance(frontend.get("sha256"), str)
            and SHA.fullmatch(frontend["sha256"])
            and isinstance(frontend.get("lockfile_sha256"), str)
            and SHA.fullmatch(frontend["lockfile_sha256"]), "invalid frontend provenance")
    build = manifest.get("build", {})
    require(isinstance(build, dict)
            and set(build) == {"cgo_enabled", "trimpath", "buildvcs", "build_time", "platform_validation", "native_agent_acceptance"}
            and build.get("cgo_enabled") is False
            and build.get("trimpath") is True and build.get("buildvcs") is False
            and build.get("platform_validation") == "not-run"
            and build.get("native_agent_acceptance") == "not-run"
            and isinstance(build.get("build_time"), str)
            and re.fullmatch(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z", build["build_time"])
            and build["build_time"] == source.get("commit_time"), "unsupported build/validation metadata")
    items = manifest.get("artifacts")
    require(isinstance(items, list) and len(items) == len(TARGETS), "six build artifacts required")
    expected_names = {filename(version, system, arch) for system, arch in TARGETS}
    require({path.name for path in children} == expected_names | {"release-manifest.json", "SHA256SUMS", "COMPLETE"},
            "bundle contains missing or non-whitelisted files")
    sums = {}
    checksum_blob = read_small(directory / "SHA256SUMS")
    for line in checksum_blob.decode("ascii").splitlines():
        match = re.fullmatch(r"([0-9a-f]{64})  ([A-Za-z0-9_.+-]+)", line)
        require(match is not None and match[2] not in sums, "invalid or duplicate checksum line")
        sums[match[2]] = match[1]
    require(set(sums) == expected_names | {"release-manifest.json"}, "checksum scope differs from manifest")
    require(hashlib.sha256(manifest_blob).hexdigest() == sums["release-manifest.json"], "manifest checksum mismatch")
    wanted_info = {"version": version, "commit": source["commit"], "build_time": build["build_time"],
                   "source_state": "clean", "go_version": tools["go"],
                   "frontend_sha256": frontend["sha256"]}
    seen = set()
    for item in items:
        require(isinstance(item, dict)
                and set(item) == {"os", "arch", "filename", "sha256", "binary_sha256", "binary_name"},
                "invalid artifact record")
        pair = (item.get("os"), item.get("arch"))
        require(pair in TARGETS and pair not in seen, "unexpected or duplicate build target")
        seen.add(pair)
        name = filename(version, *pair)
        require(item.get("filename") == name and isinstance(item.get("sha256"), str)
                and SHA.fullmatch(item["sha256"]) and isinstance(item.get("binary_sha256"), str)
                and SHA.fullmatch(item["binary_sha256"]), "invalid artifact metadata")
        path = directory / name
        require(0 < path.stat().st_size <= MAX_ARCHIVE, "invalid archive size")
        require(checksum(path) == item["sha256"] == sums[name], "archive checksum mismatch")
        validate_archive(path, item, wanted_info)
    validated_hashes = dict(sums, SHA256SUMS=hashlib.sha256(checksum_blob).hexdigest(),
                            COMPLETE=hashlib.sha256(marker).hexdigest())
    files = [directory / name for name in sorted(expected_names)] + [directory / "release-manifest.json", directory / "SHA256SUMS", directory / "COMPLETE"]
    return manifest, files, validated_hashes


class GitHub:
    def __init__(self, repo, token):
        require(re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", repo) is not None, "invalid repository")
        require(bool(token), "GH_TOKEN is required only in the publish step")
        self.root = "https://api.github.com/repos/" + repo
        self.repo = repo
        self.token = token

    def call(self, method, url, payload=None, content_type="application/json", missing=False):
        require(url.startswith(("https://api.github.com/", "https://uploads.github.com/")), "unexpected API endpoint")
        data = None if payload is None else (json.dumps(payload).encode() if content_type == "application/json" else payload)
        req = request.Request(url, data=data, method=method, headers={
            "Authorization": "Bearer " + self.token, "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28", "User-Agent": "agentrepo-release-publisher",
            "Content-Type": content_type})
        # Never follow a redirect with the credential-bearing request.
        class NoRedirect(request.HTTPRedirectHandler):
            def redirect_request(self, req, fp, code, msg, headers, newurl):
                return None
        try:
            with request.build_opener(NoRedirect).open(req, timeout=120) as response:
                return json.loads(response.read())
        except error.HTTPError as exc:
            if missing and exc.code == 404:
                return None
            raise Failure("GitHub API operation failed (HTTP {}); any newly created draft is retained".format(exc.code)) from None
        except error.URLError:
            raise Failure("GitHub API connection failed; inspect drafts before retrying") from None

    def tagged_commit(self, tag):
        record = self.call("GET", self.root + "/git/ref/tags/" + parse.quote(tag, safe=""))
        obj = record["object"]
        for _ in range(8):
            if obj.get("type") == "commit":
                require(COMMIT.fullmatch(obj.get("sha", "")), "invalid remote commit")
                return obj["sha"]
            require(obj.get("type") == "tag" and COMMIT.fullmatch(obj.get("sha", "")), "unsupported remote tag object")
            obj = self.call("GET", self.root + "/git/tags/" + obj["sha"])["object"]
        raise Failure("annotated tag nesting exceeds limit")

    def ensure_no_release(self, tag):
        for page in range(1, 101):
            releases = self.call("GET", self.root + "/releases?per_page=100&page=" + str(page))
            require(isinstance(releases, list), "unexpected releases response")
            require(all(item.get("tag_name") != tag for item in releases),
                    "a release/draft already exists for this tag; nothing will be overwritten")
            if len(releases) < 100:
                return
        raise Failure("release listing exceeds safety limit; manual investigation required")

    def publish(self, tag, manifest, files, validated_hashes):
        require(all(checksum(path) == validated_hashes[path.name] for path in files),
                "validated files changed before draft creation")
        require(self.tagged_commit(tag) == manifest["source"]["commit"], "remote tag differs from built commit")
        self.ensure_no_release(tag)
        body = ("Cross-compiled release candidate from commit `{}`.\n\n"
                "SHA256SUMS detects corruption, not authenticity. Verify a trusted source.\n\n"
                "Native platform startup and real Agent acceptance: NOT RUN. macOS is unsigned/unnotarized; "
                "Windows is unsigned. Do not disable system security globally. macOS managed execution is not supported.\n\n"
                "Build time is the source commit UTC timestamp, not workflow wall-clock time. "
                "Review before publishing this draft; software version is not protocol compatibility.\n").format(manifest["source"]["commit"])
        created = self.call("POST", self.root + "/releases", {
            "tag_name": tag, "target_commitish": manifest["source"]["commit"],
            "name": "AgentRepo " + tag, "body": body, "draft": True,
            "prerelease": "-" in tag, "generate_release_notes": False})
        require(created.get("draft") is True and isinstance(created.get("id"), int), "server did not return a draft")
        # Construct a fixed upload endpoint; never execute a server URL template.
        upload_root = "https://uploads.github.com/repos/{}/releases/{}/assets".format(self.repo, created["id"])
        print("Created draft release ID {}; partial drafts are retained on failure.".format(created["id"]))
        require(self.tagged_commit(tag) == manifest["source"]["commit"],
                "tag changed during draft creation; draft retained without further uploads")
        for path in files:
            require(path.is_file() and not path.is_symlink() and path.stat().st_size <= MAX_ARCHIVE,
                    "validated asset was replaced or oversized")
            payload = path.read_bytes()
            require(hashlib.sha256(payload).hexdigest() == validated_hashes[path.name],
                    "validated asset changed before upload")
            uploaded = self.call("POST", upload_root + "?name=" + parse.quote(path.name, safe=""),
                                 payload, "application/octet-stream")
            require(uploaded.get("name") == path.name and uploaded.get("size") == len(payload)
                    and uploaded.get("state") == "uploaded", "asset upload was not confirmed")
        require(self.tagged_commit(tag) == manifest["source"]["commit"],
                "tag changed during upload; draft retained for manual investigation")
        print("Draft assets uploaded; release remains draft. Review in the GitHub UI.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--ref", required=True, help="version tag, e.g. v1.2.3")
    parser.add_argument("--directory", required=True, type=Path)
    parser.add_argument("--repo", required=True)
    args = parser.parse_args()
    policy = Path(__file__).resolve().with_name("toolchain.json")
    manifest, files, validated_hashes = validate_bundle(args.directory, args.ref, policy)
    # Credential is not needed by validation or any archive parsing code.
    client = GitHub(args.repo, os.environ.get("GH_TOKEN", ""))
    client.publish(args.ref, manifest, files, validated_hashes)


if __name__ == "__main__":
    try:
        main()
    except Failure as exc:
        print("release publisher: " + str(exc), file=sys.stderr)
        sys.exit(1)
    except (OSError, ValueError, TypeError, KeyError, tarfile.TarError, zipfile.BadZipFile):
        print("release publisher: validation/IO failed; no archive code was executed; inspect drafts if upload had begun", file=sys.stderr)
        sys.exit(1)
