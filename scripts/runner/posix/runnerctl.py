#!/usr/bin/env python3
"""User-owned Linux/macOS Runner lifecycle; no shell evaluation or PID killing.

Requires Python 3.8+ and the existing agentrepo runner/runner-stop CLI contract.
This file is copied into a private stable directory by install. Managers call run
with a pinned config digest; stop always uses the installed receipt's paths.
"""
import argparse
import contextlib
import fcntl
import getpass
import hashlib
import json
import os
from pathlib import Path
import plistlib
import pwd
import re
import signal
import stat
import subprocess
import sys
import tempfile
from urllib.parse import urlsplit

UNIT = "agentrepo-runner.service"
LABEL = "com.agentrepo.runner"
OWNER = "agentrepo-runner-tools-v1"
KEYS = {"schema_version", "binary", "data_dir", "hub_url", "device_name",
        "codex_home", "claude_home", "codex_bin", "claude_bin", "path", "session_policy", "tailnet", "tailnet_hostname", "agent_proxy", "agent_no_proxy",
        "native_attachments_enabled", "attachment_roots", "attachment_max_count",
        "attachment_total_bytes", "attachment_file_bytes", "attachment_depth"}
REQUIRED = {"schema_version", "binary", "data_dir", "hub_url", "device_name"}

# The opt-in native attachment closure. Every limit takes its documented default
# when the config omits it; the Go engine applies the same ceiling again.
ATTACHMENT_KEYS = ("attachment_roots", "attachment_max_count", "attachment_total_bytes",
                   "attachment_file_bytes", "attachment_depth")
ATTACHMENT_LIMITS = (("attachment_max_count", 64), ("attachment_total_bytes", 64 << 20),
                     ("attachment_file_bytes", 16 << 20), ("attachment_depth", 16))


class Failure(Exception):
    pass


def require(value, message):
    if not value:
        raise Failure(message)


def say(message):
    print("runnerctl: " + message, file=sys.stderr)


def text(value):
    return isinstance(value, str) and bool(value) and not any(ord(c) < 32 for c in value)


def canonical(value, exists=False):
    require(text(value) and os.path.isabs(value), "an absolute single-line path is required")
    require(value != "/" and os.path.normpath(value) == value,
            "root, trailing separators and non-normalized paths are not allowed")
    require(os.path.realpath(value) == value, "symlink path components are not allowed")
    if exists:
        require(os.path.exists(value), "required path does not exist")
    return Path(value)


def trusted_parents(path):
    for part in [path] + list(path.parents):
        if not part.exists():
            continue
        info = part.lstat()
        require(not stat.S_ISLNK(info.st_mode), "symlink paths are not allowed")
        require(info.st_uid in (0, os.getuid()), "path has an untrusted owner")
        require(not info.st_mode & 0o022, "path is writable by another group/user")


def private_dir(path, create=False):
    canonical(str(path))
    trusted_parents(path)
    if create:
        # Only newly created directories are chmodded; never recurse into Agent homes.
        missing = []
        cur = path
        while not cur.exists():
            missing.append(cur)
            cur = cur.parent
        for part in reversed(missing):
            part.mkdir(mode=0o700)
    require(path.is_dir(), "private directory is missing")
    info = path.lstat()
    require(info.st_uid == os.getuid() and not info.st_mode & 0o077,
            "private directories must belong to this user and have mode 0700")


def private_file(path):
    canonical(str(path), exists=True)
    trusted_parents(path.parent)
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid()
            and not info.st_mode & 0o077, "private files must be user-owned regular files, mode 0600")


def atomic(path, contents, mode=0o600, private_parent=True):
    if private_parent:
        private_dir(path.parent)
    else:
        canonical(str(path.parent), exists=True)
        trusted_parents(path.parent)
        require(path.parent.is_dir() and path.parent.stat().st_uid == os.getuid(),
                "manager directory must belong to this user")
    if path.exists() or path.is_symlink():
        private_file(path)
    fd, name = tempfile.mkstemp(prefix=".write-", dir=str(path.parent))
    try:
        with os.fdopen(fd, "wb") as stream:
            stream.write(contents)
            stream.flush()
            os.fsync(stream.fileno())
        os.chmod(name, mode)
        os.replace(name, str(path))
    finally:
        if os.path.exists(name):
            # The exact path is produced by mkstemp in a verified private parent.
            os.unlink(name)


def read_json(path):
    private_file(path)
    require(path.stat().st_size <= 1024 * 1024, "JSON file exceeds size limit")
    try:
        with path.open(encoding="utf-8") as stream:
            return json.load(stream)
    except (ValueError, UnicodeError):
        raise Failure("invalid UTF-8 JSON file") from None


def overlaps(left, right):
    return left == right or left in right.parents or right in left.parents


def validate_data_target(directory, config, config_path=None):
    home = Path(os.path.realpath(pwd.getpwuid(os.getuid()).pw_dir))
    critical = {home, Path("/home"), Path("/Users"), Path("/usr"), Path("/usr/local"),
                Path("/etc"), Path("/var"), Path("/var/lib"), Path("/opt"),
                Path("/tmp"), Path("/var/tmp"), home / ".config", home / ".local",
                home / ".local" / "share", home / "Library",
                home / "Library" / "Application Support", home / "Documents",
                home / "Desktop", home / "Downloads"}
    require(directory not in critical, "data_dir cannot be a home, shared or application root")
    native = [home / ".codex", home / ".claude"]
    for key in ("codex_home", "claude_home"):
        if key in config:
            native.append(Path(os.path.realpath(config[key])))
    for key in ("CODEX_HOME", "CLAUDE_CONFIG_DIR"):
        value = os.environ.get(key)
        if value and os.path.isabs(value):
            native.append(Path(os.path.realpath(value)))
    require(not any(overlaps(directory, path) for path in native),
            "Runner data must be separate from native Agent homes")
    protected = [home / ".local" / "share" / "agentrepo" / "runner-tools",
                 home / "Library" / "Application Support" / "AgentRepo" / "runner-tools",
                 Path(config["binary"])]
    if config_path is not None:
        protected.append(config_path)
    require(not any(overlaps(directory, path) for path in protected),
            "Runner data cannot overlap config, binary, installed tools or private logs")
    require(not (directory / ".git").exists() and not (directory / "AGENTS.md").exists(),
            "data_dir cannot be a source checkout")
    if directory.exists():
        private_dir(directory)
        children = list(directory.iterdir())
        require(not any(entry.is_symlink() for entry in children), "data_dir contains a symlink")
        entries = {entry.name for entry in children}
        if entries:
            require(entries <= {"server.lock", "runner", "logs", "launches"}
                    and (directory / "runner").is_dir()
                    and (directory / "runner" / "device.json").is_file(),
                    "existing nonempty data_dir must be a recognizable Runner-only directory")


def assert_attachments(data, directory):
    """Validate the opt-in native attachment closure before anything is started.

    Every root must be an existing, owned directory narrower than the home
    directory and disjoint from Runner state and Agent native homes. The Go
    engine re-checks all of it; this copy keeps the deployed configuration from
    starting a Runner that can only fail closed at checkpoint time.
    """
    enabled = data.get("native_attachments_enabled")
    if enabled is not None:
        require(type(enabled) is bool, "native_attachments_enabled must be a boolean")
    if not enabled:
        for key in ATTACHMENT_KEYS:
            require(key not in data, key + " requires native_attachments_enabled: true")
        return
    require("attachment_roots" in data,
            "attachment_roots is required when native_attachments_enabled is true")
    roots = data["attachment_roots"]
    require(isinstance(roots, list) and bool(roots),
            "attachment_roots must be a nonempty array of absolute directories")
    home = Path(os.path.realpath(pwd.getpwuid(os.getuid()).pw_dir))
    if sys.platform == "darwin":
        tools = home / "Library" / "Application Support" / "AgentRepo" / "runner-tools"
    else:
        tools = home / ".local" / "share" / "agentrepo" / "runner-tools"
    native = [home / ".codex", home / ".claude"]
    for key in ("codex_home", "claude_home"):
        if key in data:
            native.append(Path(os.path.realpath(data[key])))
    resolved = []
    for item in roots:
        root = canonical(str(item), exists=True)
        trusted_parents(root)
        require(root.is_dir(), "each attachment root must be an existing directory")
        require(root != home, "an attachment root must be narrower than the home directory")
        require(not overlaps(root, directory), "attachment roots must not overlap Runner data")
        require(not overlaps(root, tools), "attachment roots must not contain managed Runner tools or logs")
        for path in native:
            require(not overlaps(root, path), "attachment roots must not overlap an Agent native home")
        resolved.append(str(root))
    data["attachment_roots"] = resolved
    for key, default in ATTACHMENT_LIMITS:
        value = data.get(key, default)
        require(type(value) is int and value > 0, key + " must be a positive integer")
        data[key] = value
    require(data["attachment_file_bytes"] <= data["attachment_total_bytes"],
            "attachment_file_bytes cannot exceed attachment_total_bytes")


def validate_config(data, config_path=None):
    require(isinstance(data, dict) and not set(data) - KEYS and REQUIRED <= set(data),
            "unknown/secret config keys or missing required keys")
    require(type(data["schema_version"]) is int and data["schema_version"] == 1,
            "unsupported config schema_version")
    for key in REQUIRED - {"schema_version"}:
        require(text(data[key]), "required config strings must be nonempty and single-line")
    binary = canonical(data["binary"], exists=True)
    trusted_parents(binary)
    require(binary.is_file() and os.access(str(binary), os.X_OK), "binary is not executable")
    directory = canonical(data["data_dir"])
    require(not (directory / "hub" / "agentrepo.db").exists(),
            "Runner data_dir contains a Hub database; choose a separate directory")
    for key in ("codex_home", "claude_home", "codex_bin", "claude_bin"):
        if key in data:
            canonical(data[key], exists=True)
    if "session_policy" in data:
        require(data["session_policy"] in ("sync", "connect-only"),
                "session_policy must be sync or connect-only")
    if "agent_proxy" in data:
        proxy = data["agent_proxy"]
        require(isinstance(proxy, str) and proxy.strip() == proxy and proxy
                and not any(c.isspace() for c in proxy) and "?" not in proxy and "#" not in proxy,
                "agent_proxy must be a credential-free proxy URL without query or whitespace")
        require(re.fullmatch(r"(https?|socks5h?)://[^/@]+", proxy) is not None,
                "agent_proxy must not embed credentials or a path")
    if "agent_no_proxy" in data:
        require("agent_proxy" in data, "agent_no_proxy requires agent_proxy")
        entries = data["agent_no_proxy"]
        require(isinstance(entries, str) and entries and not any(c.isspace() for c in entries),
                "agent_no_proxy must be a comma-separated list without whitespace")
    if "tailnet" in data:
        require(type(data["tailnet"]) is bool, "tailnet must be a boolean")
    if "tailnet_hostname" in data:
        require(data.get("tailnet") is True, "tailnet_hostname requires tailnet: true")
        require(isinstance(data["tailnet_hostname"], str)
                and re.fullmatch(r"[a-z0-9][a-z0-9-]{0,62}", data["tailnet_hostname"]),
                "tailnet_hostname must be a lowercase DNS label")
    if "path" in data:
        require(isinstance(data["path"], list) and bool(data["path"]), "path must be a nonempty array")
        for item in data["path"]:
            require(":" not in str(item), "PATH entries cannot contain a colon")
            canonical(item, exists=True)
    validate_data_target(directory, data, config_path)
    assert_attachments(data, directory)
    try:
        url = urlsplit(data["hub_url"])
        _ = url.port
        valid = (url.scheme in ("https", "http") and bool(url.hostname)
                 and url.username is None and url.password is None
                 and "?" not in data["hub_url"] and "#" not in data["hub_url"]
                 and (url.port is None or 1 <= url.port <= 65535)
                 and not url.query and not url.fragment and url.path in ("", "/"))
        if url.scheme == "http":
            valid = valid and url.hostname in ("127.0.0.1", "::1")
        require(valid and not any(c.isspace() for c in data["hub_url"]),
                "Hub requires HTTPS (HTTP allowed only for literal 127.0.0.1 or ::1)")
    except ValueError:
        raise Failure("invalid Hub URL") from None
    return data


def load_config(path):
    data = validate_config(read_json(path), path)
    digest = hashlib.sha256(path.read_bytes()).hexdigest()
    return data, digest


def digest_bytes(contents):
    return hashlib.sha256(contents).hexdigest()


class Context:
    def __init__(self, config):
        require(sys.platform in ("linux", "darwin") and os.geteuid() != 0,
                "run as the actual non-root Linux/macOS user, not sudo")
        self.mac = sys.platform == "darwin"
        self.uid = os.getuid()
        self.home = Path(os.path.realpath(pwd.getpwuid(self.uid).pw_dir))
        self.config = canonical(config)
        base = self.home / "Library" / "Application Support" / "AgentRepo" if self.mac else self.home / ".local" / "share" / "agentrepo"
        self.root = base / "runner-tools"
        self.receipt_path = self.root / "ownership.json"
        self.launcher = self.root / "runnerctl.py"
        self.logs = self.root / "logs"
        self.block = self.root / "start.blocked"
        self.manager_file = (self.home / "Library" / "LaunchAgents" / (LABEL + ".plist")
                             if self.mac else self.home / ".config" / "systemd" / "user" / UNIT)
        self.domain = "gui/" + str(self.uid)
        self.target = self.domain + "/" + LABEL

    @contextlib.contextmanager
    def lock(self):
        private_dir(self.root, create=True)
        lock = self.root / "lifecycle.lock"
        if lock.exists() or lock.is_symlink():
            private_file(lock)
        fd = os.open(str(lock), os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
        try:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                raise Failure("another lifecycle operation is in progress") from None
            yield
        finally:
            os.close(fd)

    @contextlib.contextmanager
    def launch_gate(self):
        # Separate from lifecycle.lock: systemctl start can synchronously launch
        # run while install owns lifecycle.lock. This FD closes atomically on exec.
        private_dir(self.root)
        path = self.root / "launch.lock"
        if path.exists() or path.is_symlink():
            private_file(path)
        fd = os.open(str(path), os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX)
            yield
        finally:
            os.close(fd)

    def lifetime_lock(self, inheritable=False):
        # Only this descriptor may survive Runner exec: it closes the gap before
        # Runner creates its own server.lock/control endpoint. It is NOT a stop
        # proof, never replaces core server.lock, and is never used to signal a PID.
        private_dir(self.root)
        path = self.root / "lifetime.lock"
        if path.exists() or path.is_symlink():
            private_file(path)
        fd = os.open(str(path), os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            os.set_inheritable(fd, inheritable)
            return fd
        except BlockingIOError:
            os.close(fd)
            raise Failure("managed Runner lifetime is occupied; stop/start remains pending") from None
        except BaseException:
            os.close(fd)
            raise

    @contextlib.contextmanager
    def lifetime_free(self):
        fd = self.lifetime_lock()
        try:
            yield
        finally:
            os.close(fd)

    def receipt(self, required=True):
        if not self.receipt_path.exists():
            require(not required, "not installed by this tool")
            return None
        data = read_json(self.receipt_path)
        require(isinstance(data, dict) and data.get("owner") == OWNER
                and data.get("uid") == self.uid and data.get("config") == str(self.config),
                "foreign resource or different config owns this installation")
        require(isinstance(data.get("snapshot"), dict), "invalid installation receipt")
        return data

    def save(self, receipt):
        atomic(self.receipt_path, (json.dumps(receipt, ensure_ascii=False, indent=2) + "\n").encode())

    def command(self, args, ok=(0,), capture=True):
        # No timeout: subprocess.run(timeout=...) kills children on timeout.
        result = subprocess.run(args, stdout=subprocess.PIPE if capture else None,
                                stderr=subprocess.PIPE if capture else None, check=False)
        require(result.returncode in ok, "manager command failed; inspect user-manager logs locally")
        return result

    def manager_present(self):
        if self.mac:
            return self.command(["launchctl", "print", self.target], ok=tuple(range(256))).returncode == 0
        result = self.command(["systemctl", "--user", "show", "--property=LoadState", "--value", UNIT], ok=(0, 1, 4))
        state = result.stdout.decode("utf-8", "replace").strip()
        require(state in ("loaded", "not-found", "masked", "error"), "user systemd is unavailable")
        return state != "not-found"

    def assert_owned_resource(self, receipt):
        if receipt and receipt.get("installed"):
            require(self.manager_file.exists(), "owned manager resource is missing; manual repair is required")
            private_file(self.launcher)
            require(receipt.get("launcher_sha256") == digest_bytes(self.launcher.read_bytes()),
                    "installed launcher changed; refusing lifecycle changes")
        if self.manager_file.exists() or self.manager_file.is_symlink():
            private_file(self.manager_file)
            require(receipt and receipt.get("resource_sha256") == digest_bytes(self.manager_file.read_bytes()),
                    "manager resource is foreign or has changed; refusing to replace it")
            if not self.mac and self.manager_present():
                fragment = self.command(["systemctl", "--user", "show", "--property=FragmentPath", "--value", UNIT]).stdout.decode("utf-8", "replace").strip()
                overrides = self.command(["systemctl", "--user", "show", "--property=DropInPaths", "--value", UNIT]).stdout.strip()
                require(fragment == str(self.manager_file) and not overrides,
                        "foreign systemd fragment/drop-ins detected; refusing lifecycle changes")
        elif self.manager_present():
            raise Failure("a loaded foreign manager resource exists without our owned file")

    def block_starts(self):
        with self.launch_gate():
            atomic(self.block, b"Starts blocked until an explicit successful start/install.\n")

    def unblock_starts(self):
        with self.launch_gate():
            if self.block.exists() or self.block.is_symlink():
                private_file(self.block)
                self.block.unlink()

    def disable(self):
        if self.mac:
            self.command(["launchctl", "disable", self.target])
        else:
            self.command(["systemctl", "--user", "disable", UNIT])

    def teardown(self):
        if self.mac:
            if self.manager_present():
                self.command(["launchctl", "bootout", self.target])
        else:
            self.command(["systemctl", "--user", "stop", UNIT])

    def activate(self):
        if self.mac:
            self.command(["launchctl", "enable", self.target])
            if not self.manager_present():
                self.command(["launchctl", "bootstrap", self.domain, str(self.manager_file)])
            else:
                # No -k: never kill an existing Runner to restart the job.
                self.command(["launchctl", "kickstart", self.target])
        else:
            self.command(["systemctl", "--user", "daemon-reload"])
            self.command(["systemctl", "--user", "enable", UNIT])
            self.command(["systemctl", "--user", "start", UNIT])


def runner_args(config, pairing=None):
    result = [config["binary"], "runner", "--hub-url", config["hub_url"],
              "--data-dir", config["data_dir"], "--device-name", config["device_name"]]
    for key in ("codex_home", "claude_home", "codex_bin", "claude_bin"):
        if key in config:
            result += ["--" + key.replace("_", "-"), config[key]]
    if "session_policy" in config:
        result += ["--session-policy", config["session_policy"]]
    if "agent_proxy" in config:
        result += ["--agent-proxy", config["agent_proxy"]]
        if "agent_no_proxy" in config:
            result += ["--agent-no-proxy", config["agent_no_proxy"]]
    if config.get("tailnet"):
        result += ["--tailnet"]
        if "tailnet_hostname" in config:
            result += ["--tailnet-hostname", config["tailnet_hostname"]]
    if config.get("native_attachments_enabled"):
        result += ["--native-attachments-enabled"]
        for root in config["attachment_roots"]:
            result += ["--attachment-root", root]
        for key in ("attachment_max_count", "attachment_total_bytes",
                    "attachment_file_bytes", "attachment_depth"):
            result += ["--" + key.replace("_", "-"), str(config[key])]
    if pairing:
        result += ["--pair-token", pairing]
    return result


def environment(ctx, config):
    env = dict(os.environ)
    env["HOME"] = str(ctx.home)
    env["PATH"] = ":".join(config.get("path", ["/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"]))
    return env


def paired(config):
    directory = Path(config["data_dir"])
    private_dir(directory)
    identity = read_json(directory / "runner" / "device.json")
    require(isinstance(identity, dict)
            and isinstance(identity.get("device_id"), str)
            and re.fullmatch(r"[A-Za-z0-9_-]{8,128}", identity["device_id"])
            and isinstance(identity.get("token"), str) and bool(identity["token"]),
            "pair the Runner before installing/starting autostart")


def lifecycle_instance(directory):
    for filename in ("control.json", "exit.json"):
        path = directory / "runner" / filename
        if path.exists() or path.is_symlink():
            record = read_json(path)
            require(isinstance(record, dict) and isinstance(record.get("instance"), str)
                    and re.fullmatch(r"[0-9a-f]{32}", record["instance"]),
                    "invalid lifecycle identity; inspect retained evidence")
            return record["instance"]
    raise Failure("no lifecycle identity; stop state remains unknown")


def stopped_without_successor(directory, instance):
    # runner-stop may report the original stopped even if a successor won the
    # lock. Such a result must NOT authorize unloading that successor's manager.
    lock = directory / "server.lock"
    private_file(lock)
    fd = os.open(str(lock), os.O_RDWR | os.O_NOFOLLOW)
    try:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise Failure("data directory occupied after stop; do not unload or replace resources") from None
        require(lifecycle_instance(directory) == instance, "a successor appeared; lifecycle state requires manual inspection")
        record = read_json(directory / "runner" / "exit.json")
        require(record.get("instance") == instance and record.get("status") == "stopped",
                "matching stopped receipt is missing")
    finally:
        os.close(fd)


def stop_proof(ctx, receipt):
    # Never obtain these from an edited configuration. A missing old binary or
    # unknown stop state is a blocker, not permission to use a new binary/path.
    config = validate_config(receipt["snapshot"], ctx.config)
    private_dir(Path(config["data_dir"]))
    instance = lifecycle_instance(Path(config["data_dir"]))
    result = subprocess.run([config["binary"], "runner-stop", "--data-dir", config["data_dir"]],
                            env=environment(ctx, config), stdout=subprocess.PIPE,
                            stderr=subprocess.PIPE, check=False)
    require(result.returncode == 0 and result.stdout.strip() in (b"stopped", b"already-stopped"),
            "Runner stop remains unconfirmed; data/evidence retained, no process was killed")
    with ctx.lifetime_free():
        stopped_without_successor(Path(config["data_dir"]), instance)


def systemd_quote(value):
    # systemd performs specifier and environment expansion without a shell.
    return '"' + value.replace("%", "%%").replace("$", "$$").replace("\\", "\\\\").replace('"', '\\"') + '"'


def resource(ctx, python, digest):
    args = [python, str(ctx.launcher), "run", "--config", str(ctx.config), "--expected-digest", digest]
    if ctx.mac:
        return plistlib.dumps({"Label": LABEL, "ProgramArguments": args,
                               "RunAtLoad": True, "KeepAlive": False,
                               "WorkingDirectory": str(ctx.home), "Umask": 0o077,
                               "StandardOutPath": str(ctx.logs / "runner.stdout.log"),
                               "StandardErrorPath": str(ctx.logs / "runner.stderr.log")}, sort_keys=True)
    stop = [python, str(ctx.launcher), "manager-stop", "--config", str(ctx.config)]
    value = """# Generated by agentrepo runnerctl. Do not edit in place.
[Unit]
Description=AgentRepo per-user Runner

[Service]
Type=simple
ExecStart={start}
ExecStop={stop}
Restart=no
TimeoutStopSec=60
# Deliberate: no SIGTERM/SIGKILL fallback after unconfirmed runner-stop.
# KillMode=none is deprecated in systemd; see runner-installation documentation.
KillMode=none
SendSIGKILL=no
UMask=0077

[Install]
WantedBy=default.target
""".format(start=" ".join(map(systemd_quote, args)), stop=" ".join(map(systemd_quote, stop)))
    return value.encode()


def current(ctx, receipt, expected=None):
    require(receipt.get("installed") is True, "autostart is not installed")
    config, digest = load_config(ctx.config)
    require(digest == receipt.get("config_sha256") and (expected is None or expected == digest),
            "config changed; stop using the installed receipt before reinstalling")
    require(not ctx.block.exists() and receipt.get("enabled") is True, "managed starts are disabled")
    paired(config)
    return config


def install(ctx):
    config, digest = load_config(ctx.config)
    private_dir(Path(config["data_dir"]), create=True)
    paired(config)
    old = ctx.receipt(required=False)
    ctx.assert_owned_resource(old)
    if old and old.get("installed"):
        require(old.get("config_sha256") == digest,
                "installed config changed; stop successfully, then uninstall with old receipt before reinstalling")
        say("already installed; existing enabled/stopped state was preserved")
        return
    # A new registration must not attach to an already running/manual Runner.
    # Pairing is complete only after the foreground Runner stopped normally.
    directory = Path(config["data_dir"])
    with ctx.lifetime_free():
        stopped_without_successor(directory, lifecycle_instance(directory))
    # A previous stop/uninstall receipt can be reused, but cannot silently point
    # at another config path or an unowned manager resource.
    private_dir(ctx.logs, create=True)
    # Manager-owned shared directories (LaunchAgents/systemd/user) often already
    # have mode 0755. Do not chmod directories containing unrelated applications;
    # our generated resource is private, and new parent directories start at 0700.
    parent = ctx.manager_file.parent
    canonical(str(parent))
    trusted_parents(parent)
    missing = []
    cursor = parent
    while not cursor.exists():
        missing.append(cursor)
        cursor = cursor.parent
    for directory in reversed(missing):
        directory.mkdir(mode=0o700)
    require(parent.is_dir() and parent.stat().st_uid == ctx.uid,
            "manager directory must belong to this user")
    python = str(Path(sys.executable).resolve())
    canonical(python, exists=True)
    trusted_parents(Path(python))
    launcher_source = Path(__file__).resolve()
    launcher_bytes = launcher_source.read_bytes()
    if launcher_source != ctx.launcher:
        atomic(ctx.launcher, launcher_bytes)
    else:
        private_file(ctx.launcher)
    payload = resource(ctx, python, digest)
    rec = {"owner": OWNER, "uid": ctx.uid, "config": str(ctx.config),
           "config_sha256": digest, "snapshot": config,
           "resource_sha256": digest_bytes(payload), "launcher_sha256": digest_bytes(launcher_bytes), "installed": True,
           "enabled": False, "state": "installing"}
    # Save ownership BEFORE any manager operation so a partial installation is
    # safely attributable and can be stopped later. Never unload on start failure.
    ctx.block_starts()
    ctx.save(rec)
    atomic(ctx.manager_file, payload, private_parent=False)
    if ctx.mac:
        for filename in ("runner.stdout.log", "runner.stderr.log"):
            path = ctx.logs / filename
            if not path.exists():
                atomic(path, b"")
            else:
                private_file(path)
    rec["enabled"] = True
    rec["state"] = "start-requested"
    ctx.save(rec)
    ctx.unblock_starts()
    try:
        ctx.activate()
    except (Failure, OSError):
        ctx.block_starts()
        rec["enabled"] = False
        rec["state"] = "installation-needs-attention"
        ctx.save(rec)
        # Bootstrap/start may have succeeded before a later manager error.
        # Retain all newly-created resources instead of killing an unknown Run.
        raise Failure("installation incomplete; owned files retained; stop must be confirmed before cleanup") from None
    say("installation/start requested; this does not prove Hub connectivity")
    if ctx.mac:
        say("macOS observation/upload only; managed execution is not supported")
    else:
        say("namespace capability has not been checked; use explicit preflight before managed Linux execution")


def start(ctx):
    receipt = ctx.receipt()
    ctx.assert_owned_resource(receipt)
    require(receipt.get("installed") is True, "install first")
    config, digest = load_config(ctx.config)
    require(digest == receipt.get("config_sha256"), "config changed; successful stop/uninstall/reinstall required")
    paired(config)
    receipt["enabled"] = True
    receipt["state"] = "start-requested"
    ctx.save(receipt)
    ctx.unblock_starts()
    try:
        ctx.activate()
    except (Failure, OSError):
        ctx.block_starts()
        receipt["enabled"] = False
        receipt["state"] = "start-needs-attention"
        ctx.save(receipt)
        raise Failure("start failed or remains uncertain; no process was killed") from None
    say("start requested; connectivity and runtime replacement may still need attention")


def stop(ctx, uninstall=False):
    receipt = ctx.receipt()
    ctx.assert_owned_resource(receipt)
    if not receipt.get("installed"):
        say("already uninstalled; retained data/config were not changed")
        return
    ctx.block_starts()
    receipt["enabled"] = False
    receipt["state"] = "stop-pending"
    ctx.save(receipt)
    ctx.disable()  # Failure is fail-closed: never proceed to unload/kill.
    stop_proof(ctx, receipt)
    ctx.teardown()  # Executed only after confirmed stopped/already-stopped.
    receipt["state"] = "stopped"
    if uninstall:
        ctx.assert_owned_resource(receipt)
        if ctx.manager_file.exists():
            # Exact owned manager file, not user/native data. No recursive delete.
            ctx.manager_file.unlink()
        if not ctx.mac:
            ctx.command(["systemctl", "--user", "daemon-reload"])
        receipt["installed"] = False
        receipt["state"] = "uninstalled"
    ctx.save(receipt)
    say(receipt["state"] + "; binary, config, identity and evidence retained")


def manager_stop(ctx):
    # Do not take lifecycle.lock: systemctl stop can be awaiting this callback.
    receipt = ctx.receipt()
    ctx.block_starts()
    # Marker alone blocks future runs. Do not overwrite a newer receipt here.
    stop_proof(ctx, receipt)


def pair(ctx):
    config, _ = load_config(ctx.config)
    receipt = ctx.receipt(required=False)
    require(not receipt or not receipt.get("installed"), "stop and uninstall existing autostart before pairing")
    ctx.assert_owned_resource(receipt)
    private_dir(Path(config["data_dir"]), create=True)
    require(sys.stdin.isatty(), "pair requires an interactive terminal for hidden input")
    code = getpass.getpass("One-time pairing code (not stored): ")
    require(re.fullmatch(r"arp_[A-Za-z0-9_-]+", code) is not None, "invalid pairing code")
    say("pairing foreground Runner; Ctrl-C normally to finish, then install autostart")
    say("the current CLI passes the short-lived code in child argv; it is never written to config/logs by this tool")
    previous = signal.signal(signal.SIGINT, lambda signum, frame: None)
    try:
        # Same foreground group: terminal SIGINT reaches Runner normally. A Python
        # handler (not SIG_IGN) prevents the parent from abandoning the child.
        child = subprocess.Popen(runner_args(config, code), env=environment(ctx, config))
        code = None
        result = child.wait()
    finally:
        signal.signal(signal.SIGINT, previous)
    require(result == 0, "pairing Runner exited unsuccessfully; inspect local evidence")
    paired(config)
    stop_proof(ctx, {"snapshot": config})
    say("paired and normal stop confirmed; one-time code was not persisted by this tool")


def run(ctx, expected):
    receipt = ctx.receipt()
    require(expected is not None, "run is a manager-only entry; use start")
    with ctx.launch_gate():
        # Re-read inside the launch/disable barrier, not before acquiring it.
        receipt = ctx.receipt()
        config = current(ctx, receipt, expected)
        ctx.assert_owned_resource(receipt)
        private_dir(Path(config["data_dir"]))
        if ctx.mac:
            say("macOS observation/upload only; managed execution is not supported")
        os.umask(0o077)
        os.chdir(str(ctx.home))
        # lifecycle.lock is not held; launch.lock is close-on-exec. The distinct
        # lifetime descriptor alone survives until Runner exits, fencing the
        # exec-to-core-lock startup gap. Go-created Agent subprocesses do not
        # receive this descriptor unless they explicitly request inherited FDs.
        lifetime_fd = ctx.lifetime_lock(inheritable=True)
        try:
            os.execve(config["binary"], runner_args(config), environment(ctx, config))
        except BaseException:
            os.close(lifetime_fd)
            raise


def status(ctx):
    if not ctx.root.exists():
        print("not-installed; Hub connectivity not assessed")
        return
    private_dir(ctx.root)
    receipt = ctx.receipt(required=False)
    if not receipt:
        print("not-installed; Hub connectivity not assessed")
        return
    ctx.assert_owned_resource(receipt)
    snapshot = receipt["snapshot"]
    state = "unknown"
    endpoint_present = False
    try:
        directory = canonical(snapshot["data_dir"], exists=True)
        private_dir(directory)
        endpoint = directory / "runner" / "control.json"
        if endpoint.exists():
            private_file(endpoint)
            endpoint_present = True
        record = read_json(directory / "runner" / "exit.json")
        if isinstance(record, dict) and record.get("status") in ("running", "stopped", "unconfirmed"):
            state = record["status"]
    except (Failure, OSError):
        pass
    # A durable record/endpoint alone is NOT a liveness or current stop proof.
    print(json.dumps({"installed": bool(receipt.get("installed")),
                      "managed_starts_enabled": bool(receipt.get("enabled")) and not ctx.block.exists(),
                      "manager_loaded": ctx.manager_present(),
                      "last_lifecycle_state": receipt.get("state", "unknown"),
                      "recorded_exit_status": state, "control_record_present": endpoint_present,
                      "process_liveness": "not-proven", "hub_connectivity": "not-assessed"}))


def preflight(ctx):
    config, _ = load_config(ctx.config)
    require(not ctx.mac, "macOS supports observation/upload only; no managed supervisor is available")
    tool = canonical("/usr/bin/unshare", exists=True)
    trusted_parents(tool)
    require(tool.is_file() and os.access(str(tool), os.X_OK),
            "system unshare is unavailable; managed namespace capability not established")
    result = subprocess.run([str(tool), "--user", "--map-root-user", "--pid", "--fork", "/bin/true"],
                            env=environment(ctx, config), stdout=subprocess.PIPE,
                            stderr=subprocess.PIPE, check=False)
    require(result.returncode == 0, "user/PID namespace probe failed; inspect policy/seccomp/AppArmor manually")
    say("basic namespace probe passed; this is not a real Runner/Agent supervised-execution proof")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("pair", "install", "start", "stop", "status", "uninstall", "run", "manager-stop", "preflight"))
    default = Path(os.path.realpath(os.path.expanduser("~"))) / ("Library/Application Support/AgentRepo/runner.json" if sys.platform == "darwin" else ".config/agentrepo/runner.json")
    parser.add_argument("--config", default=str(default))
    parser.add_argument("--expected-digest", help=argparse.SUPPRESS)
    args = parser.parse_args()
    ctx = Context(args.config)
    if args.action == "run":
        run(ctx, args.expected_digest)
    elif args.action == "manager-stop":
        manager_stop(ctx)
    elif args.action == "status":
        status(ctx)
    else:
        with ctx.lock():
            if args.action == "pair":
                pair(ctx)
            elif args.action == "install":
                install(ctx)
            elif args.action == "start":
                start(ctx)
            elif args.action == "stop":
                stop(ctx)
            elif args.action == "uninstall":
                stop(ctx, uninstall=True)
            elif args.action == "preflight":
                preflight(ctx)


if __name__ == "__main__":
    try:
        main()
    except Failure as error:
        say(str(error))
        sys.exit(1)
    except KeyboardInterrupt:
        say("interrupted; no forced termination or cleanup was performed")
        sys.exit(130)
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError):
        # Never print command arguments, JSON contents, endpoint secrets or tracebacks.
        say("operation failed; retained configuration/evidence require local inspection")
        sys.exit(1)
