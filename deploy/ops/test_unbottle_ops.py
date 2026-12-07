"""Safety tests for unbottle_ops.py against real Docker volumes and the age CLI.

    UNBOTTLE_AGE=/path/to/age TMPDIR=<disk-backed dir> python3 -m unittest -v deploy/ops/test_unbottle_ops.py

Set UNBOTTLE_OPS_TESTS_REQUIRED=1 (as CI should) to fail instead of skip when tools are missing.

Every Docker object created here carries the label io.unbottle.ops-test=<run> and is removed
at the end. Needs Docker, age/age-keygen v1.3.x, ssh-keygen and the alpine:3.24 image.
"""

import argparse
import contextlib
import hashlib
import io
import json
import os
import secrets
import shutil
import sqlite3
import stat
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import unbottle_ops as ops  # noqa: E402

AGE = os.environ.get("UNBOTTLE_AGE", shutil.which("age") or "age")
AGE_KEYGEN = os.path.join(os.path.dirname(AGE), "age-keygen") if os.path.isabs(AGE) else "age-keygen"
HELPER = os.environ.get("UNBOTTLE_OPS_HELPER_IMAGE", ops.DEFAULT_HELPER)
RUN = secrets.token_hex(4)
TEST_LABEL = f"io.unbottle.ops-test={RUN}"


def have_tools():
    try:
        subprocess.run(["docker", "version"], capture_output=True, check=True)
        subprocess.run([AGE, "--version"], capture_output=True, check=True)
        subprocess.run(["docker", "image", "inspect", HELPER], capture_output=True, check=True)
        return True
    except (OSError, subprocess.CalledProcessError):
        return False


def sh(*cmd, check=True, **kw):
    return subprocess.run(cmd, capture_output=True, text=True, check=check, **kw)


def read(path, mode="r"):
    with open(path, mode) as f:
        return f.read()


def load(path):
    with open(path) as f:
        return json.load(f)


def save(path, obj):
    with open(path, "w") as f:
        json.dump(obj, f)


def vol_exists(name):
    return sh("docker", "volume", "inspect", name, check=False).returncode == 0


def in_volume(volume, script, stdin=None, ro=False):
    """Runs a root shell script in a throwaway container with the volume at /v (test setup only)."""
    return subprocess.run(["docker", "run", "--rm", "-i", "--network", "none", "--label", TEST_LABEL,
                           "-v", f"{volume}:/v" + (":ro" if ro else ""), HELPER, "sh", "-c", script],
                          input=stdin, capture_output=True, check=True)


# CI sets UNBOTTLE_OPS_TESTS_REQUIRED=1 so missing tools fail the run instead of skipping it.
if os.environ.get("UNBOTTLE_OPS_TESTS_REQUIRED") == "1" and not have_tools():
    raise RuntimeError(f"UNBOTTLE_OPS_TESTS_REQUIRED=1 but docker, {AGE} or {HELPER} is unavailable")


@unittest.skipUnless(have_tools(), "needs docker, age and the helper image")
class OpsSafety(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        os.umask(0o077)
        cls.addClassCleanup(cls.cleanup)
        cls.tmp = tempfile.mkdtemp(prefix=f"unbottle-ops-test-{RUN}-")
        cls.identity = os.path.join(cls.tmp, "identity.txt")
        sh(AGE_KEYGEN, "-o", cls.identity)
        cls.recipients = os.path.join(cls.tmp, "recipients.txt")
        with open(cls.recipients, "w") as f:
            f.write(sh(AGE_KEYGEN, "-y", cls.identity).stdout)
        cls.other_identity = os.path.join(cls.tmp, "other-identity.txt")
        sh(AGE_KEYGEN, "-o", cls.other_identity)
        cls.sign_key = os.path.join(cls.tmp, "signing_ed25519")
        sh("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "ops-test", "-f", cls.sign_key)
        cls.allowed = os.path.join(cls.tmp, "allowed_signers")
        with open(cls.allowed, "w") as f, open(cls.sign_key + ".pub") as pub:
            f.write("backup@test " + pub.read())
        cls.backups = os.path.join(cls.tmp, "backups")
        os.mkdir(cls.backups, 0o700)
        cls.project = f"uboptest{RUN}"
        cls.data_vol, cls.media_vol = f"{cls.project}_unbottle-data", f"{cls.project}_minio-data"
        for key, vol in (("unbottle-data", cls.data_vol), ("minio-data", cls.media_vol)):
            sh("docker", "volume", "create", "--label", TEST_LABEL, "--label", f"com.docker.compose.project={cls.project}",
               "--label", f"com.docker.compose.volume={key}", vol)
        dbfile = os.path.join(cls.tmp, "seed.db")
        con = sqlite3.connect(dbfile)
        con.execute("CREATE TABLE comments(body TEXT)")
        con.execute("INSERT INTO comments VALUES ('synthetic-marker-7f3a review comment')")
        con.execute("PRAGMA user_version = 11")
        con.commit()
        con.close()
        with open(dbfile, "rb") as f:
            cls.db_bytes = f.read()
        in_volume(cls.data_vol, "cat > /v/unbottle.db && mkdir -p /v/mirrors/project.git/objects /v/work && "
                  "echo 'ref: refs/heads/main' > /v/mirrors/project.git/HEAD && echo blob-marker-7f3a > /v/mirrors/project.git/objects/pack && "
                  "ln -s project.git /v/mirrors/alias && ln /v/mirrors/project.git/HEAD /v/mirrors/project.git/HEAD.hard && "
                  "chown -R 10001:10001 /v && chmod 700 /v /v/mirrors && chmod 600 /v/unbottle.db && chmod 4755 /v/work",
                  stdin=cls.db_bytes)
        in_volume(cls.media_vol, "mkdir -p /v/.minio.sys /v/unbottle/media/1 && echo '{\"format\":\"xl-single\"}' > /v/.minio.sys/format.json && "
                  "head -c 300000 /dev/urandom > /v/unbottle/media/1/xl.meta && chmod 640 /v/unbottle/media/1/xl.meta")
        cls.media_sha = in_volume(cls.media_vol, "sha256sum /v/unbottle/media/1/xl.meta", ro=True).stdout.split()[0].decode()
        # A stopped container that uses the volumes, like a compose project after `stop`.
        cls.stopped = sh("docker", "create", "--label", TEST_LABEL, "-v", f"{cls.data_vol}:/data", "-v", f"{cls.media_vol}:/media",
                         HELPER, "true").stdout.strip()
        cls.env_file = os.path.join(cls.tmp, "env")
        with open(cls.env_file, "w") as f:
            f.write("UNBOTTLE_SECRET=synthetic-secret-value-0123456789abcdef\n")
        cls.secrets_dir = os.path.join(cls.tmp, "secrets")
        os.mkdir(cls.secrets_dir, 0o700)
        with open(os.path.join(cls.secrets_dir, "github-app.pem"), "w") as f:
            f.write("synthetic-pem-marker\n")
        # The recommended production layout: deploy/secrets owned by the service user.
        cls.svc_secrets = os.path.join(cls.tmp, "svc-secrets")
        os.mkdir(cls.svc_secrets, 0o700)
        with open(os.path.join(cls.svc_secrets, "workos-api-key"), "w") as f:
            f.write("synthetic-service-owned-key\n")
        sh("docker", "run", "--rm", "--network", "none", "--label", TEST_LABEL, "-v", f"{cls.svc_secrets}:/s", HELPER,
           "sh", "-c", "chown -R 10001:10001 /s && chmod 700 /s && chmod 400 /s/*")
        cls.good = cls.backup()

    @classmethod
    def cleanup(cls):
        if hasattr(cls, "svc_secrets") and os.path.isdir(cls.svc_secrets):
            sh("docker", "run", "--rm", "--network", "none", "-v", f"{cls.svc_secrets}:/s", HELPER,
               "chown", "-R", f"{os.getuid()}:{os.getgid()}", "/s", check=False)
            os.chmod(cls.svc_secrets, 0o700)
        ids = sh("docker", "ps", "-aq", "--filter", f"label={TEST_LABEL}").stdout.split()
        if ids:
            sh("docker", "rm", "-f", *ids, check=False)
        for v in sh("docker", "volume", "ls", "-q", "--filter", f"label={TEST_LABEL}").stdout.split():
            sh("docker", "volume", "rm", "-f", v, check=False)
        for v in sh("docker", "volume", "ls", "-q", "--filter", f"label=io.unbottle.test-run={RUN}").stdout.split():
            sh("docker", "volume", "rm", "-f", v, check=False)
        if hasattr(cls, "tmp"):
            shutil.rmtree(cls.tmp)

    # --- helpers ---

    @classmethod
    def cli(cls, *args, check=True):
        p = subprocess.run([sys.executable, "-I", os.path.join(HERE, "unbottle_ops.py"), "--age", AGE, "--helper-image", HELPER, *args],
                           capture_output=True, text=True)
        if check and p.returncode != 0:
            raise AssertionError(f"unbottle_ops {args[0]} failed: {p.stderr}")
        return p

    @classmethod
    def backup(cls, *extra):
        p = cls.cli("backup", "--project", cls.project, "--recipients", cls.recipients, "--out", cls.backups,
                    "--env-file", cls.env_file, "--secrets-dir", cls.secrets_dir, "--sign-key", cls.sign_key, *extra)
        return json.loads(p.stdout)["backup"]

    def restore(self, backup, target, *extra, identity=None, signed=True):
        args = ["restore", "--backup", backup, "--identity", identity or self.identity, "--target-project", target,
                "--label", f"io.unbottle.test-run={RUN}"]
        args += ["--allowed-signers", self.allowed, "--signer", "backup@test"] if signed else ["--allow-unsigned"]
        return self.cli(*args, *extra, check=False)

    def target(self):
        return f"uboptestr{secrets.token_hex(3)}"

    def assert_no_target_volumes(self, target):
        self.assertFalse(vol_exists(f"{target}_unbottle-data"))
        self.assertFalse(vol_exists(f"{target}_minio-data"))

    def copy_backup(self):
        dst = os.path.join(self.tmp, "copy-" + secrets.token_hex(3))
        shutil.copytree(self.good, dst)
        return dst

    def rewrite_manifest(self, bdir, sign=True):
        with open(os.path.join(bdir, "manifest.json")) as f:
            m = json.load(f)
        for e in m["archives"]:
            e["ciphertext_sha256"], e["ciphertext_bytes"] = ops.sha256_file(os.path.join(bdir, e["archive"]))
        os.unlink(os.path.join(bdir, "manifest.json"))
        save(os.path.join(bdir, "manifest.json"), m)
        sig = os.path.join(bdir, "manifest.json.sig")
        if os.path.exists(sig):
            os.unlink(sig)
        if sign:
            sh("ssh-keygen", "-q", "-Y", "sign", "-f", self.sign_key, "-n", ops.SIGN_NAMESPACE, os.path.join(bdir, "manifest.json"))
        return m

    # --- tests ---

    def test_backup_layout_permissions_and_no_plaintext(self):
        self.assertEqual(stat.S_IMODE(os.lstat(self.good).st_mode), 0o700)
        names = sorted(os.listdir(self.good))
        self.assertEqual(names, ["config.tar.age", "manifest.json", "manifest.json.sig", "minio-data.tar.age", "unbottle-data.tar.age"])
        secret_material = [read(self.identity).split("AGE-SECRET-KEY-")[1].strip().encode(), b"synthetic-marker-7f3a",
                           b"blob-marker-7f3a", b"synthetic-secret-value", b"synthetic-pem-marker", b"SQLite format 3"]
        for n in names:
            path = os.path.join(self.good, n)
            self.assertEqual(stat.S_IMODE(os.lstat(path).st_mode), 0o600, n)
            data = read(path, "rb")
            for s in secret_material:
                self.assertNotIn(s, data, f"{n} contains plaintext or the private key")
        m = load(os.path.join(self.good, "manifest.json"))
        data = next(e for e in m["archives"] if e["role"] == "data")
        self.assertEqual(data["database"]["user_version"], 11)
        self.assertIn("10001:10001", data["contents"]["owners"])
        self.assertEqual(m["containers"][0]["status"], "created")
        self.assertNotIn("Env", json.dumps(m))

    def test_roundtrip_restores_contents_owners_and_modes(self):
        target = self.target()
        report_path = os.path.join(self.tmp, f"report-{target}.json")
        cfg = os.path.join(self.tmp, f"cfg-{target}")
        p = self.restore(self.good, target, "--config-out", cfg, "--report", report_path)
        self.assertEqual(p.returncode, 0, p.stderr)
        report = load(report_path)
        self.assertTrue(report["signature_verified"])
        dv = f"{target}_unbottle-data"
        labels = ops.volume_labels(dv)
        self.assertEqual(labels["com.docker.compose.project"], target)
        self.assertEqual(labels[ops.RESTORE_LABEL], report["restore_id"])
        listing = in_volume(dv, "cd /v && stat -c '%n %u:%g %a %F' . unbottle.db mirrors mirrors/alias work mirrors/project.git/HEAD.hard && "
                            "readlink mirrors/alias && cat mirrors/project.git/objects/pack && "
                            "stat -c %i mirrors/project.git/HEAD mirrors/project.git/HEAD.hard", ro=True).stdout.decode().split("\n")
        self.assertIn(". 10001:10001 700 directory", listing)
        self.assertIn("unbottle.db 10001:10001 600 regular file", listing)
        self.assertIn("mirrors 10001:10001 700 directory", listing)
        self.assertIn("work 10001:10001 755 directory", listing)  # setuid bit stripped
        self.assertIn("project.git", listing)
        self.assertIn("blob-marker-7f3a", listing)
        self.assertEqual(listing[-3], listing[-2], "hard link preserved")
        db = in_volume(dv, "cat /v/unbottle.db", ro=True).stdout
        self.assertEqual(db, self.db_bytes)
        msha = in_volume(f"{target}_minio-data", "sha256sum /v/unbottle/media/1/xl.meta", ro=True).stdout.split()[0].decode()
        self.assertEqual(msha, self.media_sha)
        self.assertEqual(stat.S_IMODE(os.lstat(cfg).st_mode), 0o700)
        env = os.path.join(cfg, "deploy", ".env")
        self.assertEqual(stat.S_IMODE(os.lstat(env).st_mode), 0o600)
        self.assertEqual(read(env), read(self.env_file))
        self.assertEqual(read(os.path.join(cfg, "deploy/secrets/github-app.pem")), "synthetic-pem-marker\n")
        # Restoring again into the same target refuses and leaves the restored data alone.
        p = self.restore(self.good, target)
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("already exist", p.stderr)
        self.assertEqual(in_volume(dv, "cat /v/unbottle.db", ro=True).stdout, self.db_bytes)
        p = self.restore(self.good, self.target(), "--config-out", cfg)
        self.assertIn("already exists", p.stderr)

    def test_concurrent_config_destination_is_not_ours(self):
        target = self.target()
        destination = os.path.join(self.tmp, 'concurrently-created-destination')
        canary = os.path.join(destination, 'unrelated-inert-canary')
        original = ops.probe_identity
        probes = []
        def after_probe(*args):
            original(*args)
            probes.append(args[-1]['archive'])
            # A separate actor creates the destination after cmd_restore's initial
            # absence check but before its first mkdir. No unsafe or external path.
            if len(probes) == len(load(os.path.join(self.good,'manifest.json'))['archives']):
                os.mkdir(destination, 0o700)
                with open(canary, 'w') as f:
                    f.write('unrelated synthetic data\n')
        args = argparse.Namespace(backup=self.good, identity=self.identity,
            target_project=target, config_out=destination, label=[f'io.unbottle.test-run={RUN}'],
            allowed_signers=self.allowed, signer='backup@test', allow_unsigned=False,
            helper_image=HELPER, age=AGE, report=None)
        with mock.patch.object(ops,'probe_identity',after_probe):
            with self.assertRaises(FileExistsError):
                with contextlib.redirect_stdout(io.StringIO()):
                    ops.cmd_restore(args)
        self.assert_no_target_volumes(target)
        self.assertTrue(os.path.isfile(canary), 'restore cleanup deleted a directory it never created')

        # Cleanup also refuses a replacement made after our successful mkdir.
        owned = os.path.join(self.tmp, 'owned-config')
        os.mkdir(owned, 0o700)
        st = os.lstat(owned)
        os.rename(owned, owned + '-moved')
        os.mkdir(owned, 0o700)
        replacement = os.path.join(owned, 'replacement-canary')
        with open(replacement, 'w') as f:
            f.write('another actor owns this directory\n')
        ops.remove_config_out(owned, (st.st_dev, st.st_ino))
        self.assertTrue(os.path.isfile(replacement))

    def test_restore_never_touches_an_existing_volume(self):
        target = self.target()
        vol = f"{target}_unbottle-data"
        sh("docker", "volume", "create", "--label", TEST_LABEL, vol)
        in_volume(vol, "echo precious > /v/keep")
        p = self.restore(self.good, target)
        self.assertNotEqual(p.returncode, 0)
        self.assertEqual(in_volume(vol, "cat /v/keep", ro=True).stdout, b"precious\n")
        self.assertFalse(vol_exists(f"{target}_minio-data"))

    def test_backup_refuses_while_a_container_runs_and_leaves_it_running(self):
        cid = sh("docker", "run", "-d", "--label", TEST_LABEL, "-v", f"{self.data_vol}:/data", HELPER, "sleep", "300").stdout.strip()
        try:
            before = set(os.listdir(self.backups))
            p = self.cli("backup", "--project", self.project, "--recipients", self.recipients, "--out", self.backups, check=False)
            self.assertNotEqual(p.returncode, 0)
            self.assertIn("not stopped", p.stderr)
            self.assertEqual(set(os.listdir(self.backups)), before, "no partial backup left behind")
            self.assertEqual(sh("docker", "inspect", "-f", "{{.State.Status}}", cid).stdout.strip(), "running")
        finally:
            sh("docker", "rm", "-f", cid)

    def test_backup_discarded_when_a_container_starts_during_it(self):
        started = []
        real = ops.stream_volume_backup

        def racing(*a, **kw):
            out = real(*a, **kw)
            if not started:
                started.append(sh("docker", "run", "-d", "--label", TEST_LABEL, "-v", f"{self.media_vol}:/m", HELPER, "sleep", "300").stdout.strip())
            return out
        before = set(os.listdir(self.backups))
        try:
            with mock.patch.object(ops, "stream_volume_backup", racing), contextlib.redirect_stdout(io.StringIO()), \
                    contextlib.redirect_stderr(io.StringIO()) as err:
                rc = ops.main(["--age", AGE, "--helper-image", HELPER, "backup", "--project", self.project,
                               "--recipients", self.recipients, "--out", self.backups])
            self.assertEqual(rc, 1)
            self.assertIn("after backup", err.getvalue())
            self.assertEqual(set(os.listdir(self.backups)), before)
        finally:
            for c in started:
                sh("docker", "rm", "-f", c)

    def test_modified_or_truncated_archive_is_refused_before_any_volume_is_created(self):
        for how in ("flip", "truncate"):
            b = self.copy_backup()
            path = os.path.join(b, "unbottle-data.tar.age")
            data = bytearray(read(path, "rb"))
            if how == "flip":
                data[len(data) // 2] ^= 1
            else:
                data = data[: len(data) - 1000]
            with open(path, "wb") as f:
                f.write(data)
            target = self.target()
            p = self.restore(b, target)
            self.assertNotEqual(p.returncode, 0)
            self.assertIn("does not match the manifest", p.stderr)
            self.assert_no_target_volumes(target)

    def test_authenticated_decryption_failure_cleans_up_new_volumes(self):
        # The attacker also rewrites (and re-signs) the manifest, so only age's
        # authentication catches the change, after extraction has begun.
        for how in ("flip", "truncate"):
            b = self.copy_backup()
            path = os.path.join(b, "minio-data.tar.age")
            data = bytearray(read(path, "rb"))
            if how == "flip":
                data[-500] ^= 1
            else:
                data = data[: len(data) - 70000]
            with open(path, "wb") as f:
                f.write(data)
            self.rewrite_manifest(b)
            target = self.target()
            p = self.restore(b, target)
            self.assertNotEqual(p.returncode, 0)
            self.assertIn("decrypting minio-data.tar.age failed", p.stderr)
            self.assertIn("removed the volumes it had created", p.stderr)
            self.assert_no_target_volumes(target)

    def test_wrong_identity_cleans_up(self):
        target = self.target()
        p = self.restore(self.good, target, identity=self.other_identity)
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("wrong key", p.stderr)
        self.assertNotIn("restoring", p.stderr, "refused before creating anything")
        self.assert_no_target_volumes(target)

    def test_signature_is_required_and_checked(self):
        target = self.target()
        b = self.copy_backup()
        m = load(os.path.join(b, "manifest.json"))
        m["compose_project"] = "forged"
        os.unlink(os.path.join(b, "manifest.json"))
        save(os.path.join(b, "manifest.json"), m)
        p = self.restore(b, target)
        self.assertIn("signature verification failed", p.stderr)
        p = self.cli("restore", "--backup", self.good, "--identity", self.identity, "--target-project", target, check=False)
        self.assertIn("refusing an unauthenticated backup", p.stderr)
        os.unlink(os.path.join(b, "manifest.json.sig"))
        p = self.restore(b, target)
        self.assertIn("not signed", p.stderr)
        self.assert_no_target_volumes(target)

    def test_hostile_archives_are_refused_and_cannot_write_the_host(self):
        canary = os.path.join(self.tmp, "canary-should-not-exist")
        cases = {
            "dotdot": [("./", tarfile.DIRTYPE, None), ("./../../escape", tarfile.REGTYPE, None)],
            "absolute": [("./", tarfile.DIRTYPE, None), (canary, tarfile.REGTYPE, None)],
            "symlink-escape": [("./", tarfile.DIRTYPE, None), ("./out", tarfile.SYMTYPE, "../../.."), ("./out/x", tarfile.REGTYPE, None)],
            "absolute-symlink": [("./", tarfile.DIRTYPE, None), ("./etc", tarfile.SYMTYPE, "/etc")],
            "through-symlink": [("./", tarfile.DIRTYPE, None), ("./d", tarfile.SYMTYPE, "."), ("./d/x", tarfile.REGTYPE, None)],
            "device": [("./", tarfile.DIRTYPE, None), ("./null", tarfile.CHRTYPE, None)],
            "duplicate": [("./", tarfile.DIRTYPE, None), ("./a", tarfile.REGTYPE, None), ("./a", tarfile.REGTYPE, None)],
        }
        for name, members in cases.items():
            with self.subTest(name):
                b = self.copy_backup()
                buf = io.BytesIO()
                with tarfile.open(fileobj=buf, mode="w", format=tarfile.GNU_FORMAT) as tf:
                    for n, typ, link in members:
                        ti = tarfile.TarInfo(n)
                        ti.type = typ
                        if link:
                            ti.linkname = link
                        body = b"hostile\n" if typ == tarfile.REGTYPE else b""
                        ti.size = len(body)
                        tf.addfile(ti, io.BytesIO(body) if body else None)
                plain = buf.getvalue()
                path = os.path.join(b, "minio-data.tar.age")
                os.unlink(path)
                subprocess.run([AGE, "-e", "-R", self.recipients, "-o", path], input=plain, check=True)
                m = self.rewrite_manifest(b, sign=False)
                e = next(e for e in m["archives"] if e["key"] == "minio-data")
                e["plaintext_sha256"], e["plaintext_bytes"] = hashlib.sha256(plain).hexdigest(), len(plain)
                save(os.path.join(b, "manifest.json"), m)
                target = self.target()
                p = self.restore(b, target, signed=False)
                self.assertNotEqual(p.returncode, 0)
                self.assertRegex(p.stderr, "absolute|'\\.\\.'|escapes|symlink|unsupported entry|duplicate")
                self.assert_no_target_volumes(target)
                self.assertFalse(os.path.lexists(canary))

    def test_input_files_are_checked(self):
        bad = os.path.join(self.tmp, "recipients-with-identity.txt")
        shutil.copy(self.identity, bad)
        p = self.cli("backup", "--project", self.project, "--recipients", bad, "--out", self.backups, check=False)
        self.assertIn("contains a private key", p.stderr)
        self.assertNotIn("AGE-SECRET-KEY", p.stderr + p.stdout)
        loose = os.path.join(self.tmp, "loose-identity.txt")
        shutil.copy(self.identity, loose)
        os.chmod(loose, 0o644)
        target = self.target()
        p = self.restore(self.good, target, identity=loose)
        self.assertIn("readable by others", p.stderr)
        self.assert_no_target_volumes(target)
        link = os.path.join(self.tmp, "link-target")
        os.symlink(self.tmp, link)
        with self.assertRaises(FileExistsError):
            ops.make_private_dir(link)
        with self.assertRaises(FileExistsError):
            ops.open_new(self.good, "manifest.json")
        p = self.cli("backup", "--project", "no-such-project-" + RUN, "--recipients", self.recipients, "--out", self.backups, check=False)
        self.assertIn("has no volume", p.stderr)

    def test_service_owned_secrets_are_backed_up_without_sudo(self):
        self.assertRaises(PermissionError, os.listdir, self.svc_secrets)
        p = self.cli("backup", "--project", self.project, "--recipients", self.recipients, "--out", self.backups,
                     "--secrets-dir", self.svc_secrets, "--sign-key", self.sign_key)
        b = json.loads(p.stdout)["backup"]
        m = load(os.path.join(b, "manifest.json"))
        cfg = next(e for e in m["archives"] if e["role"] == "config")
        self.assertIn({"path": "deploy/secrets/workos-api-key", "owner": "10001:10001", "mode": "400"}, cfg["files"])
        target = self.target()
        out = os.path.join(self.tmp, f"cfg-{target}")
        report = os.path.join(self.tmp, f"report-{target}.json")
        p = self.restore(b, target, "--config-out", out, "--report", report)
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertEqual(read(os.path.join(out, "deploy/secrets/workos-api-key")), "synthetic-service-owned-key\n")
        self.assertEqual(stat.S_IMODE(os.lstat(os.path.join(out, "deploy/secrets/workos-api-key")).st_mode), 0o600)
        self.assertIn("chown", load(report)["config_note"])
        self.assertNotIn(b"synthetic-service-owned-key", read(os.path.join(b, "config.tar.age"), "rb"))

    def test_verify_decrypts_without_writing(self):
        p = self.cli("verify", "--backup", self.good, "--identity", self.identity, "--allowed-signers", self.allowed, "--signer", "backup@test")
        r = json.loads(p.stdout)
        self.assertTrue(r["decryption_verified"] and r["signature_verified"])
        self.assertEqual(r["archives"]["unbottle-data.tar.age"]["hardlinks"], 1)


class PreflightUnitTests(unittest.TestCase):
    def test_preflight_handles_empty_values_missing_dirs_and_security_warnings(self):
        tmp = tempfile.mkdtemp(prefix="unbottle-preflight-test-")
        self.addCleanup(shutil.rmtree, tmp, True)
        env_path = os.path.join(tmp, ".env")
        with open(env_path, "w", encoding="utf-8") as f:
            f.write(
                "UNBOTTLE_PUBLIC_URL=https://unbottle.example.com\n"
                "UNBOTTLE_SECRET_FILE=/run/secrets/unbottle/secret\n"
                "UNBOTTLE_AUTH_MODE=\n"
                "UNBOTTLE_WORKOS_CLIENT_ID=client_123\n"
                "UNBOTTLE_WORKOS_TENANTS=acme=org_123\n"
                "UNBOTTLE_WORKOS_API_KEY_FILE=/run/secrets/unbottle/workos\n"
                "UNBOTTLE_WORKOS_ALLOW_IMPERSONATION=true\n"
                "UNBOTTLE_SETUP_TOKEN=stale-token\n"
                "UNBOTTLE_HTTP_BIND=\n"
                "UNBOTTLE_S3_ENDPOINT=\n"
                "UNBOTTLE_S3_SECRET_KEY=secret123\n"
                "LITESTREAM_ENDPOINT=\n"
            )
        os.chmod(env_path, 0o600)

        def fake_docker(*args, **_):
            if args[:1] == ("version",):
                return subprocess.CompletedProcess(args, 0, stdout="27.0.0\n", stderr="")
            if args[:1] == ("info",):
                return subprocess.CompletedProcess(args, 0, stdout=tmp + "\n", stderr="")
            return subprocess.CompletedProcess(args, 0, stdout="", stderr="")

        out = io.StringIO()
        with mock.patch.object(ops, "docker", fake_docker), \
                mock.patch.object(ops, "project_volumes", return_value={"unbottle-data": "p_unbottle-data", "minio-data": "p_minio-data"}), \
                mock.patch.object(ops, "storage_encryption", return_value=("encrypted", "dm-crypt")), \
                contextlib.redirect_stdout(out):
            ops.main([
                "preflight", "--json", "--project", "p",
                "--env-file", env_path,
                "--backup-dir", os.path.join(tmp, "does-not-exist"),
                "--secrets-dir", os.path.join(tmp, "no-secrets"),
            ])
        checks = {c["check"]: c for c in json.loads(out.getvalue())["checks"]}
        self.assertEqual(checks["UNBOTTLE_SECRET"]["status"], "ok")
        self.assertEqual(checks["WorkOS configuration"]["status"], "ok")
        self.assertEqual(checks["Litestream replica"]["status"], "warn")
        self.assertEqual(checks["setup token"]["status"], "warn")
        self.assertEqual(checks["WorkOS impersonation"]["status"], "warn")
        self.assertEqual(checks["WorkOS webhooks"]["status"], "warn")
        self.assertEqual(checks["backup directory"]["status"], "fail")
        self.assertEqual(checks["secrets directory (host)"]["status"], "fail")


if __name__ == "__main__":
    unittest.main()
