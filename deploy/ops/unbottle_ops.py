#!/usr/bin/env python3
"""Unbottle operations: preflight checks, encrypted cold backups and isolated restores.

Plain Python standard library plus the Docker CLI and the age CLI (https://age-encryption.org,
v1.3.2 tested). See docs/recovery-operations.md for the procedures this implements.

    unbottle_ops.py preflight --project unbottle --env-file deploy/.env --recipients R
    unbottle_ops.py backup    --project unbottle --recipients R --out /backups [--env-file deploy/.env --secrets-dir deploy/secrets] [--sign-key K]
    unbottle_ops.py verify    --backup DIR [--identity I] [--allowed-signers S --signer NAME]
    unbottle_ops.py restore   --backup DIR --identity I --target-project NEW [--allowed-signers S --signer NAME] [--config-out DIR]

Backups are cold: every container that mounts a backed-up volume must already be stopped.
The tool refuses to run otherwise and never stops or starts services itself. Each volume is
read by a throwaway container (no network, read-only root, one capability) and its tar stream
is piped straight into `age`, so no plaintext archive is written anywhere. Restores only ever
create new, labelled volumes; an existing volume is never written to. Archives are decrypted
on the host, every entry is checked (no absolute or `..` paths, no escaping links, no device
files), and the checked stream is extracted by another isolated container that can only write
to the new volume. Any failure removes exactly the volumes this restore created.
"""

import argparse
import datetime
import hashlib
import json
import os
import posixpath
import re
import secrets
import shutil
import signal
import stat
import subprocess
import sys
import tarfile
import threading
import time

FORMAT = "unbottle-backup/1"
TOOL_VERSION = "1"
CHUNK = 1 << 20
SIGN_NAMESPACE = "unbottle-backup"
DEFAULT_HELPER = "alpine:3.24"
# compose volume key -> role recorded in the manifest
DEFAULT_VOLUMES = {"unbottle-data": "data", "minio-data": "media"}
SAFE_STATES = {"exited", "created", "dead"}
OPS_LABEL = "io.unbottle.ops.run"
RESTORE_LABEL = "io.unbottle.restore.id"


class OpsError(Exception):
    pass


def log(msg):
    print(f"unbottle-ops: {msg}", file=sys.stderr, flush=True)


def utcnow():
    return datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


# --- Docker -------------------------------------------------------------------------------

def docker(*args, check=True, input=None):
    p = subprocess.run(["docker", *args], capture_output=True, text=True, input=input)
    if check and p.returncode != 0:
        raise OpsError(f"docker {args[0]} failed: {p.stderr.strip()[:500]}")
    return p


def volume_labels(name):
    """Labels of a volume, or None if it doesn't exist."""
    p = docker("volume", "inspect", "--format", "{{json .Labels}}", name, check=False)
    if p.returncode != 0:
        return None
    return json.loads(p.stdout.strip() or "null") or {}


def project_volumes(project):
    """compose volume key -> Docker volume name, for one compose project."""
    out = docker("volume", "ls", "-q", "--filter", f"label=com.docker.compose.project={project}").stdout.split()
    found = {}
    for name in out:
        key = (volume_labels(name) or {}).get("com.docker.compose.volume")
        if key:
            found[key] = name
    # A volume created outside compose (e.g. by `docker run -v`) has no compose labels but
    # compose still uses it by its conventional name.
    for key in DEFAULT_VOLUMES:
        if key not in found and volume_labels(f"{project}_{key}") is not None:
            found[key] = f"{project}_{key}"
    return found


# Only these fields are read from `docker inspect`; environment and other configuration
# (which can hold credentials) are never requested.
INSPECT_FORMAT = ('{"id":{{json .Id}},"name":{{json .Name}},"state":{{json .State}},'
                  '"image_id":{{json .Image}},"image_ref":{{json .Config.Image}},'
                  '"service":{{json (index .Config.Labels "com.docker.compose.service")}},'
                  '"project":{{json (index .Config.Labels "com.docker.compose.project")}},'
                  '"ops_run":{{json (index .Config.Labels "' + OPS_LABEL + '")}},'
                  '"ports":{{json .HostConfig.PortBindings}},'
                  '"mounts":{{json .Mounts}}}')


def inspect_containers(ids):
    if not ids:
        return []
    out = docker("inspect", "--type", "container", "--format", INSPECT_FORMAT, *ids).stdout
    found = []
    for line in out.splitlines():
        if line.strip():
            c = json.loads(line)
            state = c.pop("state")
            c["status"], c["health"] = state.get("Status"), (state.get("Health") or {}).get("Status")
            c["mounts"] = [{"type": m.get("Type"), "name": m.get("Name", ""), "destination": m.get("Destination"), "rw": m.get("RW")}
                           for m in c["mounts"] or []]
            found.append(c)
    return found


def containers_using(volume):
    ids = docker("ps", "-a", "-q", "--no-trunc", "--filter", f"volume={volume}").stdout.split()
    return [c for c in inspect_containers(ids)
            if any(m["type"] == "volume" and m["name"] == volume for m in c["mounts"])]


def image_id(ref):
    p = docker("image", "inspect", "--format", "{{.Id}}", ref, check=False)
    if p.returncode != 0:
        raise OpsError(f"image {ref} is not available locally (pull it first)")
    return p.stdout.strip()


def isolated_run(run_id, image, volume, mount, caps, entry, args, interactive=False, name=None):
    """A throwaway container that sees only one volume: no network, read-only root, no
    new privileges, only the listed capabilities, and no log driver (so nothing streamed
    through it is persisted by Docker)."""
    cmd = ["docker", "run", "--rm", "--log-driver", "none", "--network", "none", "--read-only",
           "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--pids-limit", "64",
           "--user", "0:0", "--label", f"{OPS_LABEL}={run_id}"]
    for c in caps:
        cmd += ["--cap-add", c]
    if interactive:
        cmd.append("-i")
    if name:
        cmd += ["--name", name]
    cmd += ["-v", f"{volume}:{mount}", "--entrypoint", entry, image, *args]
    return cmd


def remove_ops_containers(run_id):
    ids = docker("ps", "-a", "-q", "--filter", f"label={OPS_LABEL}={run_id}", check=False).stdout.split()
    if ids:
        docker("rm", "-f", *ids, check=False)


# --- Processes and streams ------------------------------------------------------------------

class Proc:
    """A subprocess whose stderr is collected in the background (bounded)."""

    def __init__(self, cmd, **kw):
        self.cmd = cmd
        self.p = subprocess.Popen(cmd, stderr=subprocess.PIPE, **kw)
        self.err = b""
        self.t = threading.Thread(target=self._drain, daemon=True)
        self.t.start()

    def _drain(self):
        for chunk in iter(lambda: self.p.stderr.read(4096), b""):
            if len(self.err) < 8192:
                self.err += chunk

    def wait(self):
        rc = self.p.wait()
        self.t.join()
        return rc

    def kill(self):
        if self.p.poll() is None:
            self.p.kill()

    def error(self):
        return self.err.decode("utf-8", "replace").strip()[:1000]


class HashingReader:
    """Reads from src, hashing (and optionally copying to sink) everything read."""

    def __init__(self, src, sink=None):
        self.src, self.sink = src, sink
        self.sha, self.n = hashlib.sha256(), 0

    def read(self, size=-1):
        b = self.src.read(size if size and size > 0 else CHUNK)
        if b:
            self.sha.update(b)
            self.n += len(b)
            if self.sink is not None:
                self.sink.write(b)
        return b

    def drain(self):
        while self.read(CHUNK):
            pass


class HashingWriter:
    def __init__(self, sink):
        self.sink, self.sha, self.n = sink, hashlib.sha256(), 0

    def write(self, b):
        self.sha.update(b)
        self.n += len(b)
        self.sink.write(b)
        return len(b)


def sha256_file(path):
    h, n = hashlib.sha256(), 0
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    with os.fdopen(fd, "rb") as f:
        for b in iter(lambda: f.read(CHUNK), b""):
            h.update(b)
            n += len(b)
    return h.hexdigest(), n


# --- Archive checks --------------------------------------------------------------------------

class UnsafeArchive(OpsError):
    pass


class EntryChecker:
    """Rejects tar entries that could write outside the destination or create special
    files: absolute or `..` paths, links that escape, devices/FIFOs, duplicates, and paths
    through an earlier symlink. Strips setuid/setgid bits (counted)."""

    def __init__(self):
        self.seen, self.files, self.symlinks = set(), set(), set()
        self.stats = {"entries": 0, "files": 0, "dirs": 0, "symlinks": 0, "hardlinks": 0, "bytes": 0, "special_bits_stripped": 0}
        self.owners = set()

    @staticmethod
    def norm(name):
        if name.startswith("/"):
            raise UnsafeArchive(f"absolute path in archive: {name!r}")
        parts = [p for p in name.split("/") if p not in ("", ".")]
        if any(p == ".." for p in parts):
            raise UnsafeArchive(f"'..' in archive path: {name!r}")
        return "/".join(parts)

    def check(self, m):
        if "\x00" in m.name or "\x00" in (m.linkname or ""):
            raise UnsafeArchive("NUL byte in archive path")
        name = self.norm(m.name)
        if name in self.seen:
            raise UnsafeArchive(f"duplicate archive entry: {name!r}")
        parent = name.rsplit("/", 1)[0] if "/" in name else ""
        while parent:
            if parent in self.symlinks:
                raise UnsafeArchive(f"archive entry {name!r} goes through a symlink")
            parent = parent.rsplit("/", 1)[0] if "/" in parent else ""
        if name == "" and not m.isdir():
            raise UnsafeArchive("archive root is not a directory")
        if m.isreg():
            self.stats["files"] += 1
            self.stats["bytes"] += m.size
            self.files.add(name)
        elif m.isdir():
            self.stats["dirs"] += 1
        elif m.issym():
            if m.linkname.startswith("/"):
                raise UnsafeArchive(f"absolute symlink {name!r} -> {m.linkname!r}")
            target = posixpath.normpath(posixpath.join(posixpath.dirname(name), m.linkname))
            if target == ".." or target.startswith("../"):
                raise UnsafeArchive(f"symlink escapes the volume: {name!r} -> {m.linkname!r}")
            self.stats["symlinks"] += 1
            self.symlinks.add(name)
        elif m.islnk():
            if self.norm(m.linkname) not in self.files:
                raise UnsafeArchive(f"hard link {name!r} to an unknown file {m.linkname!r}")
            self.stats["hardlinks"] += 1
            m.size = 0
        else:
            raise UnsafeArchive(f"unsupported entry type for {name!r} (devices, FIFOs and sparse files are refused)")
        if m.mode & 0o6000:
            m.mode &= ~0o6000
            self.stats["special_bits_stripped"] += 1
        self.seen.add(name)
        self.stats["entries"] += 1
        self.owners.add(f"{m.uid}:{m.gid}")
        m.uname = m.gname = ""
        m.name = "./" + name if name else "."
        if m.islnk():
            m.linkname = "./" + self.norm(m.linkname)
        return name

    def summary(self):
        return dict(self.stats, owners=sorted(self.owners))


def read_db_header(tf, m):
    h = tf.extractfile(m).read(100)
    if len(h) < 100 or not h.startswith(b"SQLite format 3\x00"):
        raise OpsError("unbottle.db in the data volume is not an SQLite database")
    return int.from_bytes(h[60:64], "big")


# --- Files ---------------------------------------------------------------------------------

def make_private_dir(path):
    """Creates a new directory (never an existing path or symlink) with mode 0700."""
    os.mkdir(path, 0o700)
    st = os.lstat(path)
    if not stat.S_ISDIR(st.st_mode) or st.st_uid != os.getuid():
        raise OpsError(f"{path} is not a directory owned by this user")
    os.chmod(path, 0o700)
    return path


def open_new(dirpath, name):
    fd = os.open(os.path.join(dirpath, name), os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    return fd


def check_private_file(path, what, must_be_private=True):
    try:
        st = os.lstat(path)
    except FileNotFoundError:
        raise OpsError(f"{what} {path} does not exist")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        raise OpsError(f"{what} {path} must be a regular file (not a symlink)")
    if must_be_private and st.st_mode & 0o077:
        raise OpsError(f"{what} {path} is readable by others (mode {stat.S_IMODE(st.st_mode):o}); chmod 600 it")
    return st


def host_protected(path):
    """True if other host users can't reach path: it or an ancestor grants no search
    permission to group/other. (Files the container must read can then be 0644 in a 0755
    directory, as Unbottle runs as uid 10001.)"""
    p = os.path.abspath(path)
    while True:
        st = os.stat(p)
        if stat.S_ISDIR(st.st_mode) and not st.st_mode & 0o011:
            return True
        if p == "/":
            return False
        p = os.path.dirname(p)


CONTAINER_UID = 10001


def container_readable(st, want):
    """Whether uid 10001 (not in the owner's group) can read (and for dirs, search) it."""
    if st.st_uid == CONTAINER_UID:
        return st.st_mode & (want << 6) == want << 6
    return st.st_mode & want == want


def read_recipients(path):
    check_private_file(path, "recipients file", must_be_private=False)
    with open(path, encoding="utf-8") as f:
        text = f.read()
    if "AGE-SECRET-KEY-" in text.upper() or "PRIVATE KEY" in text:
        raise OpsError("the recipients file contains a private key; give it public recipients only (age-keygen -y)")
    recips = [line.strip() for line in text.splitlines() if line.strip() and not line.startswith("#")]
    if not recips or not all(r.startswith(("age1", "ssh-ed25519 ", "ssh-rsa ")) for r in recips):
        raise OpsError("the recipients file must list age1… or ssh- public keys, one per line")
    return recips


def age_version(age):
    p = subprocess.run([age, "--version"], capture_output=True, text=True)
    if p.returncode != 0:
        raise OpsError(f"{age} --version failed")
    return p.stdout.strip()


# --- Backup -----------------------------------------------------------------------------------

def check_stopped(volumes, phase):
    """All containers mounting the volumes, failing if any is not stopped."""
    seen, running = [], []
    for vol in volumes:
        for c in containers_using(vol):
            if c["ops_run"]:
                continue  # our own helper containers
            seen.append({k: c[k] for k in ("name", "status", "service", "project", "image_id", "image_ref")} | {"volume": vol})
            if c["status"] not in SAFE_STATES:
                running.append(f"{c['name'].lstrip('/')} ({c['status']}, uses {vol})")
    if running:
        raise OpsError(f"{phase}: containers using the volumes are not stopped: {', '.join(running)}. "
                       "Stop them first (e.g. `docker compose stop`); this tool never stops services itself.")
    return seen


def stream_volume_backup(args, run_id, role, key, volume, outdir, recipients_file):
    archive = f"{key}.tar.age"
    fd = open_new(outdir, archive)
    docker_cmd = isolated_run(run_id, args.helper_image, volume, "/src:ro", ["DAC_READ_SEARCH"], "tar",
                              ["-c", "-f", "-", "-C", "/src", "--numeric-owner", "."])
    src = Proc(docker_cmd, stdout=subprocess.PIPE)
    enc = Proc([args.age, "-e", "-R", recipients_file], stdin=subprocess.PIPE, stdout=fd)
    os.close(fd)
    checker, db = EntryChecker(), {}
    try:
        reader = HashingReader(src.p.stdout, enc.p.stdin)
        with tarfile.open(fileobj=reader, mode="r|") as tf:
            for m in tf:
                name = checker.check(m)
                if role == "data" and name == "unbottle.db" and m.isreg():
                    db["user_version"] = read_db_header(tf, m)
                    db["bytes"] = m.size
                if role == "data" and name == "unbottle.db-wal" and m.isreg():
                    db["wal_bytes"] = m.size
        reader.drain()
        enc.p.stdin.close()
    except BaseException:
        src.kill()
        enc.kill()
        raise
    finally:
        rc_src, rc_enc = src.wait(), enc.wait()
    if rc_src != 0:
        raise OpsError(f"reading volume {volume} failed: {src.error()}")
    if rc_enc != 0:
        raise OpsError(f"age failed: {enc.error()}")
    if role == "data" and "user_version" not in db:
        raise OpsError(f"volume {volume} has no unbottle.db: is this the Unbottle data volume?")
    csha, cbytes = sha256_file(os.path.join(outdir, archive))
    entry = {"role": role, "key": key, "volume": volume, "archive": archive,
             "plaintext_sha256": reader.sha.hexdigest(), "plaintext_bytes": reader.n,
             "ciphertext_sha256": csha, "ciphertext_bytes": cbytes, "contents": checker.summary()}
    if db:
        entry["database"] = db
    return entry


def config_backup(args, run_id, outdir, recipients_file):
    """Encrypts deploy/.env and deploy/secrets (needed to use the restored data: e.g.
    UNBOTTLE_SECRET decrypts stored provider tokens) without writing plaintext. The secrets
    directory is read through the same isolated helper container as the volumes, so it can
    stay owned by the service user (10001, mode 0700/0400) without sudo or looser modes."""
    archive = "config.tar.age"
    fd = open_new(outdir, archive)
    enc = Proc([args.age, "-e", "-R", recipients_file], stdin=subprocess.PIPE, stdout=fd)
    os.close(fd)
    w = HashingWriter(enc.p.stdin)
    listed, src = [], None
    try:
        with tarfile.open(fileobj=w, mode="w|", format=tarfile.PAX_FORMAT) as tf:
            if args.env_file:
                check_private_file(args.env_file, "env file")
                fd = os.open(args.env_file, os.O_RDONLY | os.O_NOFOLLOW)
                with os.fdopen(fd, "rb") as f:
                    st = os.fstat(f.fileno())
                    ti = tarfile.TarInfo("deploy/.env")
                    ti.size, ti.mode, ti.mtime, ti.uid, ti.gid = st.st_size, 0o600, int(st.st_mtime), st.st_uid, st.st_gid
                    tf.addfile(ti, f)
                listed.append({"path": "deploy/.env", "owner": f"{st.st_uid}:{st.st_gid}", "mode": "600"})
            if args.secrets_dir:
                sd = os.path.abspath(args.secrets_dir)
                st = os.lstat(sd)
                if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
                    raise OpsError(f"{sd} must be a directory (not a symlink)")
                if not host_protected(sd):
                    raise OpsError(f"{sd} is reachable by other host users; keep it (or deploy/) mode 0700")
                src = Proc(isolated_run(run_id, args.helper_image, sd, "/src:ro", ["DAC_READ_SEARCH"], "tar",
                                        ["-c", "-f", "-", "-C", "/src", "--numeric-owner", "."]), stdout=subprocess.PIPE)
                checker = EntryChecker()
                with tarfile.open(fileobj=src.p.stdout, mode="r|") as tin:
                    for m in tin:
                        name = checker.check(m)
                        if m.isdir():
                            if name:
                                listed.append({"path": f"deploy/secrets/{name}/", "owner": f"{m.uid}:{m.gid}", "mode": f"{m.mode:o}"})
                            continue
                        if not m.isreg():
                            raise OpsError(f"{sd}/{name} is not a regular file (links are not backed up)")
                        listed.append({"path": f"deploy/secrets/{name}", "owner": f"{m.uid}:{m.gid}", "mode": f"{m.mode:o}"})
                        m.name = f"deploy/secrets/{name}"
                        tf.addfile(m, tin.extractfile(m))
                if src.wait() != 0:
                    raise OpsError(f"reading {sd} failed: {src.error()}")
        enc.p.stdin.close()
    except BaseException:
        enc.kill()
        if src:
            src.kill()
        raise
    finally:
        rc = enc.wait()
        if src:
            src.wait()
    if rc != 0:
        raise OpsError(f"age failed: {enc.error()}")
    csha, cbytes = sha256_file(os.path.join(outdir, archive))
    return {"role": "config", "key": "config", "archive": archive, "plaintext_sha256": w.sha.hexdigest(), "plaintext_bytes": w.n,
            "ciphertext_sha256": csha, "ciphertext_bytes": cbytes, "files": listed}


def cmd_backup(args):
    os.umask(0o077)
    recips = read_recipients(args.recipients)
    agev = age_version(args.age)
    helper = image_id(args.helper_image)
    vols = project_volumes(args.project)
    wanted = dict(DEFAULT_VOLUMES)
    if args.no_media_volume:
        wanted.pop("minio-data")
    missing = [k for k in wanted if k not in vols]
    if missing:
        raise OpsError(f"compose project {args.project!r} has no volume(s) {', '.join(missing)} "
                       "(use --no-media-volume when media is in external S3, and back that up separately)")
    names = [vols[k] for k in wanted]
    before = check_stopped(names, "before backup")
    run_id = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%dT%H%M%SZ") + "-" + secrets.token_hex(4)
    if not os.path.isdir(args.out):
        raise OpsError(f"--out {args.out} must be an existing directory")
    outdir = make_private_dir(os.path.join(args.out, f"unbottle-backup-{run_id}"))
    created = []
    ok = False
    stop = install_signal_handlers()
    try:
        entries = []
        for key, role in wanted.items():
            log(f"backing up {role} volume {vols[key]}")
            created.append(f"{key}.tar.age")
            entries.append(stream_volume_backup(args, run_id, role, key, vols[key], outdir, args.recipients))
        if args.env_file or args.secrets_dir:
            log("backing up configuration (env file and secrets)")
            created.append("config.tar.age")
            entries.append(config_backup(args, run_id, outdir, args.recipients))
        after = check_stopped(names, "after backup")
        if [(c["name"], c["status"]) for c in before] != [(c["name"], c["status"]) for c in after]:
            raise OpsError("container states changed during the backup; discarding it")
        manifest = {
            "format": FORMAT, "id": run_id, "created_at": utcnow(), "tool_version": TOOL_VERSION,
            "compose_project": args.project, "consistency": "cold (all containers using the volumes stopped before and after)",
            "age": {"version": agev, "recipients": recips},
            "helper_image": {"ref": args.helper_image, "id": helper},
            "media": "volume" if not args.no_media_volume else "external (not included; back up the S3 bucket separately)",
            "containers": before, "archives": entries,
        }
        created.append("manifest.json")
        fd = open_new(outdir, "manifest.json")
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            json.dump(manifest, f, indent=2, sort_keys=True)
            f.write("\n")
            f.flush()
            os.fsync(f.fileno())
        if args.sign_key:
            check_private_file(args.sign_key, "signing key")
            created.append("manifest.json.sig")
            p = subprocess.run(["ssh-keygen", "-q", "-Y", "sign", "-f", args.sign_key, "-n", SIGN_NAMESPACE,
                                os.path.join(outdir, "manifest.json")], capture_output=True, text=True)
            if p.returncode != 0:
                raise OpsError(f"signing the manifest failed: {p.stderr.strip()[:300]}")
            os.chmod(os.path.join(outdir, "manifest.json.sig"), 0o600)
        for name in created:
            fd = os.open(os.path.join(outdir, name), os.O_RDONLY | os.O_NOFOLLOW)
            os.fsync(fd)
            os.close(fd)
        dfd = os.open(outdir, os.O_RDONLY | os.O_DIRECTORY)
        os.fsync(dfd)
        os.close(dfd)
        ok = True
    finally:
        restore_signal_handlers(stop)
        remove_ops_containers(run_id)
        if not ok:
            for name in created:
                try:
                    os.unlink(os.path.join(outdir, name))
                except FileNotFoundError:
                    pass
            try:
                os.rmdir(outdir)
            except OSError as e:
                log(f"could not remove incomplete backup directory {outdir}: {e}")
    print(json.dumps({"backup": outdir, "id": run_id, "signed": bool(args.sign_key),
                      "archives": [{k: e[k] for k in ("archive", "ciphertext_bytes", "plaintext_bytes")} for e in entries]}, indent=2))


# --- Verify and restore -------------------------------------------------------------------

def load_manifest(args):
    bdir = args.backup
    st = os.lstat(bdir)
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
        raise OpsError(f"{bdir} must be a backup directory (not a symlink)")
    mpath = os.path.join(bdir, "manifest.json")
    check_private_file(mpath, "manifest", must_be_private=False)
    sig = os.path.join(bdir, "manifest.json.sig")
    signed = False
    if args.allowed_signers:
        if not args.signer:
            raise OpsError("--allowed-signers needs --signer (the identity in the allowed signers file)")
        if not os.path.exists(sig):
            raise OpsError("the backup is not signed, but --allowed-signers was given")
        with open(mpath, "rb") as f:
            p = subprocess.run(["ssh-keygen", "-Y", "verify", "-f", args.allowed_signers, "-I", args.signer,
                                "-n", SIGN_NAMESPACE, "-s", sig], stdin=f, capture_output=True, text=True)
        if p.returncode != 0:
            raise OpsError(f"manifest signature verification failed: {p.stderr.strip()[:300] or p.stdout.strip()[:300]}")
        signed = True
    elif not args.allow_unsigned:
        raise OpsError("refusing an unauthenticated backup: pass --allowed-signers/--signer, or --allow-unsigned "
                       "if you trust where this backup came from (age encryption alone does not prove who made it)")
    with open(mpath, encoding="utf-8") as f:
        manifest = json.load(f)
    if manifest.get("format") != FORMAT:
        raise OpsError(f"unsupported backup format {manifest.get('format')!r}")
    for e in manifest["archives"]:
        if not re.fullmatch(r"[a-z0-9-]+\.tar\.age", e["archive"]):
            raise OpsError(f"bad archive name in manifest: {e['archive']!r}")
        path = os.path.join(bdir, e["archive"])
        check_private_file(path, "archive", must_be_private=False)
        sha, n = sha256_file(path)
        if n != e["ciphertext_bytes"] or sha != e["ciphertext_sha256"]:
            raise OpsError(f"{e['archive']} does not match the manifest (truncated or modified)")
    return manifest, signed


def decrypt(args, path):
    check_private_file(args.identity, "identity file")
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    p = Proc([args.age, "-d", "-i", args.identity], stdin=fd, stdout=subprocess.PIPE)
    os.close(fd)
    return p


def decrypt_failure(dec, entry, err):
    """After a failure while reading decrypted data, prefer age's own verdict: a wrong key or
    a modified/truncated archive surfaces first as a broken tar stream."""
    dec.kill()
    rc = dec.wait()
    if rc not in (0, -signal.SIGKILL) and dec.error():
        return OpsError(f"decrypting {entry['archive']} failed (wrong key, or the archive was modified or truncated): {dec.error()}")
    if isinstance(err, tarfile.TarError):
        return OpsError(f"{entry['archive']} is not a valid archive: {err}")
    return None


def probe_identity(args, bdir, entry):
    """Checks the identity opens an archive (age reads the header first) before anything is created."""
    dec = decrypt(args, os.path.join(bdir, entry["archive"]))
    first = dec.p.stdout.read(1)
    dec.kill()
    rc = dec.wait()
    if not first and rc != 0:
        raise OpsError(f"cannot decrypt {entry['archive']} with {args.identity} (wrong key?): {dec.error()}")


def finish_decrypt(dec, reader, entry):
    reader.drain()
    if dec.wait() != 0:
        raise OpsError(f"decrypting {entry['archive']} failed (wrong key, or the archive was modified or truncated): {dec.error()}")
    if reader.n != entry["plaintext_bytes"] or reader.sha.hexdigest() != entry["plaintext_sha256"]:
        raise OpsError(f"{entry['archive']} decrypted to different content than the manifest records")


def verify_archive(args, bdir, entry):
    dec = decrypt(args, os.path.join(bdir, entry["archive"]))
    checker = EntryChecker()
    try:
        reader = HashingReader(dec.p.stdout)
        with tarfile.open(fileobj=reader, mode="r|") as tf:
            for m in tf:
                checker.check(m)
        finish_decrypt(dec, reader, entry)
    except BaseException as e:
        raise (decrypt_failure(dec, entry, e) or e) from e
    return checker.summary()


def cmd_verify(args):
    manifest, signed = load_manifest(args)
    result = {"backup": args.backup, "id": manifest["id"], "signature_verified": signed, "ciphertext_verified": True}
    if args.identity:
        result["archives"] = {e["archive"]: verify_archive(args, args.backup, e) for e in manifest["archives"]}
        result["decryption_verified"] = True
    print(json.dumps(result, indent=2))


def restore_volume(args, restore_id, bdir, entry, volume):
    dec = decrypt(args, os.path.join(bdir, entry["archive"]))
    ext = Proc(isolated_run(restore_id, args.helper_image, volume, "/dst", ["CHOWN", "FOWNER", "DAC_OVERRIDE"], "tar",
                            ["-x", "-f", "-", "-C", "/dst", "--numeric-owner"], interactive=True),
               stdin=subprocess.PIPE, stdout=subprocess.DEVNULL)
    checker = EntryChecker()
    try:
        reader = HashingReader(dec.p.stdout)
        with tarfile.open(fileobj=reader, mode="r|") as tin, \
                tarfile.open(fileobj=ext.p.stdin, mode="w|", format=tarfile.GNU_FORMAT) as tout:
            for m in tin:
                checker.check(m)
                if m.isreg():
                    tout.addfile(m, tin.extractfile(m))
                else:
                    tout.addfile(m)
        ext.p.stdin.close()
        finish_decrypt(dec, reader, entry)
        if ext.wait() != 0:
            raise OpsError(f"extracting into {volume} failed: {ext.error()}")
    except BaseException as e:
        ext.kill()
        ext.wait()
        raise (decrypt_failure(dec, entry, e) or e) from e
    return checker.summary()


def restore_config(args, bdir, entry, out):
    """Writes configuration into the private directory already owned by this restore."""
    dec = decrypt(args, os.path.join(bdir, entry["archive"]))
    written = []
    try:
        reader = HashingReader(dec.p.stdout)
        with tarfile.open(fileobj=reader, mode="r|") as tf:
            for m in tf:
                name = EntryChecker.norm(m.name)
                if m.isdir() and name.startswith("deploy/secrets"):
                    continue
                if not m.isreg() or not name:
                    raise UnsafeArchive(f"unexpected entry in the configuration archive: {m.name!r}")
                parts = name.split("/")
                d = out
                for p in parts[:-1]:
                    d = os.path.join(d, p)
                    if not os.path.isdir(d):
                        make_private_dir(d)
                fd = open_new(d, parts[-1])
                with os.fdopen(fd, "wb") as f:
                    shutil.copyfileobj(tf.extractfile(m), f)
                written.append(name)
        finish_decrypt(dec, reader, entry)
    except BaseException as e:
        raise (decrypt_failure(dec, entry, e) or e) from e
    return written


def install_signal_handlers():
    def interrupt(signum, frame):
        raise KeyboardInterrupt(f"signal {signum}")
    old = signal.signal(signal.SIGTERM, interrupt)
    return old


def restore_signal_handlers(old):
    signal.signal(signal.SIGTERM, old)


def cmd_restore(args):
    os.umask(0o077)
    if not re.fullmatch(r"[a-z0-9][a-z0-9_-]*", args.target_project):
        raise OpsError("--target-project must be a compose project name (lowercase letters, digits, - and _)")
    if args.config_out and os.path.lexists(args.config_out):
        raise OpsError(f"--config-out {args.config_out} already exists; restores never overwrite")
    manifest, signed = load_manifest(args)
    image_id(args.helper_image)
    for e in manifest["archives"]:
        probe_identity(args, args.backup, e)
    extra = dict(kv.split("=", 1) for kv in args.label)
    restore_id = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%dT%H%M%SZ") + "-" + secrets.token_hex(4)
    volumes = {e["key"]: f"{args.target_project}_{e['key']}" for e in manifest["archives"] if e["role"] != "config"}
    existing = [v for v in volumes.values() if volume_labels(v) is not None]
    if existing:
        raise OpsError(f"target volume(s) already exist: {', '.join(existing)}. Restores only create new volumes; "
                       "choose another --target-project")
    report = {"restore_id": restore_id, "backup_id": manifest["id"], "backup_created_at": manifest["created_at"],
              "signature_verified": signed, "target_project": args.target_project, "volumes": {}, "started_at": utcnow()}
    ours, ok, config_identity = [], False, None
    old = install_signal_handlers()
    try:
        for key, vol in volumes.items():
            labels = {"com.docker.compose.project": args.target_project, "com.docker.compose.volume": key,
                      RESTORE_LABEL: restore_id, "io.unbottle.restore.backup-id": manifest["id"], **extra}
            cmd = ["volume", "create"]
            for k, v in labels.items():
                cmd += ["--label", f"{k}={v}"]
            docker(*cmd, vol)
            # `docker volume create` succeeds for an existing name; only volumes carrying
            # this restore's ID are ours (and only ours are ever removed).
            if (volume_labels(vol) or {}).get(RESTORE_LABEL) != restore_id:
                raise OpsError(f"volume {vol} appeared concurrently and is not ours; stopping without touching it")
            ours.append(vol)
            empty = docker("run", "--rm", "--log-driver", "none", "--network", "none", "--read-only", "--cap-drop", "ALL",
                           "--label", f"{OPS_LABEL}={restore_id}", "-v", f"{vol}:/dst:ro", "--entrypoint", "ls",
                           args.helper_image, "-A", "/dst").stdout.strip()
            if empty:
                raise OpsError(f"new volume {vol} is not empty")
        for e in manifest["archives"]:
            if e["role"] == "config":
                continue
            log(f"restoring {e['archive']} into new volume {volumes[e['key']]}")
            report["volumes"][volumes[e["key"]]] = {"role": e["role"], "contents": restore_volume(args, restore_id, args.backup, e, volumes[e["key"]])}
            if e.get("database"):
                report["volumes"][volumes[e["key"]]]["database"] = e["database"]
        cfg = next((e for e in manifest["archives"] if e["role"] == "config"), None)
        if cfg and args.config_out:
            out = make_private_dir(args.config_out)
            st = os.lstat(out)
            config_identity = (st.st_dev, st.st_ino)
            report["config_files"] = restore_config(args, args.backup, cfg, out)
            report["config_out"] = args.config_out
            report["config_original_permissions"] = cfg.get("files")
            report["config_note"] = ("files were written owner-only for the operator; before mounting deploy/secrets, restore the "
                                     "recorded ownership and modes (e.g. sudo chown -R 10001:10001 deploy/secrets; chmod 700 dir, 400 files)")
        elif cfg:
            verify_archive(args, args.backup, cfg)
            report["config_files"] = "verified, not written (pass --config-out to write them)"
        ok = True
    finally:
        restore_signal_handlers(old)
        remove_ops_containers(restore_id)
        if not ok:
            left = remove_own_volumes(ours, restore_id)
            if left:
                log(f"restore failed; COULD NOT REMOVE {', '.join(left)} (labelled {RESTORE_LABEL}={restore_id}); remove them by hand")
            else:
                log(f"restore failed; removed the volumes it had created: {', '.join(ours) or 'none'}")
            if config_identity is not None:
                remove_config_out(args.config_out, config_identity)
    report["finished_at"] = utcnow()
    report["next_steps"] = ["Keep the restored copy isolated and stopped; run unbottle-server prepare-recovery --confirm-restored-copy against its database before startup.",
                            "Review native grants for policy changes since the backup; provider revocations are freshly checked after recovery preparation.",
                            "Bring the project up with the restored volumes, e.g. docker compose -p "
                            f"{args.target_project} -f deploy/compose.yml --env-file <restored .env> up -d",
                            "Before reopening access: check /readyz, sign in, and let identity and access rechecks run (docs/recovery-operations.md)."]
    out = json.dumps(report, indent=2)
    if args.report:
        fd = os.open(args.report, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        with os.fdopen(fd, "w") as f:
            f.write(out + "\n")
    print(out)


def remove_own_volumes(vols, restore_id):
    """Removes volumes carrying this restore's label, waiting for killed extractors to go."""
    left = list(vols)
    for _ in range(40):
        remove_ops_containers(restore_id)
        for vol in list(left):
            labels = volume_labels(vol)
            if labels is None or labels.get(RESTORE_LABEL) != restore_id:
                left.remove(vol)
            elif docker("volume", "rm", vol, check=False).returncode == 0:
                left.remove(vol)
        if not left:
            return []
        time.sleep(0.5)
    return left


def remove_config_out(path, expected_identity):
    """Removes a partially written --config-out directory (created by this run)."""
    try:
        st = os.lstat(path)
    except FileNotFoundError:
        return
    if not stat.S_ISDIR(st.st_mode) or (st.st_dev, st.st_ino) != expected_identity:
        log("restore config destination was replaced; leaving it untouched")
        return
    shutil.rmtree(path)


# --- Preflight --------------------------------------------------------------------------------

def parse_env(path):
    vals = {}
    with open(path, encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            k, v = line.split("=", 1)
            vals[k.strip()] = v.strip().strip('"').strip("'")
    return vals


def storage_encryption(path):
    """'encrypted' if the block device behind path sits on dm-crypt, else 'not encrypted' or
    'unknown'. Read-only inspection with findmnt/lsblk; nothing is changed."""
    p = subprocess.run(["findmnt", "-n", "-o", "SOURCE,FSTYPE", "-T", path], capture_output=True, text=True)
    if p.returncode != 0 or not p.stdout.strip():
        return "unknown", f"findmnt could not resolve {path}"
    source, fstype = p.stdout.split()[:2]
    dev = source.split("[", 1)[0]
    if not dev.startswith("/dev/"):
        return "unknown", f"{path} is on {source} ({fstype}); check its backing storage manually"
    q = subprocess.run(["lsblk", "-s", "-n", "-o", "NAME,TYPE", dev], capture_output=True, text=True)
    if q.returncode != 0:
        return "unknown", f"lsblk could not inspect {dev}"
    types = [line.split()[-1] for line in q.stdout.splitlines() if line.split()]
    if "crypt" in types:
        return "encrypted", f"{path} is on {dev} ({fstype}) backed by dm-crypt"
    return "not encrypted", f"{path} is on {dev} ({fstype}); no dm-crypt layer found ({' > '.join(types)})"


def is_loopback_bind(ip):
    return ip in ("127.0.0.1", "::1", "localhost") or ip.startswith("127.")


def cmd_preflight(args):
    checks = []

    def add(name, status, detail):
        checks.append({"check": name, "status": status, "detail": detail})

    try:
        v = docker("version", "--format", "{{.Server.Version}}").stdout.strip()
        add("docker", "ok", f"Docker Engine {v}")
    except (OpsError, FileNotFoundError) as e:
        add("docker", "fail", str(e))
        return finish_preflight(args, checks)
    root = docker("info", "--format", "{{.DockerRootDir}}").stdout.strip()
    if os.environ.get("DOCKER_HOST", "").startswith(("tcp://", "ssh://")):
        add("storage encryption", "warn", "DOCKER_HOST is remote; check the remote host's disk encryption manually")
    else:
        state, detail = storage_encryption(root)
        status = {"encrypted": "ok", "unknown": "warn"}.get(state, "warn" if args.accept_unencrypted_storage else "fail")
        add("storage encryption (Docker volumes)", status, detail + (" — accepted with --accept-unencrypted-storage" if status == "warn" and state == "not encrypted" else ""))
    if args.backup_dir:
        try:
            st = os.lstat(args.backup_dir)
        except OSError as e:
            add("backup directory", "fail", f"{args.backup_dir}: {e}")
        else:
            state, detail = storage_encryption(args.backup_dir)
            add("storage encryption (backup directory)", "ok" if state == "encrypted" else "warn",
                detail + ("" if state == "encrypted" else "; backups are age-encrypted, but keep restored/plaintext work off this disk"))
            add("backup directory", "ok" if stat.S_ISDIR(st.st_mode) and not st.st_mode & 0o077 else "fail",
                f"mode {stat.S_IMODE(st.st_mode):o} (want 700, a real directory)")
            if stat.S_ISDIR(st.st_mode):
                free = shutil.disk_usage(args.backup_dir).free
                free_gib = free / (1 << 30)
                space_status = "fail" if free < (1 << 30) else ("warn" if free < 5 * (1 << 30) else "ok")
                add("backup space", space_status, f"{free_gib:.1f} GiB free in {args.backup_dir}")

    vols = project_volumes(args.project)
    for key in DEFAULT_VOLUMES:
        if key in vols:
            add(f"volume {key}", "ok", vols[key])
        else:
            add(f"volume {key}", "warn" if key == "minio-data" else "fail", f"not found in compose project {args.project!r}")
    ids = docker("ps", "-a", "-q", "--no-trunc", "--filter", f"label=com.docker.compose.project={args.project}").stdout.split()
    for c in inspect_containers(ids):
        name = c["name"].lstrip("/")
        published = [(b.get("HostIp") or "0.0.0.0", b.get("HostPort")) for bs in (c["ports"] or {}).values() for b in (bs or [])]
        if c["service"] == "minio":
            add("MinIO not published", "fail" if published else "ok",
                f"{name} publishes {published}" if published else f"{name} has no host port bindings")
        elif published:
            open_ = [f"{ip}:{port}" for ip, port in published if not is_loopback_bind(ip)]
            add(f"{c['service']} ports", "fail" if open_ and c["service"] == "unbottle" else ("warn" if open_ else "ok"),
                f"{name} publishes {', '.join(f'{ip}:{p}' for ip, p in published)}" + (" (not loopback: put the TLS proxy in front instead)" if open_ else ""))
        if c["status"] == "running" and c["health"] is not None:
            add(f"{c['service']} health", "ok" if c["health"] == "healthy" else "warn", f"{name}: {c['health']}")

    if args.env_file:
        try:
            st = check_private_file(args.env_file, "env file")
            add("env file permissions", "ok", f"mode {stat.S_IMODE(st.st_mode):o}")
        except OpsError as e:
            add("env file permissions", "fail", str(e))
        envv = parse_env(args.env_file) if os.path.isfile(args.env_file) else {}
        url = envv.get("UNBOTTLE_PUBLIC_URL") or ""
        add("public URL", "ok" if url.startswith("https://") else "fail", "https" if url.startswith("https://") else f"not https: {url or 'unset'}")
        sec = envv.get("UNBOTTLE_SECRET") or ""
        sec_file = envv.get("UNBOTTLE_SECRET_FILE") or ""
        add("UNBOTTLE_SECRET", "ok" if len(sec) >= 32 or sec_file else "fail",
            "configured via _FILE" if sec_file else ("set (32+ characters; keep it with the encrypted backups)" if len(sec) >= 32 else "missing or shorter than 32 characters"))
        mode = envv.get("UNBOTTLE_AUTH_MODE") or "workos"
        workos = [k for k in ("UNBOTTLE_WORKOS_CLIENT_ID", "UNBOTTLE_WORKOS_TENANTS") if not envv.get(k)]
        if not (envv.get("UNBOTTLE_WORKOS_API_KEY") or envv.get("UNBOTTLE_WORKOS_API_KEY_FILE")):
            workos.append("UNBOTTLE_WORKOS_API_KEY(_FILE)")
        if mode == "workos":
            add("WorkOS configuration", "ok" if not workos else "fail",
                "complete" if not workos else f"missing {', '.join(workos)}: the server refuses to start (live WorkOS setup is an external gate)")
            if not (envv.get("UNBOTTLE_WORKOS_WEBHOOK_SECRET") or envv.get("UNBOTTLE_WORKOS_WEBHOOK_SECRET_FILE")):
                add("WorkOS webhooks", "warn", "UNBOTTLE_WORKOS_WEBHOOK_SECRET(_FILE) is unset: revocations rely on polling interval")
            if (envv.get("UNBOTTLE_WORKOS_ALLOW_IMPERSONATION") or "").lower() in ("1", "true", "on"):
                add("WorkOS impersonation", "warn", "UNBOTTLE_WORKOS_ALLOW_IMPERSONATION is enabled; leave unset in production")
        else:
            add("sign-in mode", "warn", f"UNBOTTLE_AUTH_MODE={mode}: not the secure hosted mode")
        if envv.get("UNBOTTLE_SETUP_TOKEN"):
            add("setup token", "warn", "UNBOTTLE_SETUP_TOKEN is still set; remove it once setup is complete")
        bind = envv.get("UNBOTTLE_HTTP_BIND") or "127.0.0.1:7420"
        add("Unbottle bind", "ok" if is_loopback_bind(bind.rsplit(":", 1)[0].strip("[]")) else "fail", bind)
        ep = envv.get("UNBOTTLE_S3_ENDPOINT") or "minio:9000"
        if not (envv.get("UNBOTTLE_S3_SECRET_KEY") or envv.get("UNBOTTLE_S3_SECRET_KEY_FILE")) and not envv.get("UNBOTTLE_STORAGE_DIR"):
            add("media storage secret", "fail", "UNBOTTLE_S3_SECRET_KEY(_FILE) is unset while S3 endpoint is configured")
        if ep.split(":")[0] == "minio":
            add("media storage", "ok", "bundled MinIO: media is in the minio-data volume and included in full backups")
        elif ep:
            add("media storage", "warn" if envv.get("UNBOTTLE_S3_SSL") == "true" else "fail",
                f"external S3 ({'TLS' if envv.get('UNBOTTLE_S3_SSL') == 'true' else 'NO TLS'}): not in volume backups; enable bucket versioning, "
                "server-side encryption and its own backups (use backup --no-media-volume)")
        lite = envv.get("LITESTREAM_ENDPOINT") or "http://minio:9000"
        add("Litestream replica", "warn" if "minio:9000" in lite else "ok",
            "replicates into the bundled MinIO on the same host: not disaster recovery; point it off-host with encryption at rest"
            if "minio:9000" in lite else f"off-host endpoint configured; ensure the bucket is encrypted at rest (Litestream 0.5 has no client-side encryption)")
    if args.secrets_dir:
        try:
            st = os.lstat(args.secrets_dir)
        except OSError as e:
            add("secrets directory (host)", "fail", f"{args.secrets_dir}: {e}")
        else:
            add("secrets directory (host)", "ok" if stat.S_ISDIR(st.st_mode) and host_protected(args.secrets_dir) else "fail",
                "other host users cannot reach it" if host_protected(args.secrets_dir) else "reachable by other host users: chmod 700 it or deploy/")
            unreadable = [] if container_readable(st, 0o5) else [args.secrets_dir + "/"]
            try:
                names = sorted(os.listdir(args.secrets_dir))
            except PermissionError:
                names = []  # owned by 10001 and private, as recommended; the operator can't list it
            for n in names:
                fst = os.lstat(os.path.join(args.secrets_dir, n))
                if n != ".gitignore" and stat.S_ISREG(fst.st_mode) and not container_readable(fst, 0o4):
                    unreadable.append(n)
            add("secrets directory (container)", "ok" if not unreadable else "warn",
                "readable by the container user 10001" if not unreadable else
                f"uid 10001 cannot read {', '.join(unreadable)}: *_FILE settings pointing there will fail at start-up. "
                "Recommended: sudo chown -R 10001:10001 the directory, mode 0700, files 0400 (deploy/ itself stays private to the operator)")
    if args.recipients:
        try:
            r = read_recipients(args.recipients)
            add("backup recipients", "ok", f"{len(r)} public recipient(s)")
        except OpsError as e:
            add("backup recipients", "fail", str(e))
    try:
        add("age", "ok", age_version(args.age))
    except (OpsError, FileNotFoundError):
        add("age", "fail", f"{args.age} not found (install age v1.3.2)")
    return finish_preflight(args, checks)


def finish_preflight(args, checks):
    failed = [c for c in checks if c["status"] == "fail"]
    result = {"project": args.project, "at": utcnow(), "ok": not failed, "checks": checks}
    if args.json:
        print(json.dumps(result, indent=2))
    else:
        for c in checks:
            print(f"[{c['status'].upper():4}] {c['check']}: {c['detail']}")
        print("preflight " + ("passed" if not failed else f"FAILED ({len(failed)} check(s))"))
    return 0 if not failed else 1


# --- CLI --------------------------------------------------------------------------------------

def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--age", default=os.environ.get("UNBOTTLE_AGE", "age"), help="age binary (default: age on PATH, or $UNBOTTLE_AGE)")
    ap.add_argument("--helper-image", default=os.environ.get("UNBOTTLE_OPS_HELPER_IMAGE", DEFAULT_HELPER),
                    help=f"image providing tar for the isolated volume readers/writers (default {DEFAULT_HELPER})")
    sub = ap.add_subparsers(dest="cmd", required=True)

    p = sub.add_parser("preflight", help="check a deployment's readiness (read-only)")
    p.add_argument("--project", default="unbottle")
    p.add_argument("--env-file")
    p.add_argument("--secrets-dir")
    p.add_argument("--recipients")
    p.add_argument("--backup-dir")
    p.add_argument("--accept-unencrypted-storage", action="store_true", help="downgrade unencrypted volume storage from fail to warn")
    p.add_argument("--json", action="store_true")

    p = sub.add_parser("backup", help="encrypted cold backup of the data and media volumes (containers must be stopped)")
    p.add_argument("--project", default="unbottle")
    p.add_argument("--recipients", required=True, help="file of age public recipients")
    p.add_argument("--out", required=True, help="existing directory; a new private subdirectory is created in it")
    p.add_argument("--env-file", help="also encrypt this env file (it holds UNBOTTLE_SECRET)")
    p.add_argument("--secrets-dir", help="also encrypt this secrets directory (e.g. deploy/secrets)")
    p.add_argument("--sign-key", help="ssh private key that signs the manifest (ssh-keygen -Y sign)")
    p.add_argument("--no-media-volume", action="store_true", help="media lives in external S3: back up only the data volume")

    for name, helptext in (("verify", "check a backup's signature, hashes and (with --identity) decryption"),
                           ("restore", "restore a backup into new volumes of a new compose project")):
        p = sub.add_parser(name, help=helptext)
        p.add_argument("--backup", required=True)
        p.add_argument("--identity", required=(name == "restore"), help="age identity file (private key; keep it off the backup host)")
        p.add_argument("--allowed-signers", help="ssh allowed-signers file to verify the manifest signature")
        p.add_argument("--signer", help="signer identity in the allowed-signers file")
        p.add_argument("--allow-unsigned", action="store_true", help="accept a backup without a verified signature")
        if name == "restore":
            p.add_argument("--target-project", required=True, help="new compose project name; volumes <name>_unbottle-data etc. must not exist")
            p.add_argument("--config-out", help="new directory to write the backed-up env file and secrets into")
            p.add_argument("--label", action="append", default=[], help="extra label for the created volumes (key=value)")
            p.add_argument("--report", help="also write the JSON report to this new file")

    args = ap.parse_args(argv)
    try:
        if args.cmd == "preflight":
            return cmd_preflight(args)
        {"backup": cmd_backup, "verify": cmd_verify, "restore": cmd_restore}[args.cmd](args)
        return 0
    except (OpsError, tarfile.TarError) as e:
        log(f"error: {e}")
        return 1
    except KeyboardInterrupt:
        log("interrupted; cleaned up what this run created")
        return 130


if __name__ == "__main__":
    sys.exit(main())
