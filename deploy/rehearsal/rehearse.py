#!/usr/bin/env python3
"""Isolated deployment, upgrade and recovery rehearsal for Unbottle.

Runs the production image with deploy/compose.yml (unchanged) plus MinIO, Litestream and a
local-CA HTTPS proxy, against fake WorkOS and GitHub servers, and proves that a fresh
instance restored from each kind of backup keeps sign-in, access decisions and review
content. Nothing here talks to real WorkOS or GitHub; every Docker object it creates is
labelled io.unbottle.rehearsal=<run> and removed at the end.

    python3 deploy/rehearsal/rehearse.py --baseline-image unbottle-readiness:baseline \\
        --final-image unbottle-readiness:final --age ~/.cache/.../bin/age --evidence <dir>

Phases (each recorded in <evidence>/events.jsonl, summary in summary.json):
  1. baseline image: bootstrap a repository, GitHub-compat sign-in (legacy account), then
     WorkOS mode; operator adopt-repo / claim-account / bind-github-repo; sign-ins (allowed,
     refused); seed a PR, comments, viewed state, walkthrough and media; one comment left
     queued while GitHub is down.
  2. online SQLite snapshot; Litestream replicating; backup refused while running; cold,
     signed, age-encrypted full backup (volumes + config); verify.
  3. upgrade to the final image; queued work completes; post-backup changes; WorkOS
     revocation; restart; the source branch is force-pushed and garbage-collected.
  4. disaster: everything stopped; a GitHub-side change while down (missed webhook).
  5. full restore into a new project: sign-in, access, contents, media, pinned history,
     revocation, no duplicates, reconciliation, webhooks, restart, preflight.
  6. Litestream restore and snapshot restore into further new projects.
  7. start-up refusals for unsafe configuration.

Synthetic secrets live only in the run's private scratch directory and are redacted from
every log copied into the evidence directory.
"""

import argparse
import base64
import copy
import hashlib
import http.client
import http.cookiejar
import json
import os
import re
import secrets
import shutil
import socket
import sqlite3
import ssl
import struct
import subprocess
import sys
import time
import traceback
import urllib.error
import urllib.parse
import urllib.request
import zlib

HERE = os.path.dirname(os.path.abspath(__file__))
DEPLOY = os.path.dirname(HERE)
REPO = os.path.dirname(DEPLOY)
OPS = os.path.join(DEPLOY, "ops", "unbottle_ops.py")
LABEL = "io.unbottle.rehearsal"
SITE_HOST = "unbottle.rehearsal.test"
HELPER = "alpine:3.24"
MINIO_IMAGE = "pgsty/minio:RELEASE.2026-08-04T00-00-00Z"
LITESTREAM_IMAGE = "litestream/litestream:0.5.2"
CADDY_IMAGE = "caddy:2.10.2-alpine"


class Failed(Exception):
    pass


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def png_bytes(seed):
    """A small valid PNG whose pixels depend on seed."""
    w = h = 16
    raw = b"".join(b"\x00" + bytes((seed + x * 7 + y * 13) % 256 for x in range(w * 3)) for y in range(h))

    def chunk(t, d):
        return struct.pack(">I", len(d)) + t + d + struct.pack(">I", zlib.crc32(t + d) & 0xFFFFFFFF)
    return b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", w, h, 8, 2, 0, 0, 0)) + chunk(b"IDAT", zlib.compress(raw)) + chunk(b"IEND", b"")


class Browser:
    """A scripted browser: cookie jar, redirects, the run's CA for TLS, and a host map so
    workos.fake/github.fake/unbottle.rehearsal.test resolve to published loopback ports
    (like curl --resolve). The same URLs work inside the Docker network."""

    def __init__(self, name, ca, resolve, public):
        self.name, self.public = name, public
        self.jar = http.cookiejar.CookieJar()
        ctx = ssl.create_default_context(cafile=ca)

        def addr(host, port):
            return resolve.get(f"{host}:{port}", (host, port))

        class Conn(http.client.HTTPConnection):
            def connect(c):
                c.sock = socket.create_connection(addr(c.host, c.port), c.timeout)

        class SConn(http.client.HTTPSConnection):
            def connect(c):
                c.sock = c._context.wrap_socket(socket.create_connection(addr(c.host, c.port), c.timeout), server_hostname=c.host)

        class H(urllib.request.HTTPHandler):
            def http_open(h, req):
                return h.do_open(Conn, req)

        class HS(urllib.request.HTTPSHandler):
            def https_open(h, req):
                return h.do_open(SConn, req, context=ctx)
        self.opener = urllib.request.build_opener(H(), HS(context=ctx), urllib.request.HTTPCookieProcessor(self.jar))
        self.csrf = None

    def req(self, method, url, data=None, headers=None, timeout=20):
        if not url.startswith("http"):
            url = self.public + url
        h = dict(headers or {})
        if method not in ("GET", "HEAD") and url.startswith(self.public):
            h.setdefault("Origin", self.public)
            if self.csrf:
                h.setdefault("X-CSRF-Token", self.csrf)
        r = urllib.request.Request(url, data=data, headers=h, method=method)
        try:
            with self.opener.open(r, timeout=timeout) as resp:
                return resp.status, resp.geturl(), resp.read()
        except urllib.error.HTTPError as e:
            return e.code, e.geturl(), e.read()

    def api(self, method, path, body=None, expect=(200, 201, 202, 204)):
        data = json.dumps(body).encode() if body is not None else None
        st, _, out = self.req(method, path, data, {"Content-Type": "application/json"} if data is not None else None)
        if expect and st not in expect:
            raise Failed(f"{self.name}: {method} {path} -> {st} {out[:300]!r}")
        return st, (json.loads(out) if out and out[:1] in (b"{", b"[") else out)

    def me(self):
        st, out = self.api("GET", "/api/me", expect=None)
        if st == 200:
            self.csrf = out.get("csrf") or self.csrf
        return st, out

    def cookie_values(self):
        return [c.value for c in self.jar]


class Rehearsal:
    def __init__(self, a):
        self.a = a
        self.run = "ubreh" + secrets.token_hex(3)
        self.scratch = os.path.join(a.scratch, self.run)
        os.makedirs(self.scratch, 0o700)
        self.evidence = os.path.join(a.evidence, self.run)
        os.makedirs(os.path.join(self.evidence, "logs"), 0o700)
        self.events = open(os.path.join(self.evidence, "events.jsonl"), "w", encoding="utf-8")
        self.secrets = set()
        self.results = []
        self.final = a.final_image or a.baseline_image
        self.projects = {k: f"{self.run}{k}" for k in ("a", "r", "l", "s", "c")}
        self.fx = f"{self.run}fx"
        self.fx_net = f"{self.run}fx_net"
        self.source_vol = f"{self.run}_fixture-source"
        self.fixtures_image = f"unbottle-rehearsal-fixtures:{self.run}"
        self.ports = {k: free_port() for k in ("proxy", "workos", "github", "a", "r", "l", "s", "c")}
        self.public = f"https://{SITE_HOST}:{self.ports['proxy']}"
        self.resolve = {f"{SITE_HOST}:{self.ports['proxy']}": ("127.0.0.1", self.ports["proxy"]),
                        "workos.fake:7422": ("127.0.0.1", self.ports["workos"]),
                        "github.fake:7421": ("127.0.0.1", self.ports["github"])}
        self.expected = {}

    # --- bookkeeping ---

    def secret(self, value):
        self.secrets.add(value)
        return value

    def redact(self, text):
        for s in sorted(self.secrets, key=len, reverse=True):
            if s:
                text = text.replace(s, "[REDACTED]")
        return text

    def event(self, step_, status_, **detail):
        step, status = step_, status_
        rec = {"at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "step": step, "status": status, "detail": detail}
        line = self.redact(json.dumps(rec, default=str))
        self.events.write(line + "\n")
        self.events.flush()
        print(f"[{status}] {step}" + (f": {detail.get('note', '')}" if detail.get("note") else ""), flush=True)
        if status in ("pass", "fail", "finding"):
            self.results.append(rec)

    def check(self, step_, cond, **detail):
        step = step_
        self.event(step, "pass" if cond else "fail", **detail)
        if not cond:
            raise Failed(f"{step}: {detail}")

    def finding(self, step_, **detail):
        self.event(step_, "finding", **detail)

    def write_json(self, name, obj):
        path = os.path.join(self.evidence, name)
        with open(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as f:
            f.write(self.redact(json.dumps(obj, indent=2, default=str)) + "\n")

    def sh(self, *cmd, check=True, input=None, env=None, timeout=600):
        p = subprocess.run(cmd, capture_output=True, input=input, env=env, timeout=timeout,
                           text=not isinstance(input, bytes))
        if check and p.returncode != 0:
            err = p.stderr if isinstance(p.stderr, str) else p.stderr.decode("utf-8", "replace")
            raise Failed(self.redact(f"{' '.join(cmd[:6])} … failed ({p.returncode}): {err[-1500:]}"))
        return p

    def wait(self, what, fn, timeout=90, every=1.0):
        until = time.time() + timeout
        last = None
        while time.time() < until:
            try:
                last = fn()
                if last:
                    return last
            except (Failed, OSError, urllib.error.URLError, http.client.HTTPException) as e:
                last = e
            time.sleep(every)
        raise Failed(f"timed out waiting for {what}: {self.redact(str(last))[:300]}")

    # --- environment ---

    def write_private(self, path, content, mode=0o600):
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, mode)
        with os.fdopen(fd, "w") as f:
            f.write(content)
        os.chmod(path, mode)

    def prepare(self):
        a = self.a
        for img in (a.baseline_image, self.final, MINIO_IMAGE, LITESTREAM_IMAGE, CADDY_IMAGE, HELPER):
            self.sh("docker", "image", "inspect", img)
        self.images = {img: self.sh("docker", "image", "inspect", "--format", "{{.Id}}", img).stdout.strip()
                       for img in (a.baseline_image, self.final, MINIO_IMAGE, LITESTREAM_IMAGE, CADDY_IMAGE, HELPER)}
        free = shutil.disk_usage(self.scratch).free
        self.check("disk space", free > 5 << 30, free_gib=free >> 30)
        self.event("run", "info", run=self.run, scratch=self.scratch, images=self.images,
                   upgrade_exercised=a.final_image is not None and self.images[a.baseline_image] != self.images[self.final], ports=self.ports)
        # Throwaway CA and site certificate (never installed into any trust store).
        cert = os.path.join(self.scratch, "certs")
        os.mkdir(cert, 0o755)
        os.chmod(cert, 0o755)
        ossl = ["openssl"]
        self.sh(*ossl, "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-days", "2",
                "-subj", "/CN=Unbottle rehearsal CA " + self.run, "-keyout", os.path.join(self.scratch, "ca.key"),
                "-out", os.path.join(self.scratch, "ca.crt"), "-addext", "basicConstraints=critical,CA:TRUE",
                "-addext", "keyUsage=critical,keyCertSign")
        self.sh(*ossl, "req", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-subj", f"/CN={SITE_HOST}",
                "-keyout", os.path.join(cert, "site.key"), "-out", os.path.join(self.scratch, "site.csr"))
        ext = os.path.join(self.scratch, "site.ext")
        self.write_private(ext, f"subjectAltName=DNS:{SITE_HOST}\nextendedKeyUsage=serverAuth\n")
        self.sh(*ossl, "x509", "-req", "-in", os.path.join(self.scratch, "site.csr"), "-CA", os.path.join(self.scratch, "ca.crt"),
                "-CAkey", os.path.join(self.scratch, "ca.key"), "-CAcreateserial", "-days", "2", "-extfile", ext,
                "-out", os.path.join(cert, "site.crt"))
        shutil.copy(os.path.join(HERE, "Caddyfile"), os.path.join(cert, "Caddyfile"))
        for n in ("site.key", "site.crt", "Caddyfile"):
            os.chmod(os.path.join(cert, n), 0o644)  # read by the proxy's uid; the 0700 scratch keeps others out
        self.cert_dir, self.ca = cert, os.path.join(self.scratch, "ca.crt")
        # Synthetic secrets.
        self.s3_secret = self.secret(secrets.token_hex(24))
        self.app_secret = self.secret(secrets.token_hex(32))
        self.webhook_secret = self.secret(secrets.token_hex(20))
        self.gh_client_secret = self.secret(secrets.token_hex(20))
        self.bot_token = self.secret("tok-unbottle-bot")
        self.workos_key = self.secret("sk_test_rehearsal_" + secrets.token_hex(16))
        sec = os.path.join(self.scratch, "secrets")
        os.mkdir(sec, 0o700)
        self.write_private(os.path.join(sec, "workos-api-key"), self.workos_key + "\n")
        self.service_own(sec)
        self.secrets_dir = sec
        # Backup keys: age identity (private, never in the backup) and an ssh signing key.
        keys = os.path.join(self.scratch, "keys")
        os.mkdir(keys, 0o700)
        self.identity = os.path.join(keys, "backup-identity.txt")
        age_keygen = os.path.join(os.path.dirname(a.age), "age-keygen")
        self.sh(age_keygen, "-o", self.identity)
        with open(self.identity) as f:
            self.secret(re.search(r"AGE-SECRET-KEY-\S+", f.read()).group(0))
        self.recipients = os.path.join(keys, "recipients.txt")
        self.write_private(self.recipients, self.sh(age_keygen, "-y", self.identity).stdout, 0o644)
        self.sign_key = os.path.join(keys, "backup-signing")
        self.sh("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "unbottle-backup-rehearsal", "-f", self.sign_key)
        with open(self.sign_key) as f:
            for line in f.read().splitlines():
                if line and not line.startswith("-----"):
                    self.secret(line)
        self.allowed = os.path.join(keys, "allowed_signers")
        with open(self.sign_key + ".pub") as f:
            self.write_private(self.allowed, "backups@rehearsal " + f.read())
        self.backups = os.path.join(self.scratch, "backups")
        os.mkdir(self.backups, 0o700)

    def service_own(self, path):
        """The documented production layout: deploy/secrets owned by the service user 10001,
        directory 0700, files 0400 (done through a container: no sudo on the host)."""
        self.sh("docker", "run", "--rm", "--network", "none", "--label", f"{LABEL}={self.run}", "-v", f"{path}:/s", HELPER,
                "sh", "-c", "chown -R 10001:10001 /s && chmod 700 /s && find /s -type f -exec chmod 400 {} +")

    def reclaim(self, path):
        if os.path.isdir(path):
            self.sh("docker", "run", "--rm", "--network", "none", "-v", f"{path}:/s", HELPER,
                    "chown", "-R", f"{os.getuid()}:{os.getgid()}", "/s", check=False)
            os.chmod(path, 0o700)

    def env_text(self, project, image, mode="workos", secrets_dir=None):
        v = {
            "UNBOTTLE_PUBLIC_URL": self.public, "UNBOTTLE_HTTP_BIND": f"127.0.0.1:{self.ports[project[-1]]}",
            "UNBOTTLE_IMAGE": image, "UNBOTTLE_LOG_FORMAT": "json", "UNBOTTLE_LOG_LEVEL": "info",
            "UNBOTTLE_SECRET": self.app_secret, "UNBOTTLE_SYNC_PULL_INTERVAL": "15s",
            "UNBOTTLE_GITHUB_CLIENT_ID": "rehearsal-client", "UNBOTTLE_GITHUB_CLIENT_SECRET": self.gh_client_secret,
            "UNBOTTLE_GITHUB_WEB_URL": "http://github.fake:7421", "UNBOTTLE_GITHUB_API_URL": "http://github.fake:7421/api/v3",
            "UNBOTTLE_GITHUB_BOT_TOKEN": self.bot_token, "UNBOTTLE_WEBHOOK_SECRET": self.webhook_secret,
            "UNBOTTLE_S3_SECRET_KEY": self.s3_secret, "MINIO_IMAGE": MINIO_IMAGE,
            # Rehearsal overlay (deploy/rehearsal/compose.rehearsal.yml)
            "REHEARSAL_RUN": self.run, "REHEARSAL_SECRETS_DIR": secrets_dir or self.secrets_dir, "REHEARSAL_CERT_DIR": self.cert_dir,
            "FX_NETWORK": self.fx_net, "FIXTURE_SOURCE_VOLUME": self.source_vol, "SITE_HOST": SITE_HOST,
            "PROXY_PORT": str(self.ports["proxy"]), "CADDY_IMAGE": CADDY_IMAGE,
        }
        if mode == "workos":
            v.update({"UNBOTTLE_AUTH_MODE": "workos", "UNBOTTLE_WORKOS_API_KEY_FILE": "/run/secrets/unbottle/workos-api-key",
                      "UNBOTTLE_WORKOS_CLIENT_ID": "client_rehearsal", "UNBOTTLE_WORKOS_TENANTS": "acme=org_acme01",
                      "UNBOTTLE_WORKOS_BASE_URL": "http://workos.fake:7422"})
        else:
            v["UNBOTTLE_AUTH_MODE"] = "github-compat"
        return "".join(f"{k}={val}\n" for k, val in v.items())

    def env_file(self, name, text):
        path = os.path.join(self.scratch, f"{name}.env")
        if os.path.exists(path):
            os.unlink(path)
        self.write_private(path, text)
        return path

    def compose(self, project, env, *args, check=True, timeout=600):
        return self.sh("docker", "compose", "-p", project, "-f", os.path.join(DEPLOY, "compose.yml"),
                       "-f", os.path.join(HERE, "compose.rehearsal.yml"), "--env-file", env, "--profile", "backup", *args,
                       check=check, timeout=timeout)

    def fx_compose(self, *args):
        env = dict(os.environ, FX_PROJECT=self.fx, FIXTURES_IMAGE=self.fixtures_image, REHEARSAL_RUN=self.run,
                   WORKOS_PORT=str(self.ports["workos"]), GITHUB_PORT=str(self.ports["github"]), HEAD_SHA=self.head,
                   FX_NETWORK=self.fx_net)
        return self.sh("docker", "compose", "-f", os.path.join(HERE, "compose.fixtures.yml"), *args, env=env)

    def browser(self, name):
        return Browser(name, self.ca, self.resolve, self.public)

    def gh(self, method, path, body=None, token=None):
        h = {"Content-Type": "application/json"}
        if token:
            h["Authorization"] = "Bearer " + token
        b = Browser("github", self.ca, self.resolve, "http://github.fake:7421")
        st, _, out = b.req(method, "http://github.fake:7421" + path, json.dumps(body).encode() if body is not None else None, h)
        if st >= 300:
            raise Failed(f"fake GitHub {method} {path}: {st}")
        return json.loads(out) if out and out[:1] in (b"{", b"[") else out

    def workos_fake(self, path):
        b = Browser("workos", self.ca, self.resolve, "http://workos.fake:7422")
        st, _, _ = b.req("POST", "http://workos.fake:7422" + path, b"")
        if st >= 300:
            raise Failed(f"fake WorkOS {path}: {st}")

    def volume(self, project, key):
        return f"{project}_{key}"

    def in_volume(self, vol, script, image=HELPER, stdin=None, user="0:0", ro=False, mount="/v"):
        return self.sh("docker", "run", "--rm", "-i", "--network", "none", "--label", f"{LABEL}={self.run}", "--user", user,
                       "-v", f"{vol}:{mount}" + (":ro" if ro else ""), "--entrypoint", "sh", image, "-c", script, input=stdin)

    def db_header_version(self, project):
        out = self.in_volume(self.volume(project, "unbottle-data"), "head -c 100 /v/unbottle.db | od -An -tx1 -j60 -N4", ro=True).stdout
        return int("".join(out.split()), 16)

    def collect_logs(self, project, env):
        p = self.compose(project, env, "logs", "--no-color", "--timestamps", check=False)
        with open(os.path.join(self.evidence, "logs", f"{project}.log"), "w") as f:
            f.write(self.redact(p.stdout + p.stderr))

    # --- sign-in flows ---

    def workos_sign_in(self, b, user):
        st, url, body = b.req("GET", "/auth/login")
        if "/user_management/authorize" not in url:
            raise Failed(f"{b.name}: sign-in did not reach the AuthKit page ({st} {url})")
        u = urllib.parse.urlsplit(url)
        form = urllib.parse.urlencode({"url": u.path + "?" + u.query, "user": user}).encode()
        st, url, body = b.req("POST", "http://workos.fake:7422/_fake/authorize", form, {"Content-Type": "application/x-www-form-urlencoded"})
        return st, url, body.decode("utf-8", "replace")

    def link_github(self, b, login):
        self.gh("POST", f"/_fake/login?as={login}")
        st, out = b.api("POST", "/api/me/github/link", {"returnTo": "/"})
        st, url, body = b.req("GET", out["url"])
        if st != 200 or not url.startswith(self.public):
            raise Failed(f"{b.name}: GitHub link ended at {st} {url}")

    def wait_ready(self, project, env):
        b = self.browser("probe")
        self.wait(f"{project} /readyz through the TLS proxy", lambda: b.req("GET", "/readyz")[0] == 200, timeout=120)

    def wait_healthy(self, project, env):
        def healthy():
            cid = self.compose(project, env, "ps", "-q", "unbottle").stdout.strip()
            return self.sh("docker", "inspect", "--format", "{{.State.Health.Status}}", cid).stdout.strip() == "healthy"
        self.wait(f"{project} unbottle container healthy", healthy, timeout=120, every=3)

    # --- phases ---

    def build_fixtures(self):
        self.sh("docker", "build", "-q", "--label", f"{LABEL}={self.run}", "-f", os.path.join(HERE, "fixtures.Dockerfile"),
                "-t", self.fixtures_image, self.a.fixtures_context, timeout=1200)
        self.event("fixtures image", "info", image=self.fixtures_image, context=self.a.fixtures_context)
        # Synthetic git source standing in for the GitHub repository.
        self.sh("docker", "volume", "create", "--label", f"{LABEL}={self.run}", self.source_vol)
        script = ("set -e; cd /fixture/source; export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*' GIT_AUTHOR_NAME=Fixture GIT_AUTHOR_EMAIL=f@example.invalid "
                  "GIT_COMMITTER_NAME=Fixture GIT_COMMITTER_EMAIL=f@example.invalid; git init -q -b main .; "
                  "git remote add origin https://github.com/fixture/project.git; "
                  "printf 'package greeting\\n\\nfunc Message() string {\\n\\treturn \"Hello\"\\n}\\n' > greeting.go; "
                  "git add .; git commit -qm 'Initial fixture'; git checkout -qb feature/greeting; "
                  "printf 'package greeting\\n\\nfunc Message() string {\\n\\treturn \"Hello from the rehearsal\"\\n}\\n' > greeting.go; "
                  "printf 'package greeting\\n\\nimport \"testing\"\\n\\nfunc TestMessage(t *testing.T) {\\n\\tif Message() == \"\" {\\n\\t\\tt.Fatal(\"empty\")\\n\\t}\\n}\\n' > greeting_test.go; "
                  "git add .; git commit -qm 'Change greeting and add a test'; git checkout -q main; chown -R 10001:10001 /fixture/source; "
                  "git rev-parse feature/greeting")
        self.head = self.in_volume(self.source_vol, script, image=self.a.baseline_image, mount="/fixture/source").stdout.strip().splitlines()[-1]
        self.fx_compose("up", "-d", "--wait")
        self.wait("fake WorkOS", lambda: self.gh("GET", "/api/v3/user", token="tok-alice"))
        self.event("fixtures", "info", head=self.head, network=self.fx_net)

    def phase_baseline(self):
        A = self.projects["a"]
        compat = self.env_file("a-compat", self.env_text(A, self.a.baseline_image, mode="compat"))
        self.env_a = self.env_file("a", self.env_text(A, self.a.baseline_image))
        self.compose(A, self.env_a, "up", "--no-start")  # network and labelled volumes
        self.compose(A, self.env_a, "up", "-d", "--wait", "minio")
        # 1. Dev-mode bootstrap on loopback registers the synthetic repository (as in web/e2e).
        boot = ("unbottle-server & pid=$!; i=0; until wget -qO- http://127.0.0.1:7420/readyz >/dev/null 2>&1; do i=$((i+1)); [ $i -gt 100 ] && exit 3; sleep 0.2; done; "
                "wget -qO- --header 'Content-Type: application/json' --post-data '{\"name\":\"project\",\"source\":\"/fixture/source\"}' "
                "http://127.0.0.1:7420/api/repos; rc=$?; kill $pid; wait $pid; exit $rc")
        out = self.sh("docker", "run", "--rm", "--label", f"{LABEL}={self.run}", "--network", self.fx_net,
                      "-v", f"{self.volume(A, 'unbottle-data')}:/data", "-v", f"{self.source_vol}:/fixture/source:ro",
                      "-e", "UNBOTTLE_ADDR=127.0.0.1:7420", "-e", "GITHUB_TOKEN=tok-bootstrap", "-e", "UNBOTTLE_GITHUB_API_URL=http://github.fake:7421/api/v3",
                      "--entrypoint", "sh", self.a.baseline_image, "-c", boot).stdout
        self.check("bootstrap repository (dev mode, loopback)", '"name":"project"' in out.replace(" ", ""), response=out[:200])
        # 2. GitHub sign-in compatibility mode: Carol gets a legacy (pre-WorkOS) account.
        self.compose(A, compat, "up", "-d", "unbottle", "proxy")
        self.wait_ready(A, compat)
        carol = self.browser("carol-legacy")
        self.gh("POST", "/_fake/login?as=carol")
        st, url, _ = carol.req("GET", "/auth/login")
        st, me = carol.me()
        self.check("legacy GitHub sign-in (compat mode)", st == 200 and "carol" in json.dumps(me),
                   status=st)
        self.compose(A, compat, "stop", "unbottle")
        # 3. WorkOS mode: the first start creates the configured tenant.
        self.compose(A, self.env_a, "up", "-d")
        self.wait_ready(A, self.env_a)
        self.wait_healthy(A, self.env_a)
        self.check("baseline running in WorkOS mode behind TLS", True, image=self.a.baseline_image)
        self.compose(A, self.env_a, "stop", "unbottle", "litestream")
        # 4. Operator commands (server stopped), against the production image.
        carol_id = self.gh("GET", "/api/v3/user", token="tok-carol")["id"]
        repo_id = self.gh("GET", "/api/v3/repos/fixture/project", token="tok-alice")["id"]
        run = lambda *c: self.compose(A, self.env_a, "run", "--rm", "--no-deps", "-T", "unbottle", "unbottle-server", *c, check=False)
        p = run("adopt-repo", "--from", "local", "--repo", "project", "--to", "acme", "--confirm-owner", "rehearsal: synthetic repository owned by acme")
        self.check("adopt-repo moves the bootstrap repository into the tenant", p.returncode == 0, output=(p.stdout + p.stderr)[-400:])
        p = run("bind-github-repo", "--repo", "project", "--tenant", "acme", "--github-repo-id", str(repo_id),
                "--confirm-owner", "rehearsal: verified id from the fake GitHub API")
        self.check("bind-github-repo records the GitHub repository ID", p.returncode == 0, output=(p.stdout + p.stderr)[-400:])
        p = run("claim-account", "--github-id", str(carol_id), "--workos-user", "user_carol", "--confirm-owner", "rehearsal: synthetic identities")
        self.check("claim-account gives the legacy account to a WorkOS user", p.returncode == 0, output=(p.stdout + p.stderr)[-400:])
        p = run("claim-account", "--github-id", str(carol_id), "--workos-user", "user_carol", "--confirm-owner", "rehearsal: second attempt")
        self.check("claim-account refuses an already claimed account", p.returncode != 0, output=(p.stdout + p.stderr)[-300:])
        p = run("adopt-repo", "--from", "local", "--repo", "project", "--to", "acme", "--confirm-owner", "short")
        self.check("adopt-repo requires a confirmation statement", p.returncode != 0)
        p = run("tenants")
        self.event("tenants (baseline)", "info", output=p.stdout)
        self.compose(A, self.env_a, "up", "-d")
        self.wait_ready(A, self.env_a)

    def phase_seed(self):
        alice, bob, nina, carol = (self.browser(n) for n in ("alice", "bob", "nina", "carol"))
        st, url, body = self.workos_sign_in(alice, "user_alice")
        st, me = alice.me()
        self.check("allowed user signs in through WorkOS (HTTPS session)", st == 200, tenant=me.get("tenant") if isinstance(me, dict) else None,
                   secure_cookie=all(c.secure for c in alice.jar if "session" in c.name))
        self.link_github(alice, "alice")
        st, repos = alice.api("GET", "/api/repos")
        self.check("linked user sees the repository", any(r.get("name") == "project" for r in repos), repos=[r.get("name") for r in repos])
        st, url, body = self.workos_sign_in(nina, "user_nina")
        self.check("non-member is refused", st == 403 and "No workspace access" in body and nina.me()[0] == 401, status=st)
        self.workos_sign_in(bob, "user_bob")
        self.check("second allowed user signs in", bob.me()[0] == 200)
        self.link_github(bob, "bob")
        self.workos_sign_in(carol, "user_carol")
        st, me = carol.me()
        self.check("claimed legacy account: WorkOS sign-in arrives already linked to GitHub", st == 200 and "carol" in json.dumps(me), me_keys=sorted(me) if isinstance(me, dict) else None)
        self.browsers = {"alice": alice, "bob": bob, "nina": nina, "carol": carol}
        alice.api("POST", "/api/repos/project/fetch")
        st, pr = alice.api("POST", "/api/prs", {"repo": "project", "title": "Rehearsal: a clearer greeting", "body": "Synthetic review for the recovery rehearsal.",
                                                "baseRef": "main", "headRef": "feature/greeting", "publish": True})
        pid = pr["id"]
        pr = self.wait("PR opened on (fake) GitHub", lambda: (lambda p: p if p.get("githubNumber") else None)(alice.api("GET", f"/api/prs/{pid}")[1]))
        st, wt = alice.api("GET", f"/api/prs/{pid}/walkthrough")
        hunks = [h["hunkId"] for s in wt["sections"] for h in s["hunks"]]
        self.check("diff has hunks", len(hunks) >= 2, hunks=len(hunks))
        alice.api("PUT", f"/api/prs/{pid}/viewed", {"hunks": hunks[:1], "viewed": True})
        alice.api("PUT", f"/api/prs/{pid}/walkthrough", {"sections": [{"title": "Rehearsal tour", "body": "Read the test first.", "hunks": hunks[::-1]}]})
        marker = f"rehearsal {self.run}"
        alice.api("POST", f"/api/prs/{pid}/comments", {"body": f"[{marker}] alice before backup"})
        bob.api("POST", f"/api/prs/{pid}/comments", {"body": f"[{marker}] bob before backup"})
        img = png_bytes(len(self.run))
        boundary = "rehearsal" + secrets.token_hex(8)
        body = (f"--{boundary}\r\nContent-Disposition: form-data; name=\"title\"\r\n\r\nRehearsal screenshot\r\n"
                f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"rehearsal.png\"\r\nContent-Type: image/png\r\n\r\n").encode() + img + f"\r\n--{boundary}--\r\n".encode()
        st, _, out = alice.req("POST", f"/api/prs/{pid}/media", body, {"Content-Type": f"multipart/form-data; boundary={boundary}"})
        self.check("media upload stored in MinIO", st in (200, 201), status=st)
        self.wait("comments synced to GitHub", lambda: all(c.get("githubId") for c in alice.api("GET", f"/api/prs/{pid}/comments")[1]))
        self.pid, self.marker, self.img_sha = pid, marker, hashlib.sha256(img).hexdigest()
        self.expected = self.capture(alice)
        self.check("seeded state captured", len(self.expected["comments"]) == 2 and self.expected["media"] and self.expected["viewed"],
                   summary={k: (len(v) if isinstance(v, list) else v) for k, v in self.expected.items() if k != "diff_sha256"})
        st, _ = carol.api("GET", f"/api/prs/{pid}")
        self.check("GitHub repository permission verified before backup", st == 200)
        if self.a.native_grant_proof:
            self.seed_native_repository()
        # A comment saved while GitHub is down stays queued: it is in the backup but not yet on GitHub.
        self.gh("POST", "/_fake/down?on=true")
        alice.api("POST", f"/api/prs/{pid}/comments", {"body": f"[{marker}] queued at backup time"})
        time.sleep(2)
        st, comments = alice.api("GET", f"/api/prs/{pid}/comments")
        queued = [c for c in comments if "queued at backup time" in c["body"]]
        self.check("comment queued while GitHub is down", queued and not queued[0].get("githubId"))

    def seed_native_repository(self):
        """Optional proof requiring a baseline with native-repository support."""
        alice, carol = self.browsers["alice"], self.browsers["carol"]
        alice.api("POST", "/api/repos/native", {"name": "recovery-native"})
        bundle = self.in_volume(self.source_vol,
                                "git -c safe.directory=/fixture/source -C /fixture/source bundle create /native.bundle main feature/greeting && cat /native.bundle",
                                image=self.final, mount="/fixture/source", ro=True, stdin=b"").stdout
        st, _, _ = alice.req("POST", "/api/repos/recovery-native/bundle", bundle, {"Content-Type": "application/octet-stream"})
        self.check("native repository imports both branches", st == 200, status=st)
        st, me = carol.me()
        self.carol_id = me["userId"]
        alice.api("PUT", f"/api/repos/recovery-native/access/grants/{self.carol_id}", {"permission": "read"})
        _, pr = alice.api("POST", "/api/prs", {"repo": "recovery-native", "title": "Native recovery proof",
                                               "baseRef": "main", "headRef": "feature/greeting", "publish": False})
        self.native_pid = pr["id"]
        _, saved = carol.api("GET", f"/api/prs/{self.native_pid}")
        st, _, diff = carol.req("GET", f"/api/prs/{self.native_pid}/diff")
        self.native_expected = {"headSha": saved["headSha"], "baseSha": saved["baseSha"], "diff": hashlib.sha256(diff).hexdigest()}
        self.check("native reader accesses the PR before backup", st == 200 and self.native_expected["headSha"] == self.head, status=st)

    def capture(self, b):
        pid = self.pid
        st, pr = b.api("GET", f"/api/prs/{pid}")
        st, comments = b.api("GET", f"/api/prs/{pid}/comments")
        st, wt = b.api("GET", f"/api/prs/{pid}/walkthrough")
        st, media = b.api("GET", f"/api/prs/{pid}/media")
        items = media if isinstance(media, list) else media.get("media", media.get("items", []))
        msums = []
        for m in items:
            st, _, data = b.req("GET", f"/media/{m['id']}/file")
            msums.append({"id": m["id"], "title": m.get("title"), "status": st, "sha256": hashlib.sha256(data).hexdigest() if st == 200 else None})
        st, _, diff = b.req("GET", f"/api/prs/{pid}/diff")
        return {"pr": {k: pr.get(k) for k in ("id", "title", "headSha", "githubNumber", "state")},
                "comments": sorted([{"body": c["body"], "githubId": c.get("githubId")} for c in comments], key=lambda c: c["body"]),
                "walkthrough": {"mode": wt.get("mode"), "sections": [(s["title"], [h["hunkId"] for h in s["hunks"]]) for s in wt["sections"]]},
                "viewed": sorted(wt.get("viewed") or []), "media": msums,
                "diff_status": st, "diff_sha256": hashlib.sha256(diff).hexdigest() if st == 200 else None}

    def phase_backup(self):
        A = self.projects["a"]
        # Online SQLite snapshot (safe while running), copied out of the container.
        self.compose(A, self.env_a, "exec", "-T", "unbottle", "unbottle-server", "backup", "/data/rehearsal-snapshot.db")
        self.snapshot = os.path.join(self.scratch, "snapshot.db")
        cid = self.compose(A, self.env_a, "ps", "-q", "unbottle").stdout.strip()
        with open(os.open(self.snapshot, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "wb") as f:
            f.write(self.sh("docker", "exec", cid, "cat", "/data/rehearsal-snapshot.db", input=b"").stdout)
        self.compose(A, self.env_a, "exec", "-T", "unbottle", "rm", "/data/rehearsal-snapshot.db")
        con = sqlite3.connect(f"file:{self.snapshot}?mode=ro", uri=True)
        self.check("online snapshot is a consistent database", con.execute("PRAGMA integrity_check").fetchone()[0] == "ok",
                   user_version=con.execute("PRAGMA user_version").fetchone()[0])
        con.close()
        time.sleep(3)  # let Litestream ship the latest WAL frames
        ops = [sys.executable, "-I", OPS, "--age", self.a.age]
        p = self.sh(*ops, "backup", "--project", A, "--recipients", self.recipients, "--out", self.backups, check=False)
        running = self.compose(A, self.env_a, "ps", "--status", "running", "-q").stdout.split()
        self.check("backup refuses while services run, and leaves them running", p.returncode != 0 and "not stopped" in p.stderr and len(running) >= 4,
                   stderr=p.stderr.strip()[-300:], running=len(running))
        self.compose(A, self.env_a, "stop")
        p = self.sh(*ops, "preflight", "--project", A, "--env-file", self.env_a, "--secrets-dir", self.secrets_dir,
                    "--recipients", self.recipients, "--backup-dir", self.backups, "--json", check=False)
        self.write_json("preflight-a-stopped.json", json.loads(p.stdout))
        self.baseline_version = self.db_header_version(A)
        self.backup_jars = {name: [copy.copy(c) for c in b.jar] for name, b in self.browsers.items()}
        p = self.sh(*ops, "backup", "--project", A, "--recipients", self.recipients, "--out", self.backups,
                    "--env-file", self.env_a, "--secrets-dir", self.secrets_dir, "--sign-key", self.sign_key)
        res = json.loads(p.stdout)
        self.backup = res["backup"]
        with open(os.path.join(self.backup, "manifest.json")) as f:
            manifest = json.load(f)
        self.write_json("backup-manifest.json", manifest)
        modes = {n: oct(os.stat(os.path.join(self.backup, n)).st_mode & 0o777) for n in os.listdir(self.backup)}
        self.check("cold encrypted backup written (private modes, signed)", oct(os.stat(self.backup).st_mode & 0o777) == "0o700"
                   and set(modes.values()) == {"0o600"} and res["signed"], files=modes,
                   schema=next(e for e in manifest["archives"] if e["role"] == "data")["database"])
        p = self.sh(*ops, "verify", "--backup", self.backup, "--identity", self.identity, "--allowed-signers", self.allowed, "--signer", "backups@rehearsal")
        self.check("backup verifies (signature, hashes, authenticated decryption)", json.loads(p.stdout)["decryption_verified"])
        blob = b"".join(open(os.path.join(self.backup, n), "rb").read() for n in os.listdir(self.backup))
        leaked = [s for s in self.secrets if s and s.encode() in blob] + ([self.marker] if self.marker.encode() in blob else [])
        self.check("no plaintext secrets or review content in the backup files", not leaked, leaked=len(leaked))
        # Pin database-only replication recovery to this backup point, before the
        # original writes/revocations resume. Restoring the latest replica instead
        # would include those later native revocations and miss the lost-grant case.
        self.recovery_timestamp = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        self.event("replication recovery point", "info", timestamp=self.recovery_timestamp)

    def phase_upgrade(self):
        A = self.projects["a"]
        self.env_a = self.env_file("a-final", self.env_text(A, self.final))
        self.gh("POST", "/_fake/down?on=false")
        self.compose(A, self.env_a, "up", "-d")
        self.wait_ready(A, self.env_a)
        alice = self.browsers["alice"]
        st, me = alice.me()
        self.check("session survives the upgrade", st == 200)
        self.wait("queued comment delivered by the upgraded original", lambda: all(c.get("githubId") for c in alice.api("GET", f"/api/prs/{self.pid}/comments")[1]), timeout=120)
        after = self.capture(alice)
        self.check("upgrade keeps review content", self.same_content(self.expected, after), diff=self.content_diff(self.expected, after))
        if self.a.native_grant_proof:
            alice.api("DELETE", f"/api/repos/recovery-native/access/grants/{self.carol_id}")
            st, _ = self.browsers["carol"].api("GET", f"/api/prs/{self.native_pid}", expect=None)
            self.check("native grant revoked on the original after backup", st == 404, status=st)
        self.gh("POST", "/_fake/permission?repo=fixture%2Fproject&login=carol&perm=")
        alice.api("POST", f"/api/prs/{self.pid}/comments", {"body": f"[{self.marker}] alice after backup"})
        self.wait("post-backup comment delivered", lambda: all(c.get("githubId") for c in alice.api("GET", f"/api/prs/{self.pid}/comments")[1]), timeout=90)
        # Revocation after the backup: the restored database still lists Bob as a member.
        self.workos_fake("/_fake/membership?user=user_bob&org=org_acme01&status=deleted")
        self.compose(A, self.env_a, "restart", "unbottle")
        self.wait_ready(A, self.env_a)
        self.check("restart keeps sessions and content", alice.me()[0] == 200 and len(alice.api("GET", f"/api/prs/{self.pid}/comments")[1]) == 4)
        # Restart clears the ordinary in-process permission cache. The restored
        # copies below separately prove that persisted grants cannot bypass a
        # fresh GitHub refusal after prepare-recovery.
        st, _ = self.browsers["carol"].api("GET", f"/api/prs/{self.pid}", expect=None)
        self.check("GitHub repository permission revoked on the original after backup", st == 404, status=st)
        self.wait_healthy(A, self.env_a)
        self.compose(A, self.env_a, "stop")
        self.final_version = self.db_header_version(A)
        self.check("schema migrated by the final image", self.final_version >= self.baseline_version,
                   baseline=self.baseline_version, final=self.final_version)
        self.collect_logs(A, self.env_a)
        # Rewrite history at the source: the PR's pinned head now exists only in mirrors.
        script = ("set -e; cd /fixture/source; export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*' GIT_AUTHOR_NAME=F GIT_AUTHOR_EMAIL=f@x.invalid GIT_COMMITTER_NAME=F GIT_COMMITTER_EMAIL=f@x.invalid; "
                  "git checkout -q feature/greeting; echo '// rewritten' >> greeting.go; git commit -qa --amend -m rewritten; "
                  "git checkout -q main; git reflog expire --expire=now --all; git gc -q --prune=now; "
                  f"chown -R 10001:10001 .; if git cat-file -e {self.head}^{{commit}} 2>/dev/null; then echo still-there; else echo gone; fi")
        out = self.in_volume(self.source_vol, script, image=self.final, mount="/fixture/source").stdout.strip()
        self.check("pinned head removed from the source by a force-push", out.endswith("gone"))

    def phase_disaster(self):
        # GitHub changes while every Unbottle is down: the webhook can't be delivered.
        self.gh("POST", f"/api/v3/repos/fixture/project/issues/{self.expected['pr']['githubNumber']}/comments",
                {"body": f"[{self.marker}] dave on GitHub while Unbottle was down"}, token="tok-dave")
        b = self.browser("webhook")
        try:
            st = b.req("POST", "/webhooks/github", b"{}", {"X-GitHub-Event": "issue_comment"}, timeout=5)[0]
        except OSError as e:
            st = type(e).__name__
        self.check("webhook delivery during the outage fails (missed)", st != 200 and st != 202, result=st)

    def same_content(self, exp, got):
        return not self.content_diff(exp, got)

    def content_diff(self, exp, got):
        d = {}
        for k in ("pr", "walkthrough", "viewed", "diff_sha256"):
            if exp[k] != got[k]:
                d[k] = {"expected": exp[k], "got": got[k]}
        eb = [c["body"] for c in exp["comments"]]
        gb = [c["body"] for c in got["comments"]]
        missing = [b for b in eb if b not in gb]
        if missing:
            d["comments_missing"] = missing
        em = [(m["title"], m["sha256"]) for m in exp["media"]]
        gm = [(m["title"], m["sha256"]) for m in got["media"]]
        if em != gm:
            d["media"] = {"expected": em, "got": gm}
        return d

    def restored_secrets_dir(self, config_out, name):
        """Secrets come back owner-only for the operator; give them back to the service user
        (the step the restore report asks for)."""
        d = os.path.join(self.scratch, name)
        os.mkdir(d, 0o700)
        src = os.path.join(config_out, "deploy", "secrets")
        for n in os.listdir(src):
            shutil.copyfile(os.path.join(src, n), os.path.join(d, n))
        self.service_own(d)
        return d

    def phase_full_restore(self):
        R = self.projects["r"]
        ops = [sys.executable, "-I", OPS, "--age", self.a.age]
        cfg = os.path.join(self.scratch, "restored-config")
        report = os.path.join(self.evidence, "restore-report.json")
        self.sh(*ops, "restore", "--backup", self.backup, "--identity", self.identity, "--allowed-signers", self.allowed,
                "--signer", "backups@rehearsal", "--target-project", R, "--config-out", cfg, "--label", f"{LABEL}={self.run}", "--report", report)
        with open(report) as f:
            rep = json.load(f)
        self.check("encrypted full backup restored into new volumes", rep["signature_verified"] and len(rep["volumes"]) == 2,
                   volumes={k: v["contents"]["entries"] for k, v in rep["volumes"].items()})
        with open(os.path.join(cfg, "deploy", ".env")) as f:
            env = f.read()
        self.check("restored configuration matches the original", env == self.env_text(self.projects["a"], self.a.baseline_image))
        sec = self.restored_secrets_dir(cfg, "restored-secrets")
        env = re.sub(r"(?m)^REHEARSAL_SECRETS_DIR=.*$", f"REHEARSAL_SECRETS_DIR={sec}", env)
        env = re.sub(r"(?m)^UNBOTTLE_IMAGE=.*$", f"UNBOTTLE_IMAGE={self.final}", env)
        env = re.sub(r"(?m)^UNBOTTLE_HTTP_BIND=.*$", f"UNBOTTLE_HTTP_BIND=127.0.0.1:{self.ports['r']}", env)
        self.env_r = self.env_file("r", env)
        self.recovery_control()
        self.prepare_recovery(R, self.env_r)
        self.compose(R, self.env_r, "up", "-d")
        self.wait_ready(R, self.env_r)
        probe = self.saved_browser("bob-prepared", "bob")
        st, _ = probe.me()
        self.check("prepared restore refuses cached identity while WorkOS is down", st == 503, status=st)
        self.workos_fake("/_fake/down?on=false")
        self.verify_instance(R, self.env_r, full=True)

    def saved_browser(self, name, member):
        b = self.browser(name)
        for cookie in self.backup_jars[member]:
            b.jar.set_cookie(copy.copy(cookie))
        return b

    def recovery_control(self):
        """A separate, disposable copy isolates prepare-recovery's effect. The actual
        restored project is never started until preparation has cleared freshness.
        Keep the production default five-minute recheck; the control must still be
        inside that window, otherwise it fails instead of weakening the assertion.
        """
        C, R = self.projects["c"], self.projects["r"]
        vol = self.volume(C, "unbottle-data")
        self.sh("docker", "volume", "create", "--label", f"com.docker.compose.project={C}",
                "--label", "com.docker.compose.volume=unbottle-data", "--label", f"{LABEL}={self.run}", vol)
        self.sh("docker", "run", "--rm", "--network", "none", "--label", f"{LABEL}={self.run}",
                "-v", f"{self.volume(R, 'unbottle-data')}:/source:ro", "-v", f"{vol}:/dest", HELPER,
                "sh", "-c", "set -e; cd /source; tar cf - . | tar xf - -C /dest")
        self.env_c = self.env_file("c", self.env_text(C, self.final))
        self.workos_fake("/_fake/down?on=true")
        self.gh("POST", "/_fake/down?on=true")
        self.compose(C, self.env_c, "up", "-d")
        self.wait_ready(C, self.env_c)
        st, _ = self.saved_browser("bob-unprepared-control", "bob").me()
        self.check("unprepared control accepts the cached identity inside the default recheck window", st == 200, status=st,
                   note="separate synthetic control only; actual restore remains stopped")
        self.compose(C, self.env_c, "stop")
        self.collect_logs(C, self.env_c)
        self.compose(C, self.env_c, "down", "-v", "--remove-orphans")
        self.gh("POST", "/_fake/down?on=false")

    def prepare_recovery(self, project, env):
        p = self.compose(project, env, "run", "--rm", "--no-deps", "-T", "unbottle", "unbottle-server",
                         "prepare-recovery", "--confirm-restored-copy")
        self.check(f"{project}: restored access freshness cleared offline", "Recovery prepared:" in p.stdout)
        for name, b in self.browsers.items():
            b.jar.clear()
            for cookie in self.backup_jars[name]:
                b.jar.set_cookie(copy.copy(cookie))
            b.csrf = None

    def verify_instance(self, project, env, full):
        alice, bob, nina, carol = (self.browsers[n] for n in ("alice", "bob", "nina", "carol"))
        st, _ = bob.me()
        self.check(f"{project}: revoked user request after restore refused", st == 401, status=st)
        st, me = alice.me()
        # Upstream refresh tokens rotate. The original instance may have consumed
        # the token in this backup; recovery must not bypass that refusal.
        self.check(f"{project}: restored allowed cookie accepted or requires fresh sign-in", st in (200, 401), status=st)
        if st == 401:
            self.workos_sign_in(alice, "user_alice")
        self.check(f"{project}: allowed user signs in after restore", alice.me()[0] == 200)
        st, repos = alice.api("GET", "/api/repos")
        self.check(f"{project}: repository access re-verified with restored GitHub link", any(r.get("name") == "project" for r in repos))
        got = self.capture(alice)
        diff = self.content_diff(self.expected, got)
        if full:
            self.check(f"{project}: PR, comments, walkthrough, viewed state, media and pinned diff survive", not diff, diff=diff)
        else:
            self.event(f"{project}: content compared with the pre-backup state", "info", differences=diff)
            self.check(f"{project}: review comments survive", "comments_missing" not in diff, diff=diff.get("comments_missing"))
        # Bob was removed from the organization after the backup: his restored session must not keep access.
        st, _, body = self.workos_sign_in(self.browser("bob-again"), "user_bob")
        self.check(f"{project}: revoked user cannot sign in again", st == 403, status=st)
        st, _, body = self.workos_sign_in(self.browser("nina-again"), "user_nina")
        self.check(f"{project}: non-member still refused", st == 403)
        st, _, _ = self.workos_sign_in(carol, "user_carol")
        self.check(f"{project}: claimed account still signs in", st == 200 and carol.me()[0] == 200)
        st, _ = carol.api("GET", f"/api/prs/{self.pid}", expect=None)
        self.check(f"{project}: restored GitHub access rechecked and revoked permission refused", st == 404, status=st)
        if self.a.native_grant_proof:
            st, pr = carol.api("GET", f"/api/prs/{self.native_pid}")
            self.check(f"{project}: native grant revoked after backup returns on restore", st == 200,
                       note="prepare-recovery preserves native grants; operator review is required")
            if full:
                st, _, diff = carol.req("GET", f"/api/prs/{self.native_pid}/diff")
                restored = {"headSha": pr["headSha"], "baseSha": pr["baseSha"], "diff": hashlib.sha256(diff).hexdigest()}
                self.check(f"{project}: native branches and diff survive full restore", st == 200 and restored == self.native_expected)
            alice.api("DELETE", f"/api/repos/recovery-native/access/grants/{self.carol_id}")
            pr_st, _ = carol.api("GET", f"/api/prs/{self.native_pid}", expect=None)
            diff_st, _, _ = carol.req("GET", f"/api/prs/{self.native_pid}/diff")
            self.check(f"{project}: replaying native revocation removes restored access", pr_st == 404 and diff_st == 404,
                       pr_status=pr_st, diff_status=diff_st)
        # Queued work and reconciliation: nothing duplicated on GitHub, nothing lost locally.
        n = self.expected["pr"]["githubNumber"]

        def settled():
            st, comments = alice.api("GET", f"/api/prs/{self.pid}/comments")
            bodies = [c["body"] for c in comments]
            return comments if any("dave on GitHub" in b for b in bodies) and all(c.get("githubId") for c in comments) else None
        comments = self.wait(f"{project}: missed GitHub change reconciled by polling", settled, timeout=120, every=3)
        time.sleep(20)  # one more pull interval: anything that would duplicate has had its chance
        st, comments = alice.api("GET", f"/api/prs/{self.pid}/comments")
        remote = self.gh("GET", f"/api/v3/repos/fixture/project/issues/{n}/comments", token="tok-alice")
        counts = {k: (sum(k in c["body"] for c in comments), sum(k in (c.get("body") or "") for c in remote))
                  for k in ("alice before backup", "bob before backup", "queued at backup time", "alice after backup", "dave on GitHub")}
        self.event(f"{project}: comment counts (local, GitHub)", "info", counts=counts)
        self.check(f"{project}: no duplicates on GitHub after replaying queued work", all(r == 1 for _, r in counts.values()), counts=counts)
        self.check(f"{project}: no duplicates locally", all(l <= 1 for l, _ in counts.values()), counts=counts)
        lost = [k for k, (l, _) in counts.items() if l == 0]
        self.event(f"{project}: RPO", "info", note="unsynced local work after the restore point is lost; GitHub-held work is re-imported",
                   missing_locally=lost)
        # Webhooks: authenticated with the restored secret, forged ones refused.
        payload = json.dumps({"zen": "rehearsal", "hook_id": 1}).encode()
        sig = "sha256=" + __import__("hmac").new(self.webhook_secret.encode(), payload, hashlib.sha256).hexdigest()
        b = self.browser("webhook")
        good = b.req("POST", "/webhooks/github", payload, {"X-GitHub-Event": "ping", "X-Hub-Signature-256": sig, "Content-Type": "application/json"})[0]
        bad = b.req("POST", "/webhooks/github", payload, {"X-GitHub-Event": "ping", "X-Hub-Signature-256": "sha256=" + "0" * 64, "Content-Type": "application/json"})[0]
        self.check(f"{project}: signed webhook accepted, forged webhook refused", good in (200, 202, 204) and bad in (401, 403), good=good, bad=bad)
        # Deployment shape: MinIO private, Unbottle on loopback, healthy, survives restart.
        minio = self.compose(project, env, "ps", "-q", "minio").stdout.strip()
        ports = self.sh("docker", "port", minio, check=False).stdout.strip()
        self.check(f"{project}: MinIO has no published port", ports == "", ports=ports)
        self.compose(project, env, "restart", "unbottle")
        self.wait_ready(project, env)
        self.wait_healthy(project, env)
        self.check(f"{project}: healthy and serving after restart", alice.me()[0] == 200)
        if full:
            ops = [sys.executable, "-I", OPS, "--age", self.a.age]
            p = self.sh(*ops, "preflight", "--project", project, "--env-file", env, "--secrets-dir", self.secrets_dir,
                        "--recipients", self.recipients, "--json",
                        *(["--accept-unencrypted-storage"] if self.a.accept_unencrypted_storage else []), check=False)
            pf = json.loads(p.stdout)
            self.write_json(f"preflight-{project}.json", pf)
            self.check(f"{project}: preflight passes on the restored deployment", pf["ok"],
                       failed=[c for c in pf["checks"] if c["status"] == "fail"])
            lite = self.compose(project, env, "logs", "--no-color", "litestream", check=False).stdout
            self.event(f"{project}: Litestream after restore", "info", errors=[l for l in lite.splitlines() if "level=ERROR" in l or "error" in l.lower()][-5:])
        self.compose(project, env, "stop")
        self.collect_logs(project, env)

    def phase_litestream_restore(self):
        A, L = self.projects["a"], self.projects["l"]
        self.compose(A, self.env_a, "up", "-d", "--wait", "minio")
        vol = self.volume(L, "unbottle-data")
        self.sh("docker", "volume", "create", "--label", f"com.docker.compose.project={L}", "--label", "com.docker.compose.volume=unbottle-data",
                "--label", f"{LABEL}={self.run}", vol)
        self.in_volume(vol, "chown 10001:10001 /v && chmod 700 /v")
        cfg = os.path.join(self.scratch, "litestream.yml")
        self.write_private(cfg, "dbs:\n  - path: /data/unbottle.db\n    replica:\n      url: ${LITESTREAM_REPLICA_URL}\n      endpoint: ${LITESTREAM_ENDPOINT}\n      region: ${LITESTREAM_REGION}\n", 0o644)
        envf = os.path.join(self.scratch, "litestream.env")
        self.write_private(envf, f"LITESTREAM_REPLICA_URL=s3://unbottle/litestream/unbottle.db\nLITESTREAM_ENDPOINT=http://minio:9000\nLITESTREAM_REGION=us-east-1\n"
                                 f"LITESTREAM_ACCESS_KEY_ID=unbottle\nLITESTREAM_SECRET_ACCESS_KEY={self.s3_secret}\n")
        p = self.sh("docker", "run", "--rm", "--label", f"{LABEL}={self.run}", "--network", f"{A}_default", "--user", "10001:10001",
                    "--env-file", envf, "-v", f"{vol}:/data", "-v", f"{cfg}:/etc/litestream.yml:ro", LITESTREAM_IMAGE,
                    "restore", "-config", "/etc/litestream.yml", "-timestamp", self.recovery_timestamp,
                    "-o", "/data/unbottle.db", "/data/unbottle.db", check=False)
        self.compose(A, self.env_a, "stop", "minio")
        self.check("Litestream restore into a new volume", p.returncode == 0, output=self.redact((p.stdout + p.stderr)[-600:]))
        self.offline_db_check(L, "Litestream")
        self.start_db_only(L)

    def phase_snapshot_restore(self):
        S = self.projects["s"]
        vol = self.volume(S, "unbottle-data")
        self.sh("docker", "volume", "create", "--label", f"com.docker.compose.project={S}", "--label", "com.docker.compose.volume=unbottle-data",
                "--label", f"{LABEL}={self.run}", vol)
        with open(self.snapshot, "rb") as f:
            self.in_volume(vol, "cat > /v/unbottle.db && chown -R 10001:10001 /v && chmod 700 /v && chmod 600 /v/unbottle.db", stdin=f.read())
        self.offline_db_check(S, "snapshot")
        self.start_db_only(S)

    def offline_db_check(self, project, kind):
        vol = self.volume(project, "unbottle-data")
        p = self.sh("docker", "run", "--rm", "--label", f"{LABEL}={self.run}", "--network", "none", "-v", f"{vol}:/data", self.final, "unbottle-server", "tenants", check=False)
        self.event(f"{kind} restore: tenants (offline)", "info", output=p.stdout + p.stderr[-300:])
        copy = os.path.join(self.scratch, f"{project}-check.db")
        with open(os.open(copy, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "wb") as f:
            f.write(self.in_volume(vol, "cat /v/unbottle.db", ro=True, stdin=b"").stdout)
        con = sqlite3.connect(f"file:{copy}?mode=ro", uri=True)
        ok = con.execute("PRAGMA integrity_check").fetchone()[0]
        n = con.execute("SELECT COUNT(*) FROM comments WHERE body LIKE ?", (f"%{self.marker}%",)).fetchone()[0]
        v = con.execute("PRAGMA user_version").fetchone()[0]
        con.close()
        os.unlink(copy)
        self.check(f"{kind} restore: database intact with review comments", ok == "ok" and p.returncode == 0 and n >= 3,
                   user_version=v, rehearsal_comments=n)

    def start_db_only(self, project):
        """Starts a database-only restore with an empty MinIO: sign-in and comments survive;
        media and history that only the mirrors held do not (documented limitation)."""
        env = self.env_text(project, self.final)
        envf = self.env_file(project, env)
        self.prepare_recovery(project, envf)
        self.compose(project, envf, "up", "-d")
        self.wait_ready(project, envf)
        self.verify_instance(project, envf, full=False)

    def phase_refusals(self):
        base = ["docker", "run", "--rm", "--label", f"{LABEL}={self.run}", "--network", "none", "-e", "UNBOTTLE_SECRET=" + self.app_secret]
        cases = {
            "incomplete WorkOS configuration": (["-e", "UNBOTTLE_AUTH_MODE=workos", "-e", "UNBOTTLE_PUBLIC_URL=https://u.example"], "WorkOS mode is incomplete"),
            "WorkOS without https public URL": (["-e", "UNBOTTLE_AUTH_MODE=workos", "-e", "UNBOTTLE_PUBLIC_URL=http://u.example", "-e", "UNBOTTLE_WORKOS_API_KEY=x",
                                                 "-e", "UNBOTTLE_WORKOS_CLIENT_ID=c", "-e", "UNBOTTLE_WORKOS_TENANTS=acme=org_1"], "https://"),
            "GitHub-only sign-in on a public address": (["-e", "UNBOTTLE_GITHUB_CLIENT_ID=x", "-e", "UNBOTTLE_GITHUB_CLIENT_SECRET=y"], "compatibility mode"),
            "dev mode on a public address": (["-e", "UNBOTTLE_AUTH_MODE=dev"], "loopback"),
            "unreadable *_FILE secret": (["-e", "UNBOTTLE_AUTH_MODE=workos", "-e", "UNBOTTLE_WORKOS_API_KEY_FILE=/run/secrets/missing"], "UNBOTTLE_WORKOS_API_KEY_FILE"),
        }
        for name, (extra, want) in cases.items():
            p = self.sh(*base, *extra, self.final, check=False, timeout=60)
            self.check(f"start-up refused: {name}", p.returncode != 0 and want in p.stderr, exit=p.returncode, message=self.redact(p.stderr.strip()[-240:]))

    # --- cleanup ---

    def cleanup(self):
        envs = {self.projects["a"]: getattr(self, "env_a", None), self.projects["r"]: getattr(self, "env_r", None),
                self.projects["c"]: getattr(self, "env_c", None)}
        for k in ("l", "s"):
            p = os.path.join(self.scratch, f"{self.projects[k]}.env")
            envs[self.projects[k]] = p if os.path.exists(p) else None
        for project, env in envs.items():
            if env and os.path.exists(env):
                self.compose(project, env, "down", "-v", "--remove-orphans", check=False)
        if getattr(self, "head", None):
            self.fx_compose("down", "-v", "--remove-orphans")
        ids = self.sh("docker", "ps", "-aq", "--filter", f"label={LABEL}={self.run}", check=False).stdout.split()
        ids += self.sh("docker", "ps", "-aq", "--filter", f"label=io.unbottle.ops.run", "--filter", f"label={LABEL}={self.run}", check=False).stdout.split()
        if ids:
            self.sh("docker", "rm", "-f", *set(ids), check=False)
        for flt in (f"label={LABEL}={self.run}", f"label=com.docker.compose.project={self.projects['r']}"):
            vols = self.sh("docker", "volume", "ls", "-q", "--filter", flt, check=False).stdout.split()
            if vols:
                self.sh("docker", "volume", "rm", "-f", *vols, check=False)
        for p in self.projects.values():
            self.sh("docker", "network", "rm", f"{p}_default", check=False)
        self.sh("docker", "network", "rm", self.fx_net, check=False)
        self.sh("docker", "image", "rm", self.fixtures_image, check=False)
        left = {
            "containers": self.sh("docker", "ps", "-aq", "--filter", f"label={LABEL}={self.run}", check=False).stdout.split(),
            "volumes": self.sh("docker", "volume", "ls", "-q", "--filter", f"name={self.run}", check=False).stdout.split(),
            "networks": self.sh("docker", "network", "ls", "-q", "--filter", f"name={self.run}", check=False).stdout.split(),
            "images": self.sh("docker", "images", "-q", self.fixtures_image, check=False).stdout.split(),
        }
        if not self.a.keep_scratch:
            for n in ("secrets", "restored-secrets"):
                self.reclaim(os.path.join(self.scratch, n))
            shutil.rmtree(self.scratch)
        left["scratch_removed"] = not os.path.exists(self.scratch)
        return left

    def scan_evidence(self):
        hits = []
        for root, _, files in os.walk(self.evidence):
            for n in files:
                with open(os.path.join(root, n), "rb") as f:
                    data = f.read()
                hits += [n for s in self.secrets if s and s.encode() in data]
        return hits

    def main(self):
        ok, err = False, None
        phases = [self.prepare, self.build_fixtures, self.phase_baseline, self.phase_seed, self.phase_backup,
                  self.phase_upgrade, self.phase_disaster, self.phase_full_restore, self.phase_litestream_restore,
                  self.phase_snapshot_restore, self.phase_refusals]
        try:
            for ph in phases:
                self.event(ph.__name__, "start")
                ph()
            ok = True
        except Exception as e:  # noqa: BLE001 - recorded in the evidence
            err = self.redact(f"{type(e).__name__}: {e}\n{traceback.format_exc()[-2000:]}")
            self.event("error", "fail", error=err)
            for project in self.projects.values():
                env = {self.projects["a"]: getattr(self, "env_a", None), self.projects["r"]: getattr(self, "env_r", None),
                       self.projects["c"]: getattr(self, "env_c", None)}.get(project) \
                    or os.path.join(self.scratch, f"{project}.env")
                if os.path.exists(env):
                    try:
                        self.collect_logs(project, env)
                    except Exception:  # noqa: BLE001 - best effort
                        pass
        finally:
            left = {} if self.a.keep else self.cleanup()
            self.events.close()
            summary = {"run": self.run, "ok": ok, "error": err, "images": getattr(self, "images", {}),
                       "upgrade": {"baseline_user_version": getattr(self, "baseline_version", None), "final_user_version": getattr(self, "final_version", None),
                                   "final_image": self.final, "exercised": getattr(self, "images", {}).get(self.a.baseline_image) != getattr(self, "images", {}).get(self.final)},
                       "native_grant_proof": self.a.native_grant_proof, "replication_recovery_point": getattr(self, "recovery_timestamp", None),
                       "passed": sum(r["status"] == "pass" for r in self.results), "failed": sum(r["status"] == "fail" for r in self.results),
                       "findings": [r for r in self.results if r["status"] == "finding"], "cleanup": left}
            hits = self.scan_evidence()
            summary["secret_scan"] = "clean" if not hits else f"SECRETS FOUND in {sorted(set(hits))}"
            self.write_json("summary.json", summary)
            print(json.dumps({k: summary[k] for k in ("run", "ok", "error", "passed", "failed", "secret_scan", "cleanup")}, indent=2))
        return 0 if ok and not hits else 1


def main():
    ap = argparse.ArgumentParser(description="Unbottle deployment/upgrade/recovery rehearsal (isolated, synthetic)")
    ap.add_argument("--baseline-image", required=True, help="image the original deployment starts on (e.g. the previous release)")
    ap.add_argument("--final-image", help="image to upgrade to and restore with (default: the baseline image; upgrade then not exercised)")
    ap.add_argument("--fixtures-context", default=REPO, help="source tree to build the WorkOS/GitHub fakes from (default: this repository)")
    ap.add_argument("--age", required=True, help="age binary (v1.3.2); age-keygen must be beside it")
    ap.add_argument("--scratch", default=os.environ.get("TMPDIR") or os.path.expanduser("~/.cache"), help="disk-backed scratch root")
    ap.add_argument("--evidence", required=True, help="directory for the machine-readable evidence (no secrets)")
    ap.add_argument("--native-grant-proof", action="store_true", help="also prove post-backup native grant revocation recovery (requires native support in the baseline)")
    ap.add_argument("--accept-unencrypted-storage", action="store_true", help="pass --accept-unencrypted-storage to preflight on an unencrypted rehearsal host")
    ap.add_argument("--keep", action="store_true", help="leave containers/volumes for debugging (remove later by label)")
    ap.add_argument("--keep-scratch", action="store_true")
    a = ap.parse_args()
    a.age = os.path.abspath(a.age)
    return Rehearsal(a).main()


if __name__ == "__main__":
    sys.exit(main())
