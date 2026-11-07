#!/usr/bin/env python3
"""Build a fixed Git commit/tag into a new, atomically published release directory.

Linux + Python 3.12+ only. This driver is trusted independently of the selected
source ref. It never executes target binaries, installs packages globally, or
changes the caller's tracked frontend/build directories. See authored unit tests;
no test/build result is implied by the presence of this file.
"""
from __future__ import annotations

import argparse
import contextlib
import ctypes
import datetime as dt
import errno
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import platform
import re
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import zipfile

FORMAT_VERSION = 1
TARGETS = tuple((system, arch) for system in ("linux", "windows", "darwin")
                for arch in ("amd64", "arm64"))
INFO_KEYS = {"format_version", "version", "commit", "build_time", "source_state",
             "go_version", "os", "arch", "frontend_sha256"}
INJECTED_VARS = ("releaseVersion", "releaseCommit", "releaseBuildTime",
                 "releaseSourceState", "releaseFrontendSHA256")
COMMIT_RE = re.compile(r"(?:[0-9a-f]{40}|[0-9a-f]{64})\Z")
# SemVer numeric prerelease identifiers are checked separately below.
TAG_RE = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
                    r"(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?\Z")
HASH_RE = re.compile(r"[0-9a-f]{64}\Z")
PIN_KEYS = {"format_version", "go", "node"}
INSTALL_TEXT = """AgentRepo release archive (format 1)

Contains only the AgentRepo executable, BUILDINFO.json and this file.
Verify the archive with the trusted release SHA256SUMS before extracting. A hash
list detects corruption; it is not a signature. Independently verify provenance.
This artifact is not signed/notarized by this build driver. Do not disable
Gatekeeper, antivirus, execution policy, Agent approval or sandbox protections.

Keep Hub and Runner on an explicitly compatible version. Stop Runner using
agentrepo runner-stop and require its confirmation before upgrading. Keep data
separate from executables and back up SQLite AND CAS before Hub upgrades.
Never expose local mode to the network; use authenticated hub mode and a trusted
HTTPS endpoint. This archive does not contain credentials, configuration or data.

macOS builds support observation/upload only with the current process supervisor;
managed execution is not implemented there. Cross-compilation does not establish
platform, real Agent, or cross-device recovery acceptance. None was run here.
"""


class BuildError(Exception):
    """A sanitized error suitable for command-line output."""


def require(condition: object, message: str) -> None:
    if not condition:
        raise BuildError(message)


def valid_ref(ref: str) -> bool:
    if not isinstance(ref, str):
        return False
    if COMMIT_RE.fullmatch(ref):
        return True
    match = TAG_RE.fullmatch(ref)
    if not match:
        return False
    prerelease = match.group(4)
    return not prerelease or all(not (part.isdecimal() and len(part) > 1 and part[0] == "0")
                                 for part in prerelease.split("."))


def artifact_filename(version: str, system: str, arch: str) -> str:
    require((system, arch) in TARGETS, "unsupported artifact target")
    require(isinstance(version, str) and (
        valid_ref("v" + version) or re.fullmatch(r"dev-[0-9a-f]{12}", version)),
        "unsafe release version")
    suffix = "zip" if system == "windows" else "tar.gz"
    return f"agentrepo_{version}_{system}_{arch}.{suffix}"


def checksum_file(path: Path) -> str:
    require(path.is_file() and not path.is_symlink(), "checksum input is not a regular file")
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()


def json_bytes(data: object) -> bytes:
    return (json.dumps(data, sort_keys=True, ensure_ascii=False, indent=2) + "\n").encode("utf-8")


def read_policy(path: Path) -> dict:
    require(path.is_file() and not path.is_symlink(), "toolchain policy is missing or linked")
    try:
        result = json.loads(path.read_text(encoding="utf-8"))
    except (ValueError, UnicodeError):
        raise BuildError("invalid toolchain policy") from None
    require(isinstance(result, dict) and set(result) == PIN_KEYS
            and type(result["format_version"]) is int and result["format_version"] == 1,
            "unsupported toolchain policy schema")
    require(result["go"] == "1.27.3" and result["node"] == "24.22.2",
            "this driver requires the reviewed Go/Node pins")
    return result


def trusted_path() -> str:
    """Keep only the located build-tool directories and trusted system utilities."""
    original = os.environ.get("PATH", "/usr/local/bin:/usr/bin:/bin")
    candidates = []
    for name in ("go", "node", "npm", "git"):
        located = shutil.which(name, path=original)
        require(located is not None and Path(located).is_absolute(), "required build tool is missing")
        # Preserve the entry directory (npm itself is often a symlink to a JS
        # file), but validate both that directory and the resolved executable.
        entry = Path(located)
        resolved = entry.resolve(strict=True)
        require(resolved.is_file() and os.access(resolved, os.X_OK), "build tool is not executable")
        candidates.extend((entry.parent.resolve(strict=True), resolved.parent))
        info = resolved.stat()
        require(info.st_uid in (0, os.getuid()) and not info.st_mode & 0o022,
                "build executable has an untrusted owner or writable permissions")
    candidates.extend(Path(value).resolve(strict=True) for value in ("/usr/local/bin", "/usr/bin", "/bin"))
    result = []
    for path in candidates:
        require(path.is_dir(), "tool directory is unavailable")
        for part in (path, *path.parents):
            info = part.stat()
            require(info.st_uid in (0, os.getuid()) and not info.st_mode & 0o022,
                    "build tool path has an untrusted owner or writable directory")
        if str(path) not in result:
            result.append(str(path))
    return os.pathsep.join(result)


def base_environment(path: str) -> dict[str, str]:
    # Construct, do not filter/forward arbitrary caller environment. In particular
    # VITE_*, GITHUB_*, NPM_TOKEN, NODE_OPTIONS, GOFLAGS and git auth are absent.
    return {
        "PATH": path, "LANG": "C.UTF-8", "LC_ALL": "C.UTF-8", "TZ": "UTC",
        "HOME": "/nonexistent-agentrepo-release-home",
        "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull,
        "GIT_TERMINAL_PROMPT": "0", "GCM_INTERACTIVE": "never",
        "GIT_ATTR_NOSYSTEM": "1", "GIT_OPTIONAL_LOCKS": "0",
        "GOTOOLCHAIN": "local", "GOENV": "off", "GOFLAGS": "", "CGO_ENABLED": "0",
    }


def run(args: list[str], cwd: Path, env: dict[str, str], capture: bool = True) -> bytes:
    # Do not echo command arguments or child output on failure. A package script
    # or local tool could put secrets in its diagnostics. Logs are not packaged.
    result = subprocess.run(args, cwd=str(cwd), env=env, stdin=subprocess.DEVNULL,
                            stdout=subprocess.PIPE if capture else subprocess.DEVNULL,
                            stderr=subprocess.PIPE, check=False)
    require(result.returncode == 0, "release subprocess failed; no release directory was published")
    return result.stdout if capture else b""


def git(repo: Path, args: list[str], env: dict[str, str]) -> bytes:
    return run(["git", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
                "-c", "core.attributesFile=/dev/null", "-c", "credential.helper=",
                "-c", "protocol.ext.allow=never", "-c", "protocol.file.allow=never",
                "-C", str(repo), *args], repo, env)


def repository(repo: Path, env: dict[str, str]) -> None:
    require(git(repo, ["rev-parse", "--show-toplevel"], env).decode().strip() == str(repo),
            "driver must be inside the repository root")
    require(not git(repo, ["status", "--porcelain=v1", "--untracked-files=all", "--ignore-submodules=none"], env),
            "repository is dirty (tracked or untracked changes); commit or move changes first")
    # info/attributes can override source-controlled archive attributes. Refuse
    # such a local export policy instead of silently using a caller-specific tree.
    info = git(repo, ["rev-parse", "--git-path", "info/attributes"], env).decode().strip()
    info_path = Path(info) if Path(info).is_absolute() else repo / info
    require(not info_path.exists() or (info_path.is_file() and info_path.stat().st_size == 0),
            "local git info/attributes would change the archived source")
    check_dotenv(repo / "web", recursive=False)


def resolve_ref(repo: Path, ref: str, env: dict[str, str]) -> dict:
    require(valid_ref(ref), "ref must be a full lowercase commit ID or a SemVer v-tag")
    is_tag = ref.startswith("v")
    name = "refs/tags/" + ref if is_tag else ref
    commit = git(repo, ["rev-parse", "--verify", "--end-of-options", name + "^{commit}"], env).decode().strip()
    require(COMMIT_RE.fullmatch(commit), "ref did not resolve to a complete commit ID")
    require(is_tag or commit == ref, "explicit commit did not resolve exactly")
    raw_epoch = git(repo, ["show", "-s", "--format=%ct", commit], env).decode().strip()
    require(raw_epoch.isdecimal(), "invalid Git commit timestamp")
    epoch = int(raw_epoch)
    require(0 <= epoch <= 0xFFFFFFFF, "commit timestamp is outside deterministic archive range")
    commit_time = dt.datetime.fromtimestamp(epoch, dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    return {"ref": ref, "commit": commit, "tag": ref if is_tag else None,
            "source_state": "clean", "commit_time": commit_time, "epoch": epoch,
            "version": ref[1:] if is_tag else "dev-" + commit[:12]}


def output_path(value: str, repo: Path) -> Path:
    require(isinstance(value, str) and bool(value) and not any(ord(c) < 32 for c in value),
            "output path must be nonempty and single-line")
    raw = Path(value)
    require(".." not in raw.parts, "output path cannot contain parent traversal")
    target = raw if raw.is_absolute() else repo / raw
    target = Path(os.path.abspath(target))
    require(target.name and not target.name.startswith("."), "output must have a nonhidden final directory name")
    require(not os.path.lexists(target), "output already exists; never overwrite release directories")
    for part in (target.parent, *target.parent.parents):
        if os.path.lexists(part):
            require(part.is_dir() and not part.is_symlink(), "output has a non-directory or symlink ancestor")
    require(target != repo and target not in repo.parents, "output cannot replace source/ancestor directories")
    if repo in target.parents:
        # Keep output away from source and git metadata; only dist/ is supported
        # inside the checkout. Caller-owned frontend files are never a target.
        require(target.relative_to(repo).parts[0] == "dist", "in-repository output must be under dist/")
    else:
        require(not any(target == Path(p) or Path(p) in target.parents for p in
                        ("/etc", "/usr", "/bin", "/sbin", "/boot", "/proc", "/sys", "/dev", "/run")),
                "output is in a protected system directory")
    return target


def prepare_parent(target: Path) -> None:
    missing = []
    path = target.parent
    while not path.exists():
        missing.append(path)
        path = path.parent
    for part in (path, *path.parents):
        info = part.stat()
        require(not part.is_symlink() and info.st_uid in (0, os.getuid())
                and (not info.st_mode & 0o022 or bool(info.st_mode & stat.S_ISVTX)),
                "output ancestor is not trusted")
    for directory in reversed(missing):
        directory.mkdir(mode=0o700)
    info = target.parent.stat()
    require(info.st_uid == os.getuid() and not info.st_mode & 0o022,
            "output parent must be owned by this user and not group/world writable")


def check_dotenv(web: Path, recursive: bool = True) -> None:
    require(not web.is_symlink(), "frontend directory cannot be a symlink")
    if not web.exists():
        raise BuildError("frontend source directory is missing")
    paths = web.rglob(".env*") if recursive else web.glob(".env*")
    for path in paths:
        require(not path.is_symlink(), "linked frontend environment files are forbidden")
        if path.is_file():
            require(path.name.endswith((".example", ".sample")),
                    "frontend .env files are forbidden except .example/.sample documentation")


def exported_contract(source: Path, policy: dict) -> None:
    require(read_policy(source / "scripts" / "release" / "toolchain.json") == policy,
            "source toolchain policy differs from trusted driver policy")
    version_file = source / "cmd" / "agentrepo" / "version.go"
    require(version_file.is_file() and not version_file.is_symlink(),
            "source ref predates the required release metadata CLI")
    text = version_file.read_text(encoding="utf-8")
    blocks = re.findall(r"\bvar\s*\((.*?)\)", text, flags=re.S)
    for name in INJECTED_VARS:
        individual = re.search(r"\bvar\s+" + name + r"\s+(?:string\s*)?=", text)
        grouped = any(re.search(r"(?m)^\s*" + name + r"\s+(?:string\s*)?=", block) for block in blocks)
        require(individual or grouped, "source lacks the release metadata string-variable contract")
    require((source / "web" / "package-lock.json").is_file(), "frontend lockfile is required")
    for directory in (source, source / "web"):
        require(not (directory / ".npmrc").exists() and not (directory / ".npmrc").is_symlink(),
                "source npmrc is not permitted in isolated release builds")
    require(not (source / "web" / "node_modules").exists(), "source must not archive node_modules")
    check_dotenv(source / "web")


def extract_archive(archive: Path, source: Path) -> None:
    # Python's data filter rejects escaping names, special files and unsafe link
    # targets. The source and archive both live under our private TemporaryDirectory.
    with tarfile.open(archive, "r:") as stream:
        stream.extractall(source, filter="data")


def build_environment(base: dict[str, str], temporary: Path, epoch: int) -> dict[str, str]:
    env = dict(base)
    paths = {name: temporary / name for name in ("home", "tmp", "config", "cache", "gopath", "gocache", "gomodcache", "npm-cache")}
    for path in paths.values():
        path.mkdir(mode=0o700)
    npmrc = temporary / "npmrc"
    npmrc.write_text("registry=https://registry.npmjs.org/\naudit=false\nfund=false\nupdate-notifier=false\n", encoding="utf-8")
    globalrc = temporary / "global-npmrc"
    globalrc.write_text("", encoding="utf-8")
    env.update({"HOME": str(paths["home"]), "TMPDIR": str(paths["tmp"]),
                "XDG_CONFIG_HOME": str(paths["config"]), "XDG_CACHE_HOME": str(paths["cache"]),
                "GOPATH": str(paths["gopath"]), "GOCACHE": str(paths["gocache"]),
                "GOMODCACHE": str(paths["gomodcache"]), "GOPROXY": "https://proxy.golang.org",
                "GOSUMDB": "sum.golang.org", "GOPRIVATE": "", "GONOPROXY": "", "GONOSUMDB": "",
                "NPM_CONFIG_USERCONFIG": str(npmrc), "NPM_CONFIG_GLOBALCONFIG": str(globalrc),
                "NPM_CONFIG_CACHE": str(paths["npm-cache"]), "SOURCE_DATE_EPOCH": str(epoch)})
    return env


def versions(source: Path, env: dict[str, str], policy: dict) -> dict:
    go = run(["go", "version"], source, env).decode().strip().split()
    require(len(go) >= 3 and go[:2] == ["go", "version"] and go[2] == "go" + policy["go"],
            "installed Go does not match the driver pin (automatic toolchain download is disabled)")
    node = run(["node", "--version"], source, env).decode().strip()
    require(node == "v" + policy["node"], "installed Node does not match the driver pin")
    npm = run(["npm", "--version"], source, env).decode().strip()
    require(re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?", npm), "invalid npm version result")
    return {"go": go[2], "node": node, "npm": npm, "python": platform.python_version()}


def regular_files(directory: Path) -> list[tuple[str, Path]]:
    require(directory.is_dir() and not directory.is_symlink(), "directory must be real")
    result = []
    for path in directory.rglob("*"):
        info = path.lstat()
        require(not stat.S_ISLNK(info.st_mode), "symlinks are not allowed in built frontend assets")
        if stat.S_ISDIR(info.st_mode):
            continue
        require(stat.S_ISREG(info.st_mode), "special files are not allowed in frontend assets")
        result.append((path.relative_to(directory).as_posix(), path))
    return sorted(result, key=lambda item: item[0].encode("utf-8"))


def frontend_digest(dist: Path) -> str:
    """SHA256 sorted UTF-8 POSIX paths with framed size/content (see parent docs)."""
    files = regular_files(dist)
    require(files and (dist / "index.html").is_file(), "frontend build is empty or missing index.html")
    digest = hashlib.sha256()
    for name, path in files:
        size = path.stat().st_size
        digest.update(b"file\0" + name.encode("utf-8") + b"\0" + str(size).encode("ascii") + b"\0")
        read = 0
        with path.open("rb") as stream:
            for block in iter(lambda: stream.read(1024 * 1024), b""):
                read += len(block)
                digest.update(block)
        require(read == size, "frontend asset changed while hashing")
        digest.update(b"\0")
    return digest.hexdigest()


def validate_info(info: dict) -> None:
    require(isinstance(info, dict) and set(info) == INFO_KEYS, "BUILDINFO metadata fields differ from contract")
    require(type(info["format_version"]) is int and info["format_version"] == 1,
            "unsupported BUILDINFO format")
    require(COMMIT_RE.fullmatch(info["commit"]) and HASH_RE.fullmatch(info["frontend_sha256"])
            and info["source_state"] == "clean" and info["go_version"] == "go1.27.3",
            "invalid BUILDINFO provenance")
    artifact_filename(info["version"], info["os"], info["arch"])
    require(re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ", info["build_time"]),
            "invalid BUILDINFO build_time")


def package_binary(binary: Path, info: dict, install_text: str, dest: Path, epoch: int) -> None:
    validate_info(info)
    require(dest.name == artifact_filename(info["version"], info["os"], info["arch"]), "archive filename differs from metadata")
    require(not os.path.lexists(dest), "archive target already exists")
    require(binary.is_file() and not binary.is_symlink(), "compiled binary is missing or linked")
    binary_name = "agentrepo.exe" if info["os"] == "windows" else "agentrepo"
    payloads = {binary_name: binary.read_bytes(), "BUILDINFO.json": json_bytes(info),
                "INSTALL.txt": install_text.encode("utf-8")}
    if info["os"] == "windows":
        date = dt.datetime.fromtimestamp(max(epoch, 315532800), dt.timezone.utc)
        require(date.year <= 2107, "ZIP timestamp exceeds representable range")
        with zipfile.ZipFile(dest, "x", compression=zipfile.ZIP_DEFLATED, compresslevel=9) as archive:
            for name in sorted(payloads):
                entry = zipfile.ZipInfo(name, date.timetuple()[:6])
                entry.create_system = 3
                entry.compress_type = zipfile.ZIP_DEFLATED
                entry.external_attr = (stat.S_IFREG | 0o644) << 16
                archive.writestr(entry, payloads[name], compresslevel=9)
    else:
        with dest.open("xb") as output:
            with gzip.GzipFile(filename="", mode="wb", fileobj=output, mtime=epoch, compresslevel=9) as compressed:
                with tarfile.open(fileobj=compressed, mode="w", format=tarfile.USTAR_FORMAT) as archive:
                    for name in sorted(payloads):
                        entry = tarfile.TarInfo(name)
                        entry.size = len(payloads[name])
                        entry.mtime = epoch
                        entry.uid = entry.gid = 0
                        entry.uname = entry.gname = ""
                        entry.mode = 0o755 if name == binary_name else 0o644
                        archive.addfile(entry, io.BytesIO(payloads[name]))


def write_checksums(directory: Path, names: list[str]) -> None:
    require(len(set(names)) == len(names) and all(Path(name).name == name and not name.startswith(".") for name in names),
            "checksum entries must be distinct safe filenames")
    text = "".join(f"{checksum_file(directory / name)}  {name}\n" for name in sorted(names))
    (directory / "SHA256SUMS").write_text(text, encoding="ascii", newline="\n")


def _rename_noreplace(source: Path, target: Path) -> None:
    # Linux renameat2 is atomic AND refuses an existing directory, including an
    # empty one. A precheck followed by os.rename would have a clobber race.
    libc = ctypes.CDLL(None, use_errno=True)
    rename = getattr(libc, "renameat2", None)
    require(rename is not None, "Linux libc renameat2 is required for no-clobber publication")
    rename.argtypes = [ctypes.c_int, ctypes.c_char_p, ctypes.c_int, ctypes.c_char_p, ctypes.c_uint]
    rename.restype = ctypes.c_int
    if rename(-100, os.fsencode(source), -100, os.fsencode(target), 1) != 0:
        code = ctypes.get_errno()
        if code in (errno.EEXIST, errno.ENOTEMPTY):
            raise BuildError("output appeared during build; existing directory was not overwritten")
        raise BuildError("atomic no-clobber release publication failed")


def atomic_publish(stage: Path, target: Path) -> None:
    require(stage.parent == target.parent and stage.is_dir() and not stage.is_symlink(),
            "release staging must be a real sibling directory")
    require(not os.path.lexists(target), "output already exists; refusing overwrite")
    require((stage / "COMPLETE").read_bytes() == b"format_version=1\n", "release marker is missing")
    _rename_noreplace(stage, target)


@contextlib.contextmanager
def private_creation():
    previous = os.umask(0o077)
    try:
        yield
    finally:
        os.umask(previous)


def build_release(repo: Path, ref: str, output: str, policy_path: Path | None = None) -> Path:
    require(sys.platform.startswith("linux") and sys.version_info >= (3, 12),
            "release builds require Linux and Python 3.12+")
    require(valid_ref(ref), "ref must be a full lowercase commit ID or a SemVer v-tag")
    repo = repo.resolve(strict=True)
    policy_path = policy_path or Path(__file__).resolve().with_name("toolchain.json")
    policy = read_policy(policy_path)
    path = trusted_path()
    base = base_environment(path)
    # No directories, config files or cache are created before these guards.
    repository(repo, base)
    source_meta = resolve_ref(repo, ref, base)
    target = output_path(output, repo)
    prepare_parent(target)
    # Both temporary trees belong solely to this invocation. TemporaryDirectory
    # cleanup never traverses caller-owned web/dist, node_modules or old outputs.
    with private_creation(), tempfile.TemporaryDirectory(prefix=".agentrepo-build-", dir=target.parent) as work_name:
        temporary = Path(work_name)
        source = temporary / "source"
        source.mkdir(mode=0o700)
        tar_path = temporary / "source.tar"
        git(repo, ["archive", "--format=tar", "--output=" + str(tar_path), source_meta["commit"]], base)
        extract_archive(tar_path, source)
        exported_contract(source, policy)
        env = build_environment(base, temporary, source_meta["epoch"])
        tools = versions(source, env, policy)
        web = source / "web"
        lock = web / "package-lock.json"
        lock_sha = checksum_file(lock)
        dist = web / "dist"
        if os.path.lexists(dist):
            require(dist.is_dir() and not dist.is_symlink(), "exported frontend dist is unsafe")
            # Exact exported child under our managed temporary source only.
            shutil.rmtree(dist)
        print("release-build: installing locked frontend dependencies", flush=True)
        run(["npm", "ci", "--no-audit", "--no-fund"], web, env)
        print("release-build: rebuilding frontend assets", flush=True)
        run(["npm", "run", "build"], web, env)
        require(checksum_file(lock) == lock_sha, "frontend lockfile changed during build")
        front_sha = frontend_digest(dist)
        binary_dir = temporary / "binaries"
        binary_dir.mkdir(mode=0o700)
        with tempfile.TemporaryDirectory(prefix=".agentrepo-release-", dir=target.parent) as stage_name:
            stage = Path(stage_name)
            artifacts = []
            for system, arch in TARGETS:
                print(f"release-build: compiling {system}/{arch}", flush=True)
                binary_name = "agentrepo.exe" if system == "windows" else "agentrepo"
                binary = binary_dir / f"{system}-{arch}-{binary_name}"
                injections = (("releaseVersion", source_meta["version"]),
                              ("releaseCommit", source_meta["commit"]),
                              ("releaseBuildTime", source_meta["commit_time"]),
                              ("releaseSourceState", "clean"), ("releaseFrontendSHA256", front_sha))
                flags = " ".join(["-s", "-w", "-buildid="]
                                 + ["-X main." + key + "=" + value for key, value in injections])
                target_env = dict(env, GOOS=system, GOARCH=arch)
                run(["go", "build", "-trimpath", "-buildvcs=false", "-ldflags", flags,
                     "-o", str(binary), "./cmd/agentrepo"], source, target_env)
                info = {"format_version": 1, "version": source_meta["version"], "commit": source_meta["commit"],
                        "build_time": source_meta["commit_time"], "source_state": "clean", "go_version": tools["go"],
                        "os": system, "arch": arch, "frontend_sha256": front_sha}
                filename = artifact_filename(source_meta["version"], system, arch)
                package_binary(binary, info, INSTALL_TEXT, stage / filename, source_meta["epoch"])
                artifacts.append({"os": system, "arch": arch, "filename": filename,
                                  "sha256": checksum_file(stage / filename), "binary_sha256": checksum_file(binary),
                                  "binary_name": binary_name})
            manifest = {"format_version": 1, "version": source_meta["version"],
                        "source": {key: source_meta[key] for key in ("ref", "commit", "tag", "source_state", "commit_time")},
                        "toolchain": tools, "frontend": {"sha256": front_sha, "lockfile_sha256": lock_sha},
                        "build": {"cgo_enabled": False, "trimpath": True, "buildvcs": False,
                                  "build_time": source_meta["commit_time"], "platform_validation": "not-run",
                                  "native_agent_acceptance": "not-run"}, "artifacts": artifacts}
            (stage / "release-manifest.json").write_bytes(json_bytes(manifest))
            write_checksums(stage, [row["filename"] for row in artifacts] + ["release-manifest.json"])
            # Last file creation. Hidden staging directories never count as a release.
            (stage / "COMPLETE").write_bytes(b"format_version=1\n")
            atomic_publish(stage, target)
    return target


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--ref", required=True, help="full commit ID or SemVer v-tag, not a moving branch")
    parser.add_argument("--out", default="dist/release", help="new output directory (relative to repository root)")
    args = parser.parse_args()
    repo = Path(__file__).resolve().parents[2]
    result = build_release(repo, args.ref, args.out)
    print("Release artifacts created in " + str(result))
    print("Platform and native Agent acceptance were not run.")


if __name__ == "__main__":
    try:
        main()
    except (BuildError, OSError, ValueError, tarfile.TarError, zipfile.BadZipFile) as error:
        # Never include raw child output, environment values or traceback locals.
        message = str(error) if isinstance(error, BuildError) else "release operation failed; no success claim was made"
        print("release-build: " + message, file=sys.stderr)
        sys.exit(1)
