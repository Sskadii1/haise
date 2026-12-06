# HAISE P4B.1 — Browser Authentication Loop & Windows TLS/Schannel Technical Analysis

> **Status:** **`P4B1_HOTFIX_CANDIDATE_PHYSICAL_VALIDATION_PENDING`**
> Browser authentication and SSE behavior have been reproduced and verified in real headless Google Chrome on Linux (`devbox`). **Windows 11 Schannel and Windows Chrome/PowerShell runtime behavior have NOT yet been executed on physical Windows hardware** and remain pending validation on Lenovo Legion 5.

---

## 1. Executive Summary: Two Independent Faults

During the first physical deployment on Lenovo Legion 5 (Windows 11 + Ubuntu 24.04 WSL2), two distinct issues were observed:

1. **Chrome repeated bearer token prompt loop** after loading `https://127.0.0.1:8443/` — caused by a **frontend concurrent `401` stampede and unbounded recursive `prompt()` retry loop** in `internal/ui/static/app.js`, completely independent of token validity (`haise status` proved the 64-char token was valid).
2. **Windows `curl.exe` Schannel failure (`CRYPT_E_NO_REVOCATION_CHECK` / `0x80092012`, HTTP `000`)** — caused by Windows Schannel enforcing online certificate revocation checks against a local private CA/leaf certificate generated without CRL Distribution Points (CDP) or OCSP AIA endpoints.

These two issues have **no causal dependency**: Chrome uses BoringSSL + Chrome Root Store/CRLSets (which accepted the local cert and loaded `GET /` HTTP `200`), whereas Windows `curl.exe` uses Windows Schannel (which aborted during the TLS handshake before sending HTTP bytes).

---

## 2. Workstream A — Root Cause Analysis (Browser Auth Loop)

### 2.1 File & Line References (Pre-Fix Commit `7a5fd8f48c5cb8a751e7afcec18c12e185deef27`)

| Defect | Location | Mechanism |
| :--- | :--- | :--- |
| **Concurrent unauthenticated boot storm** | `internal/ui/static/app.js:514-518` | Page boot IIFE unconditionally executed `Promise.all([refreshHealth(), refreshPool(), refreshProjects(), refreshNodes(), refreshTasks()])` with no auth gate, firing **5 simultaneous unauthenticated requests** (`/api/v1/health`, `/api/v1/pool`, `/api/v1/projects`, `/api/v1/cluster`, `/api/v1/tasks?project_id=`). |
| **Recursive `prompt()` stampede & infinite retry** | `internal/ui/static/app.js:5-17` | `api()` checked `if (res.status === 401)`, called blocking `prompt('Enter HAISE bearer auth token:')`, saved to `localStorage`, and recursively invoked `return api(path, opts)` with **no single-flight lock, no retry limit, and no mutation guard**. All 5 in-flight requests had already returned HTTP `401` before Prompt #1 was answered, causing **5 consecutive blocking `prompt()` dialogs even when the operator entered the valid 64-char token on Prompt #1**. |
| **Secondary `401` fallback amplification** | `internal/ui/static/app.js:119-124` | `refreshNodes()` caught any error from `/api/v1/cluster` (including `401`) and immediately fired a 6th unauthorized request to `/api/v1/nodes`, triggering an extra prompt. |
| **Periodic polling re-prompt storm** | `internal/ui/static/app.js:517` | `setInterval(() => { refreshHealth(); refreshPool(); refreshNodes(); }, 10000)` ran unconditionally, firing 3–4 new unauthorized requests every 10 seconds if credentials were missing or revoked. |
| **Query-string token leak & blind `EventSource`** | `internal/ui/static/app.js:404-452`, `internal/api/server.go:113-115` | `connectSSE()` passed the long-lived bearer token in the URL (`/api/v1/events?after=...&token=...`), leaking credentials to browser history/DevTools/logs. Native `EventSource` hides HTTP `401` status codes in `onerror`, loops reconnects blindly, and each received event triggered 4 concurrent API refreshes (`app.js:431-434`). |
| **Unsafe mutation auto-replay** | `internal/ui/static/app.js:15,177,397,475,504` | `api()` blindly replayed failed `POST` mutations (`projects`, `tasks`, `approve`, `revoke`) on `401`. |
| **Over-persistent storage & missing logout** | `internal/ui/static/app.js:6,14,406` | Stored the long-lived operator token in `localStorage.haise_token` indefinitely across restarts with no UI logout control. |

### 2.2 Live Headless Chrome Reproduction Evidence (Pre-Fix)

Reproduced directly against the pre-fix `0.4.0-p4a` binary over HTTPS TLS 1.3 (`127.0.0.1`) using Playwright + `/usr/bin/google-chrome`:

- `REPRO_401_COUNT: 5`
- `REPRO_401_URLS`: `/api/v1/health`, `/api/v1/pool`, `/api/v1/projects`, `/api/v1/cluster`, `/api/v1/tasks?project_id=`
- `REPRO_DIALOG_COUNT_WITH_VALID_TOKEN: 5` — submitting the **exact valid 64-character token** into Prompt #1 still produced **5 consecutive `prompt('Enter HAISE bearer auth token:')` dialogs**.

### 2.3 P4B.1 Resolution Summary

- **Centralized 6-State Auth Lifecycle (`internal/ui/static/{index.html,styles.css,app.js}`):** `UNAUTHENTICATED`, `AUTHENTICATING`, `AUTHENTICATED`, `SESSION_EXPIRED`, `AUTH_ERROR`, `CONNECTION_ERROR`. Zero `window.prompt()` calls, zero recursive retries, single-flight validation against `GET /api/v1/health` before any other request/polling/SSE starts, explicit `Log Out`, tab-scoped `sessionStorage` (`haise_session_token`, actively scrubbing legacy `localStorage.haise_token`), strict HTTP `401`/`403`/`5xx`/TLS/network error distinction, and zero auto-replay of unsafe HTTP methods (`POST`/`PUT`/`PATCH`/`DELETE`).
- **Header-Authenticated Fetch SSE (`internal/ui/static/app.js` + `internal/api/server.go`):** Server-side `withAuth` no longer accepts `?token=` query parameters on `/api/v1/events` (`Authorization: Bearer <token>` header strictly required, `Cache-Control: no-store` on API JSON responses). Browser uses `AbortController`-managed `fetch('/api/v1/events')` streaming with `Authorization` and `Last-Event-ID` headers, bounded exponential backoff (`1s -> 30s`), sequence deduplication, and immediate stop -> `SESSION_EXPIRED` on HTTP `401`.

---

## 3. Workstream D — TLS & Windows Schannel Analysis (`CRYPT_E_NO_REVOCATION_CHECK` / `0x80092012`)

### 3.1 Root Cause of `0x80092012`

1. Built-in Windows `C:\Windows\System32\curl.exe` uses **Windows Schannel (CryptoAPI / WinVerifyTrust)** rather than OpenSSL.
2. Schannel performs mandatory online revocation checking (`CERT_CHAIN_REVOCATION_CHECK_CHAIN_EXCLUDE_ROOT`) on leaf certificates chaining to a trusted Root CA.
3. Local PKI certificates generated by `internal/transport/tls.go` contain **no CRL Distribution Points (CDP)** and **no OCSP Authority Information Access (AIA)** extensions (because an offline local dev CA has no public/reachable revocation server).
4. Consequently, Schannel validates the signature chain against the trusted local CA, then cannot locate a revocation source and fails closed with `CRYPT_E_NO_REVOCATION_CHECK (0x80092012)` during TLS handshake before any HTTP request is sent (yielding HTTP `000`).

### 3.2 X.509 Certificate Hygiene Audit & Hardening (`internal/transport/tls.go`, `cmd/haise/p4_cli.go`)

| X.509 Property | Before P4B.1 | After P4B.1 (`GeneratePKI`) |
| :--- | :--- | :--- |
| **Root CA Basic Constraints** | `IsCA: true`, `BasicConstraintsValid: true`, no `MaxPathLen` | `IsCA: true`, `BasicConstraintsValid: true`, `MaxPathLen: 0`, `MaxPathLenZero: true` |
| **Key Identifiers** | Omitted | Explicit 160-bit `SubjectKeyId` on CA & leaves; `AuthorityKeyId` on server/client leaves matching CA `SubjectKeyId` |
| **Leaf Basic Constraints** | `BasicConstraintsValid` omitted | Explicit `BasicConstraintsValid: true`, `IsCA: false` |
| **Leaf KeyUsage (ECDSA P-256)** | `KeyUsageDigitalSignature \| KeyUsageKeyEncipherment` | `KeyUsageDigitalSignature` (RFC 5280 / TLS 1.3 ECDSA accurate) |
| **SAN Deduplication** | Appended `hosts` onto `[127.0.0.1, ::1]` without dedup (duplicate `127.0.0.1`) | Normalized & deduplicated IP and lowercase DNS SANs |
| **Validity Window** | Fixed 24h | Configurable `--valid-days` (`1..365`, default `1` day) |
| **Overwrite Protection** | `os.WriteFile` silently overwrote existing `ca.key`/`server.key` | `haise pki generate` fails closed (`ErrPKIAlreadyExists`) unless `--force` is explicitly passed |
| **Revocation (CDP/OCSP)** | None | None in ephemeral local dev PKI (by design — fake/unreachable CDP URLs would still fail Schannel with `CRYPT_E_REVOCATION_OFFLINE`). See Section 3.3. |

### 3.3 Two Recommended PKI Tracks

#### Track 1 — Local Development PKI (`haise pki generate`)
- **Appropriate for:** Initial P4B loopback (`127.0.0.1:8443`) and short-lived private lab validation.
- **Trusted cleanly by:** Go (`haise` CLI, `haise node run`), WSL2/Linux OpenSSL `curl --tlsv1.3 --cacert`, and Chrome/Edge once public `ca.crt` is imported into `Cert:\CurrentUser\Root` (user scope; no global revocation weakening).
- **Known Windows Limitation:** Windows Schannel `curl.exe` will still emit `CRYPT_E_NO_REVOCATION_CHECK (0x80092012)` because no CDP/OCSP responder exists for the local dev CA. **Do NOT pass `curl -k`, do NOT disable TLS verification, and do NOT disable Windows revocation checks globally.** Instead, run verified TLS 1.3 API checks via WSL2 OpenSSL `curl --tlsv1.3 --cacert` or WSL2 `haise status` (automated by `scripts/p4b_legion_launcher.ps1`).

#### Track 2 — Sustainable Multi-Host Deployment PKI (Recommended for Production Personal Cluster)
1. **Preferred for Tailscale Mesh: Tailscale HTTPS (`tailscale cert <magicdns>`)**
   - Issues publicly trusted Let's Encrypt certificates for `<node>.<tailnet>.ts.net` with valid public OCSP/CRL revocation and automatic renewal.
   - Passes Windows Schannel (`curl.exe`, PowerShell `Invoke-RestMethod`), Chrome, Edge, iOS Safari, Android Chrome, and Go TLS 1.3 natively with **zero custom CA imports** on ThinkBook, Legion, Desktop, or smartphones.
   - Pass the resulting certificate and key to `haise serve --tls-cert ... --tls-key ...`.
2. **Alternative (Air-Gapped / Private CA): `step-ca` with Tailscale-Internal CRL/OCSP**
   - Run a small private CA issuing leaf certs containing a reachable Tailscale-internal HTTP `CRLDistributionPoints` / `OCSPServer` URL so Windows Schannel completes online revocation checks cleanly without weakening host policy.

### 3.4 Explicitly Unverified Windows-Specific Behavior
- Execution of `scripts/p4b_legion_launcher.ps1` under Windows PowerShell 5.1.
- Windows 11 Chrome interactive login, reload, logout, and SSE streaming against WSL2 `https://127.0.0.1:8443/`.
- Windows `CurrentUser\Root` certificate trust check via .NET `X509Chain` and Schannel behavior with `tailscale cert`.
