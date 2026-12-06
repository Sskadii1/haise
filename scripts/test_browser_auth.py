#!/usr/bin/env python3
"""
HAISE P4B.1 Real Browser Authentication & SSE Regression Test Suite.

Runs 14 mandatory end-to-end tests in headless Google Chrome (via Playwright)
against real ephemeral TLS 1.3 `haise serve` control-plane instances using
synthetic temporary state and mock intelligence only.

Usage:
  python3 scripts/test_browser_auth.py [--haise-bin PATH] [--chrome-path PATH]
"""

import argparse
import json
import os
import shutil
import socket
import ssl
import subprocess
import sys
import tempfile
import time
import urllib.request
from pathlib import Path

from playwright.sync_api import sync_playwright


def find_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def find_chrome(explicit: str = "") -> str:
    if explicit and os.path.exists(explicit):
        return explicit
    for cand in ("/usr/bin/google-chrome", "/usr/bin/chromium", "/usr/bin/chromium-browser"):
        if os.path.exists(cand):
            return cand
    return ""


class EphemeralControlPlane:
    """Manages a real TLS 1.3 `haise serve` daemon in an isolated temp directory."""

    def __init__(self, haise_bin: str, work_dir: str, port: int, auth_token: str = "", local_workers: int = 0):
        self.haise_bin = haise_bin
        self.work_dir = work_dir
        self.cp_dir = os.path.join(work_dir, "cp")
        self.pki_dir = os.path.join(work_dir, "pki")
        self.port = port
        self.base_url = f"https://127.0.0.1:{port}"
        self.local_workers = local_workers
        self.explicit_token = auth_token
        self.proc = None
        self.pki = None
        self.token = ""

    def init_pki(self):
        os.makedirs(self.cp_dir, exist_ok=True)
        if not os.path.exists(os.path.join(self.pki_dir, "server.crt")):
            out = subprocess.check_output(
                [self.haise_bin, "pki", "generate", "--dir", self.pki_dir, "--hosts", "127.0.0.1,localhost"],
                stderr=subprocess.STDOUT,
            ).decode()
            self.pki = json.loads(out)
        else:
            self.pki = {
                "ca_cert": os.path.join(self.pki_dir, "ca.crt"),
                "server_cert": os.path.join(self.pki_dir, "server.crt"),
                "server_key": os.path.join(self.pki_dir, "server.key"),
            }

    def start(self, override_token: str = ""):
        self.init_pki()
        cmd = [
            self.haise_bin,
            "serve",
            "--listen",
            f"127.0.0.1:{self.port}",
            "--data-dir",
            self.cp_dir,
            "--workers",
            "1",
            "--local-workers",
            str(self.local_workers),
            "--node-role",
            "control_plane",
            "--node-name",
            "test-legion-cp",
            "--tls-cert",
            self.pki["server_cert"],
            "--tls-key",
            self.pki["server_key"],
        ]
        tok_arg = override_token or self.explicit_token
        if tok_arg:
            cmd.extend(["--auth-token", tok_arg])

        log_path = os.path.join(self.cp_dir, "cp.log")
        self._log_file = open(log_path, "ab")
        self.proc = subprocess.Popen(cmd, stdout=self._log_file, stderr=subprocess.STDOUT)

        if tok_arg:
            self.token = tok_arg
        else:
            tok_file = os.path.join(self.cp_dir, "auth.token")
            for _ in range(80):
                if os.path.exists(tok_file) and os.path.getsize(tok_file) > 0:
                    break
                time.sleep(0.05)
            self.token = Path(tok_file).read_text().strip()

        ssl_ctx = ssl.create_default_context(cafile=self.pki["ca_cert"])
        deadline = time.time() + 15.0
        while time.time() < deadline:
            if self.proc.poll() is not None:
                self._log_file.flush()
                raise RuntimeError(f"haise serve exited prematurely: {Path(log_path).read_text(errors='ignore')}")
            try:
                req = urllib.request.Request(
                    f"{self.base_url}/api/v1/health",
                    headers={"Authorization": f"Bearer {self.token}"},
                )
                with urllib.request.urlopen(req, context=ssl_ctx, timeout=2.0) as resp:
                    if resp.status == 200:
                        return
            except Exception:
                time.sleep(0.1)
        raise RuntimeError(f"Timed out waiting for {self.base_url}/api/v1/health")

    def stop(self):
        if self.proc is not None:
            if self.proc.poll() is None:
                self.proc.terminate()
                try:
                    self.proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    self.proc.kill()
                    self.proc.wait(timeout=5)
            self.proc = None
        if hasattr(self, "_log_file") and self._log_file:
            self._log_file.close()
            self._log_file = None

    def api_post(self, path: str, payload: dict) -> dict:
        ssl_ctx = ssl.create_default_context(cafile=self.pki["ca_cert"])
        data = json.dumps(payload).encode("utf-8")
        req = urllib.request.Request(
            f"{self.base_url}{path}",
            data=data,
            method="POST",
            headers={
                "Authorization": f"Bearer {self.token}",
                "Content-Type": "application/json",
            },
        )
        with urllib.request.urlopen(req, context=ssl_ctx, timeout=5.0) as resp:
            return json.loads(resp.read().decode("utf-8"))


class PageObserver:
    """Captures dialogs, page errors, console output, and network requests to enforce security invariants."""

    def __init__(self, page, forbidden_secrets=None):
        self.page = page
        self.secrets = [s for s in (forbidden_secrets or []) if s]
        self.dialogs = []
        self.page_errors = []
        self.console_messages = []
        self.api_requests = []
        self.sse_requests = []

        def on_dialog(d):
            self.dialogs.append((d.type, d.message))
            d.dismiss()

        def on_pageerror(err):
            self.page_errors.append(str(err))

        def on_console(msg):
            self.console_messages.append(msg.text)

        def on_request(req):
            url = req.url
            if "/api/v1/events" in url:
                self.sse_requests.append((req.method, url, dict(req.headers)))
            elif "/api/v1/" in url:
                self.api_requests.append((req.method, url, dict(req.headers)))

        page.on("dialog", on_dialog)
        page.on("pageerror", on_pageerror)
        page.on("console", on_console)
        page.on("request", on_request)

    def assert_invariants(self, check_dom=True):
        assert len(self.dialogs) == 0, f"Unexpected browser dialogs triggered: {self.dialogs}"
        assert len(self.page_errors) == 0, f"Uncaught page errors: {self.page_errors}"
        for _, url, _ in self.api_requests + self.sse_requests:
            assert "token=" not in url, f"Bearer token leaked in query string: {url}"
            for s in self.secrets:
                assert s not in url, f"Secret leaked in URL: {url}"
        for line in self.console_messages:
            for s in self.secrets:
                assert s not in line, "Secret leaked in browser console"
        if check_dom:
            body_text = self.page.locator("body").inner_text()
            for s in self.secrets:
                assert s not in body_text, "Secret leaked in visible DOM text"


def login_via_ui(page, token: str):
    page.locator("#authTokenInput").fill(token)
    page.locator("#btnAuthSubmit").click()


def wait_auth_state(page, expected: str, timeout_ms: int = 8000):
    page.wait_for_function(
        "(exp) => document.body.dataset.authState === exp",
        arg=expected,
        timeout=timeout_ms,
    )


def create_temp_git_repo(root: str) -> str:
    repo = os.path.join(root, "synth-repo")
    os.makedirs(repo, exist_ok=True)
    Path(os.path.join(repo, "README.md")).write_text("# synthetic\n")
    for cmd in (
        ["git", "-C", repo, "init", "-b", "main"],
        ["git", "-C", repo, "config", "user.name", "HAISE Test"],
        ["git", "-C", repo, "config", "user.email", "haise-test@example.com"],
        ["git", "-C", repo, "add", "."],
        ["git", "-C", repo, "commit", "-m", "init"],
    ):
        subprocess.run(cmd, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    return repo


def run_suite(haise_bin: str, chrome_path: str):
    results = []

    def record(name, fn):
        t0 = time.monotonic()
        try:
            fn()
            dt = (time.monotonic() - t0) * 1000.0
            print(f"[PASS] {name} ({dt:.0f} ms)")
            results.append((name, True, ""))
        except Exception as e:
            dt = (time.monotonic() - t0) * 1000.0
            print(f"[FAIL] {name} ({dt:.0f} ms): {e}", file=sys.stderr)
            results.append((name, False, str(e)))

    with tempfile.TemporaryDirectory(prefix="haise-p4b1-browser-") as root:
        port = find_free_port()
        cp = EphemeralControlPlane(haise_bin, root, port, local_workers=0)
        cp.start()

        with sync_playwright() as p:
            launch_kwargs = {"headless": True}
            if chrome_path:
                launch_kwargs["executable_path"] = chrome_path
            browser = p.chromium.launch(**launch_kwargs)

            def new_ctx(ignore_https=True, viewport=None):
                kw = {"ignore_https_errors": ignore_https}
                if viewport:
                    kw["viewport"] = viewport
                return browser.new_context(**kw)

            # 1. First visit without credentials
            def test_01_first_visit_without_credentials():
                ctx = new_ctx()
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [cp.token])
                    page.goto(cp.base_url + "/", wait_until="networkidle")
                    page.wait_for_timeout(400)
                    wait_auth_state(page, "UNAUTHENTICATED")
                    assert page.locator("#authGate").is_visible()
                    assert not page.locator("#dashboardMain").is_visible()
                    assert page.locator("#authTokenInput").get_attribute("type") == "password"
                    assert len(obs.api_requests) == 0, f"Unexpected pre-auth API calls: {obs.api_requests}"
                    assert len(obs.sse_requests) == 0, f"Unexpected pre-auth SSE calls: {obs.sse_requests}"
                    assert page.locator("#sseBadge").text_content() == "SSE: Paused"
                    obs.assert_invariants()
                finally:
                    ctx.close()

            # 2. Successful authentication with a valid token
            def test_02_successful_auth_valid_token():
                ctx = new_ctx()
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [cp.token])
                    page.goto(cp.base_url + "/", wait_until="networkidle")
                    login_via_ui(page, cp.token)
                    wait_auth_state(page, "AUTHENTICATED")
                    page.wait_for_function("() => document.getElementById('sseBadge').textContent === 'SSE: Connected'", timeout=8000)
                    assert not page.locator("#authGate").is_visible()
                    assert page.locator("#dashboardMain").is_visible()
                    assert page.locator("#btnLogout").is_visible()
                    assert "MB" in (page.locator("#rssBadge").text_content() or "")
                    # Must NOT persist in localStorage; uses tab-scoped sessionStorage only.
                    ls_tok = page.evaluate("() => localStorage.getItem('haise_token')")
                    ss_tok = page.evaluate("() => sessionStorage.getItem('haise_session_token')")
                    assert ls_tok is None, "Token must NOT be stored in localStorage"
                    assert ss_tok == cp.token, "Expected session token in sessionStorage"
                    assert len(obs.sse_requests) >= 1
                    assert obs.sse_requests[0][2].get("authorization", "").startswith("Bearer ")
                    obs.assert_invariants()
                finally:
                    ctx.close()

            # 3. Invalid token produces exactly one controlled login error
            def test_03_invalid_token_single_controlled_error():
                bad_tok = "invalid_test_token_0123456789abcdef0123456789abcdef"
                ctx = new_ctx()
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [cp.token, bad_tok])
                    page.goto(cp.base_url + "/", wait_until="networkidle")
                    login_via_ui(page, bad_tok)
                    wait_auth_state(page, "AUTH_ERROR")
                    page.wait_for_timeout(500)
                    health_calls = [r for r in obs.api_requests if "/api/v1/health" in r[1]]
                    assert len(health_calls) == 1, f"Expected exactly 1 health check on invalid token, got {len(health_calls)}"
                    assert len(obs.sse_requests) == 0, "SSE must not start on invalid token"
                    alert_txt = page.locator("#authMessage").text_content() or ""
                    assert "401" in alert_txt
                    assert page.locator("#authGate").is_visible()
                    assert not page.locator("#dashboardMain").is_visible()
                    obs.assert_invariants()
                finally:
                    ctx.close()

            # 4. Concurrent 401 responses do not create multiple login dialogs & unsafe mutation not replayed
            def test_04_concurrent_401_no_multiple_dialogs_and_no_unsafe_replay():
                ctx = new_ctx()
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [cp.token])
                    page.goto(cp.base_url + "/", wait_until="networkidle")
                    login_via_ui(page, cp.token)
                    wait_auth_state(page, "AUTHENTICATED")
                    page.wait_for_function("() => document.getElementById('sseBadge').textContent === 'SSE: Connected'", timeout=8000)

                    post_attempts = []
                    force_401 = {"active": True}

                    def intercept_api(route):
                        if route.request.method == "POST":
                            post_attempts.append(route.request.url)
                        if force_401["active"]:
                            route.fulfill(status=401, content_type="application/json", body='{"error":"revoked"}')
                        else:
                            route.continue_()

                    page.route("**/api/v1/**", intercept_api)

                    # Fire 5 concurrent reads + 1 unsafe POST mutation simultaneously while revoked
                    page.evaluate("""async () => {
                        await Promise.allSettled([
                            refreshHealth(),
                            refreshPool(),
                            refreshProjects(),
                            refreshNodes(),
                            refreshTasks(),
                            api('/api/v1/projects', {
                                method: 'POST',
                                body: JSON.stringify({name: 'should-not-replay', repo_path: '/tmp/nope'})
                            }),
                        ]);
                    }""")
                    wait_auth_state(page, "SESSION_EXPIRED")
                    page.wait_for_timeout(400)
                    assert page.locator("#authGate").count() == 1 and page.locator("#authGate").is_visible()
                    assert not page.locator("#dashboardMain").is_visible()
                    assert len(post_attempts) == 1, f"Expected single failed POST attempt, got {len(post_attempts)}"

                    # Re-authenticate cleanly and confirm unsafe POST is NOT automatically replayed
                    force_401["active"] = False
                    login_via_ui(page, cp.token)
                    wait_auth_state(page, "AUTHENTICATED")
                    page.wait_for_timeout(400)
                    assert len(post_attempts) == 1, f"Unsafe POST mutation was replayed after re-auth! count={len(post_attempts)}"
                    obs.assert_invariants()
                finally:
                    ctx.close()

            # 5. Reload after authentication
            def test_05_reload_after_authentication():
                ctx = new_ctx()
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [cp.token])
                    page.goto(cp.base_url + "/", wait_until="networkidle")
                    login_via_ui(page, cp.token)
                    wait_auth_state(page, "AUTHENTICATED")
                    page.reload(wait_until="domcontentloaded")
                    wait_auth_state(page, "AUTHENTICATED")
                    page.wait_for_function("() => document.getElementById('sseBadge').textContent === 'SSE: Connected'", timeout=8000)
                    assert not page.locator("#authGate").is_visible()
                    assert page.locator("#dashboardMain").is_visible()
                    obs.assert_invariants()
                finally:
                    ctx.close()

            # 6. Browser logout
            def test_06_browser_logout():
                ctx = new_ctx()
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [cp.token])
                    page.goto(cp.base_url + "/", wait_until="networkidle")
                    login_via_ui(page, cp.token)
                    wait_auth_state(page, "AUTHENTICATED")
                    page.locator("#btnLogout").click()
                    wait_auth_state(page, "UNAUTHENTICATED")
                    assert page.locator("#authGate").is_visible()
                    assert not page.locator("#dashboardMain").is_visible()
                    assert page.locator("#sseBadge").text_content() == "SSE: Paused"
                    assert page.evaluate("() => sessionStorage.getItem('haise_session_token')") is None
                    assert page.evaluate("() => localStorage.getItem('haise_token')") is None
                    # Reload must remain UNAUTHENTICATED and fire zero API calls
                    api_before = len(obs.api_requests)
                    page.reload(wait_until="networkidle")
                    page.wait_for_timeout(300)
                    wait_auth_state(page, "UNAUTHENTICATED")
                    assert len(obs.api_requests) == api_before
                    obs.assert_invariants()
                finally:
                    ctx.close()

            # 7. Expired or revoked operator credentials (real CP restart with rotated token)
            def test_07_expired_or_revoked_operator_credentials():
                rot_dir = os.path.join(root, "rot-cp")
                rot_port = find_free_port()
                tok_a = "a" * 64
                tok_b = "b" * 64
                cp2 = EphemeralControlPlane(haise_bin, rot_dir, rot_port, auth_token=tok_a, local_workers=0)
                cp2.start()
                ctx = new_ctx()
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [tok_a, tok_b])
                    page.goto(cp2.base_url + "/", wait_until="networkidle")
                    login_via_ui(page, tok_a)
                    wait_auth_state(page, "AUTHENTICATED")
                    page.wait_for_function("() => document.getElementById('sseBadge').textContent === 'SSE: Connected'", timeout=8000)

                    # Restart real CP on same port with rotated token B
                    cp2.stop()
                    cp2.start(override_token=tok_b)

                    # Trigger health poll or wait for SSE reconnect to observe 401
                    page.evaluate("() => refreshHealth()")
                    wait_auth_state(page, "SESSION_EXPIRED")
                    assert page.locator("#authGate").is_visible()
                    assert "401" in (page.locator("#authMessage").text_content() or "")

                    # Re-authenticate with rotated token B
                    login_via_ui(page, tok_b)
                    wait_auth_state(page, "AUTHENTICATED")
                    page.wait_for_function("() => document.getElementById('sseBadge').textContent === 'SSE: Connected'", timeout=8000)
                    obs.assert_invariants()
                finally:
                    ctx.close()
                    cp2.stop()

            # 8. Backend unavailable
            def test_08_backend_unavailable():
                ctx = new_ctx()
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [cp.token])
                    page.goto(cp.base_url + "/", wait_until="networkidle")
                    page.route("**/api/v1/health", lambda r: r.abort("connectionrefused"))
                    login_via_ui(page, cp.token)
                    wait_auth_state(page, "CONNECTION_ERROR")
                    msg = page.locator("#authMessage").text_content() or ""
                    assert "Connection failed" in msg
                    assert page.locator("#authGate").is_visible()
                    assert len(obs.sse_requests) == 0

                    # Restore backend and verify clean recovery on retry
                    page.unroute("**/api/v1/health")
                    login_via_ui(page, cp.token)
                    wait_auth_state(page, "AUTHENTICATED")
                    obs.assert_invariants()
                finally:
                    ctx.close()

            # 9. TLS failure (strict Chrome cert validation rejects untrusted self-signed CA + UI TLS classification)
            def test_09_tls_failure():
                ctx_strict = new_ctx(ignore_https=False)
                try:
                    page = ctx_strict.new_page()
                    tls_rejected = False
                    err_text = ""
                    try:
                        page.goto(cp.base_url + "/", timeout=5000)
                    except Exception as exc:
                        tls_rejected = True
                        err_text = str(exc)
                    assert tls_rejected, "Expected Chrome without trusted CA to reject self-signed TLS handshake"
                    assert "ERR_CERT" in err_text or "CERT" in err_text.upper(), f"Unexpected TLS error: {err_text}"
                finally:
                    ctx_strict.close()

                # Also verify UI classifies fetch-level TLS handshake failure as CONNECTION_ERROR with TLS guidance
                ctx = new_ctx(ignore_https=True)
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [cp.token])
                    page.goto(cp.base_url + "/", wait_until="networkidle")
                    page.route("**/api/v1/health", lambda r: r.abort("failed"))
                    login_via_ui(page, cp.token)
                    wait_auth_state(page, "CONNECTION_ERROR")
                    msg = page.locator("#authMessage").text_content() or ""
                    assert "TLS" in msg or "ca.crt" in msg
                    obs.assert_invariants()
                finally:
                    ctx.close()

            # 10. SSE connection, reconnection with Last-Event-ID, and deduplication
            def test_10_sse_connection_reconnection_and_dedup():
                sse_dir = os.path.join(root, "sse-cp")
                sse_port = find_free_port()
                cp_sse = EphemeralControlPlane(haise_bin, sse_dir, sse_port, local_workers=0)
                cp_sse.start()
                repo = create_temp_git_repo(sse_dir)
                ctx = new_ctx()
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [cp_sse.token])
                    page.goto(cp_sse.base_url + "/", wait_until="networkidle")
                    login_via_ui(page, cp_sse.token)
                    wait_auth_state(page, "AUTHENTICATED")
                    page.wait_for_function("() => document.getElementById('sseBadge').textContent === 'SSE: Connected'", timeout=8000)

                    # Trigger a real server-side event (project registration)
                    cp_sse.api_post("/api/v1/projects", {
                        "name": "sse-proj-1",
                        "repo_path": repo,
                        "default_branch": "main",
                        "require_approval": True,
                    })
                    page.wait_for_function("() => document.querySelectorAll('#eventFeed .event-row').length >= 1", timeout=8000)
                    seq_before = page.evaluate("() => window.__haiseAuthState().lastSeq")
                    assert seq_before >= 1, f"Expected lastSeq >= 1, got {seq_before}"

                    # Drop SSE by restarting the real CP process -> client should reconnect with Last-Event-ID
                    cp_sse.stop()
                    page.wait_for_function(
                        "() => (document.getElementById('sseBadge').textContent || '').startsWith('SSE: Reconnecting')",
                        timeout=8000,
                    )
                    cp_sse.start()
                    page.wait_for_function("() => document.getElementById('sseBadge').textContent === 'SSE: Connected'", timeout=15000)

                    # Verify reconnect sent Last-Event-ID header and did NOT duplicate seq 1
                    reconnect_headers = [h for _, _, h in obs.sse_requests if h.get("last-event-id")]
                    assert len(reconnect_headers) >= 1, f"Expected reconnect with Last-Event-ID header, saw {obs.sse_requests}"

                    # Emit a 2nd real event after reconnect
                    cp_sse.api_post("/api/v1/projects", {
                        "name": "sse-proj-2",
                        "repo_path": repo,
                        "default_branch": "main",
                        "require_approval": True,
                    })
                    page.wait_for_function(
                        "(prev) => window.__haiseAuthState().lastSeq > prev",
                        arg=seq_before,
                        timeout=8000,
                    )
                    seqs = page.evaluate("() => Array.from(document.querySelectorAll('#eventFeed .event-row')).map(el => el.dataset.eventSeq)")
                    assert len(seqs) == len(set(seqs)), f"Duplicate SSE events rendered in feed: {seqs}"
                    obs.assert_invariants()
                finally:
                    ctx.close()
                    cp_sse.stop()

            # 11. SSE unauthorized response (401 on /api/v1/events halts stream without retry loop)
            def test_11_sse_unauthorized_response():
                ctx = new_ctx()
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [cp.token])
                    sse_401_hits = []
                    page.route(
                        "**/api/v1/events**",
                        lambda route: (
                            sse_401_hits.append(route.request.url),
                            route.fulfill(status=401, content_type="application/json", body='{"error":"unauthorized"}'),
                        ),
                    )
                    page.goto(cp.base_url + "/", wait_until="networkidle")
                    login_via_ui(page, cp.token)
                    wait_auth_state(page, "SESSION_EXPIRED")
                    page.wait_for_timeout(1500)
                    assert len(sse_401_hits) == 1, f"Unauthorized SSE must not loop; hit count={len(sse_401_hits)}"
                    assert page.locator("#sseBadge").text_content() == "SSE: Auth Required"
                    assert page.locator("#authGate").is_visible()
                    obs.assert_invariants()
                finally:
                    ctx.close()

            # 12. Empty project and task lists
            def test_12_empty_project_and_task_lists():
                ctx = new_ctx()
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [cp.token])
                    page.goto(cp.base_url + "/", wait_until="networkidle")
                    login_via_ui(page, cp.token)
                    wait_auth_state(page, "AUTHENTICATED")
                    page.wait_for_timeout(300)
                    assert page.locator("#taskCount").text_content() == "0"
                    assert "No tasks" in (page.locator("#taskList").text_content() or "")
                    opts = page.locator("#projectFilter option").all_text_contents()
                    assert opts == ["All Projects"], f"Expected empty projects filter, got {opts}"
                    obs.assert_invariants()
                finally:
                    ctx.close()

            # 13. Remote-only control plane with zero local worker capacity
            def test_13_remote_only_cp_zero_local_workers():
                ctx = new_ctx()
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [cp.token])
                    page.goto(cp.base_url + "/", wait_until="networkidle")
                    login_via_ui(page, cp.token)
                    wait_auth_state(page, "AUTHENTICATED")
                    page.wait_for_timeout(300)
                    pool_badge = page.locator("#poolBadge").text_content() or ""
                    assert pool_badge == "Pool: 0/0 (req 0)", f"Unexpected remote-only pool badge: {pool_badge}"
                    slots_txt = page.locator("#poolSlotsGrid").text_content() or ""
                    assert "Remote-only control plane" in slots_txt
                    obs.assert_invariants()
                finally:
                    ctx.close()

            # 14. Mobile browser viewport (390x844)
            def test_14_mobile_browser_viewport():
                ctx = new_ctx(viewport={"width": 390, "height": 844})
                try:
                    page = ctx.new_page()
                    obs = PageObserver(page, [cp.token])
                    page.goto(cp.base_url + "/", wait_until="networkidle")
                    wait_auth_state(page, "UNAUTHENTICATED")
                    overflow_login = page.evaluate("() => document.documentElement.scrollWidth - window.innerWidth")
                    assert overflow_login <= 2, f"Horizontal overflow on mobile login view: {overflow_login}px"

                    login_via_ui(page, cp.token)
                    wait_auth_state(page, "AUTHENTICATED")
                    page.wait_for_function("() => document.getElementById('sseBadge').textContent === 'SSE: Connected'", timeout=8000)
                    overflow_dash = page.evaluate("() => document.documentElement.scrollWidth - window.innerWidth")
                    assert overflow_dash <= 2, f"Horizontal overflow on mobile dashboard view: {overflow_dash}px"
                    assert page.locator("#btnLogout").is_visible()
                    obs.assert_invariants()
                finally:
                    ctx.close()

            for name, fn in [
                ("01_first_visit_without_credentials", test_01_first_visit_without_credentials),
                ("02_successful_auth_valid_token", test_02_successful_auth_valid_token),
                ("03_invalid_token_single_controlled_error", test_03_invalid_token_single_controlled_error),
                ("04_concurrent_401_no_multiple_dialogs_and_no_unsafe_replay", test_04_concurrent_401_no_multiple_dialogs_and_no_unsafe_replay),
                ("05_reload_after_authentication", test_05_reload_after_authentication),
                ("06_browser_logout", test_06_browser_logout),
                ("07_expired_or_revoked_operator_credentials", test_07_expired_or_revoked_operator_credentials),
                ("08_backend_unavailable", test_08_backend_unavailable),
                ("09_tls_failure", test_09_tls_failure),
                ("10_sse_connection_reconnection_and_dedup", test_10_sse_connection_reconnection_and_dedup),
                ("11_sse_unauthorized_response", test_11_sse_unauthorized_response),
                ("12_empty_project_and_task_lists", test_12_empty_project_and_task_lists),
                ("13_remote_only_cp_zero_local_workers", test_13_remote_only_cp_zero_local_workers),
                ("14_mobile_browser_viewport", test_14_mobile_browser_viewport),
            ]:
                record(name, fn)

            browser.close()
        cp.stop()

    passed = sum(1 for _, ok, _ in results if ok)
    total = len(results)
    print(f"\nBrowser Regression Summary: {passed}/{total} passed")
    return 0 if passed == total else 1


def main():
    parser = argparse.ArgumentParser(description="HAISE P4B.1 real browser authentication & SSE tests")
    parser.add_argument("--haise-bin", default="", help="Path to prebuilt haise binary (built in temp dir if omitted)")
    parser.add_argument("--chrome-path", default="", help="Path to Chrome/Chromium binary")
    args = parser.parse_args()

    chrome = find_chrome(args.chrome_path)
    tmp_bin_dir = None
    haise_bin = args.haise_bin
    try:
        if not haise_bin:
            tmp_bin_dir = tempfile.mkdtemp(prefix="haise-p4b1-bin-")
            haise_bin = os.path.join(tmp_bin_dir, "haise")
            repo_root = Path(__file__).resolve().parent.parent
            subprocess.run(["go", "build", "-o", haise_bin, "./cmd/haise"], cwd=str(repo_root), check=True)
        sys.exit(run_suite(haise_bin, chrome))
    finally:
        if tmp_bin_dir:
            shutil.rmtree(tmp_bin_dir, ignore_errors=True)


if __name__ == "__main__":
    main()
