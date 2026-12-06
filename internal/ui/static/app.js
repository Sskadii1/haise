const AuthState = Object.freeze({
  UNAUTHENTICATED: 'UNAUTHENTICATED',
  AUTHENTICATING: 'AUTHENTICATING',
  AUTHENTICATED: 'AUTHENTICATED',
  SESSION_EXPIRED: 'SESSION_EXPIRED',
  AUTH_ERROR: 'AUTH_ERROR',
  CONNECTION_ERROR: 'CONNECTION_ERROR',
});

const SESSION_TOKEN_KEY = 'haise_session_token';
const LEGACY_LOCAL_TOKEN_KEY = 'haise_token';
const POLL_INTERVAL_MS = 10000;
const SSE_BASE_BACKOFF_MS = 1000;
const SSE_MAX_BACKOFF_MS = 30000;
const UNSAFE_HTTP_METHODS = new Set(['POST', 'PUT', 'PATCH', 'DELETE']);

let authState = AuthState.UNAUTHENTICATED;
let activeToken = '';
let authInFlight = null;
let sessionGeneration = 0;

let selectedTaskId = null;
let lastSeq = 0;
let pollTimer = null;
let sseRefreshTimer = null;

let sseAbortController = null;
let sseReconnectTimer = null;
let sseConnectionId = 0;
let sseAttempt = 0;
let sseStatus = 'paused'; // paused | connecting | connected | reconnecting | auth_required | disconnected

class ApiError extends Error {
  constructor(message, { kind = 'http', status = 0, method = 'GET', path = '' } = {}) {
    super(message);
    this.name = 'ApiError';
    this.kind = kind; // auth_401 | auth_403 | server_5xx | network_or_tls | client_4xx | aborted
    this.status = status;
    this.method = method;
    this.path = path;
  }
}

function scrubLegacyStorage() {
  try {
    localStorage.removeItem(LEGACY_LOCAL_TOKEN_KEY);
  } catch {}
}

function readSessionToken() {
  try {
    return (sessionStorage.getItem(SESSION_TOKEN_KEY) || '').trim();
  } catch {
    return '';
  }
}

function writeSessionToken(token) {
  try {
    if (token) {
      sessionStorage.setItem(SESSION_TOKEN_KEY, token);
    } else {
      sessionStorage.removeItem(SESSION_TOKEN_KEY);
    }
  } catch {}
}

function clearCredentials() {
  activeToken = '';
  writeSessionToken('');
  scrubLegacyStorage();
  const input = document.getElementById('authTokenInput');
  if (input) input.value = '';
}

function sanitizeMessage(msg, candidateToken = '') {
  let out = String(msg ?? '').trim();
  if (activeToken && activeToken.length >= 6) {
    out = out.split(activeToken).join('[REDACTED]');
  }
  if (candidateToken && candidateToken.length >= 6) {
    out = out.split(candidateToken).join('[REDACTED]');
  }
  out = out.replace(/Bearer\s+[A-Za-z0-9._~+/=-]+/gi, 'Bearer [REDACTED]');
  out = out.replace(/\b[0-9a-f]{48,}\b/gi, '[REDACTED]');
  return out;
}

function escapeHtml(s) {
  return String(s ?? '').replace(/[&<>"']/g, c => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;'
  }[c]));
}

function setSSEBadge(statusKey, label, pillClass) {
  sseStatus = statusKey;
  const badge = document.getElementById('sseBadge');
  if (!badge) return;
  badge.textContent = label;
  badge.className = `pill ${pillClass}`;
}

function setAuthAlert(message, variant = 'info') {
  const el = document.getElementById('authMessage');
  if (!el) return;
  if (!message) {
    el.textContent = '';
    el.className = 'auth-alert hidden';
    return;
  }
  el.textContent = sanitizeMessage(message);
  el.className = `auth-alert auth-alert-${variant}`;
}

function setDashboardBanner(message, variant = 'warn') {
  const banner = document.getElementById('dashboardBanner');
  const text = document.getElementById('dashboardBannerText');
  if (!banner || !text) return;
  if (!message) {
    text.textContent = '';
    banner.className = 'auth-alert hidden';
    return;
  }
  text.textContent = sanitizeMessage(message);
  banner.className = `auth-alert auth-alert-${variant}`;
}

function updateAuthUI(alertMessage = null, alertVariant = 'info') {
  document.body.dataset.authState = authState;

  const authBadge = document.getElementById('authBadge');
  const gateState = document.getElementById('authGateState');
  const authGate = document.getElementById('authGate');
  const dashboardMain = document.getElementById('dashboardMain');
  const btnLogout = document.getElementById('btnLogout');
  const tokenInput = document.getElementById('authTokenInput');
  const submitBtn = document.getElementById('btnAuthSubmit');
  const clearBtn = document.getElementById('btnAuthClear');

  if (gateState) gateState.textContent = authState;
  if (authBadge) {
    authBadge.textContent = `Auth: ${authState}`;
    if (authState === AuthState.AUTHENTICATED) {
      authBadge.className = 'pill pill-ok';
    } else if (authState === AuthState.AUTH_ERROR || authState === AuthState.SESSION_EXPIRED) {
      authBadge.className = 'pill pill-danger';
    } else {
      authBadge.className = 'pill pill-warn';
    }
  }

  const isAuthed = authState === AuthState.AUTHENTICATED;
  const isChecking = authState === AuthState.AUTHENTICATING;
  if (authGate) authGate.classList.toggle('hidden', isAuthed);
  if (dashboardMain) dashboardMain.classList.toggle('hidden', !isAuthed);
  if (btnLogout) btnLogout.classList.toggle('hidden', !isAuthed);

  if (tokenInput) tokenInput.disabled = isChecking;
  if (submitBtn) {
    submitBtn.disabled = isChecking;
    submitBtn.textContent = isChecking ? 'Validating...' : 'Sign In';
  }
  if (clearBtn) clearBtn.disabled = isChecking;

  if (alertMessage !== null) {
    setAuthAlert(alertMessage, alertVariant);
  }
}

function transitionAuthState(nextState, alertMessage = null, alertVariant = 'info') {
  authState = nextState;
  updateAuthUI(alertMessage, alertVariant);
}

function stopPolling() {
  if (pollTimer !== null) {
    clearInterval(pollTimer);
    pollTimer = null;
  }
  if (sseRefreshTimer !== null) {
    clearTimeout(sseRefreshTimer);
    sseRefreshTimer = null;
  }
}

function disconnectSSE(nextStatus = 'paused', label = 'SSE: Paused', pillClass = 'pill-neutral', resetBackoff = true) {
  sseConnectionId += 1;
  if (sseReconnectTimer !== null) {
    clearTimeout(sseReconnectTimer);
    sseReconnectTimer = null;
  }
  if (sseAbortController) {
    try { sseAbortController.abort(); } catch {}
    sseAbortController = null;
  }
  if (resetBackoff) {
    sseAttempt = 0;
  }
  setSSEBadge(nextStatus, label, pillClass);
}

function clearDashboardViews() {
  selectedTaskId = null;
  lastSeq = 0;
  setDashboardBanner('');

  const resetText = [
    ['rssBadge', 'RSS: -- MB'],
    ['ramBadge', 'Host RAM: --'],
    ['poolBadge', 'Pool: 0/0'],
    ['poolCapSummary', '0 / 0 slots'],
    ['clusterSummaryBadge', '0 online'],
    ['taskCount', '0'],
  ];
  for (const [id, val] of resetText) {
    const el = document.getElementById(id);
    if (el) el.textContent = val;
  }

  const taskList = document.getElementById('taskList');
  if (taskList) taskList.innerHTML = '<div class="empty-state">No tasks yet.</div>';
  const inspEmpty = document.getElementById('inspectorEmpty');
  const inspBody = document.getElementById('inspectorBody');
  if (inspEmpty) inspEmpty.classList.remove('hidden');
  if (inspBody) inspBody.classList.add('hidden');

  for (const id of ['poolMetricsGrid', 'poolSlotsGrid', 'poolDecisionsFeed', 'nodeList', 'clusterAssignmentsList', 'eventFeed']) {
    const el = document.getElementById(id);
    if (el) el.innerHTML = '';
  }

  for (const modalId of ['projectModal', 'taskModal']) {
    const m = document.getElementById(modalId);
    if (m) m.classList.add('hidden');
  }
}

function stopDashboardServices(sseState = 'paused', sseLabel = 'SSE: Paused', ssePill = 'pill-neutral') {
  stopPolling();
  disconnectSSE(sseState, sseLabel, ssePill);
}

function handleUnauthorized(source, method = 'GET', generation = sessionGeneration) {
  // Single-flight idempotent guard: concurrent 401s from the same session collapse into ONE state transition.
  if (generation !== sessionGeneration) return;
  if (authState !== AuthState.AUTHENTICATED) return;

  sessionGeneration += 1;
  clearCredentials();
  stopDashboardServices('auth_required', 'SSE: Auth Required', 'pill-danger');
  clearDashboardViews();

  const isUnsafe = UNSAFE_HTTP_METHODS.has(String(method || 'GET').toUpperCase());
  const msg = isUnsafe
    ? 'Session expired or credentials were revoked (HTTP 401). Sign in again — your pending write action was NOT automatically replayed.'
    : 'Session expired or operator credentials were revoked (HTTP 401). Sign in with a valid bearer token to continue.';

  transitionAuthState(AuthState.SESSION_EXPIRED, msg, 'error');
}

function handleForbidden(source, generation = sessionGeneration) {
  if (generation !== sessionGeneration) return;
  if (authState !== AuthState.AUTHENTICATED) return;

  sessionGeneration += 1;
  clearCredentials();
  stopDashboardServices('auth_required', 'SSE: Auth Required', 'pill-danger');
  clearDashboardViews();
  transitionAuthState(
    AuthState.AUTH_ERROR,
    'Access forbidden (HTTP 403). Your operator credentials are not permitted to access this resource.',
    'error'
  );
}

function classifyFetchFailure(err, isHttps = window.location.protocol === 'https:') {
  const raw = String(err && err.message ? err.message : err || '');
  const tlsHint = isHttps
    ? ' Verify the control plane is running and that the browser trusts the HTTPS/TLS certificate (ca.crt).'
    : ' Verify the control plane process is running and reachable.';
  return `Connection failed (network or TLS error).${tlsHint}${raw ? ' Details: ' + sanitizeMessage(raw) : ''}`;
}

async function authenticate(rawToken, { fromReload = false } = {}) {
  const candidate = String(rawToken || '').trim();
  if (!candidate) {
    transitionAuthState(AuthState.AUTH_ERROR, 'Enter a non-empty operator bearer token.', 'error');
    return false;
  }

  // Single-flight authentication: coalesce duplicate submissions while validation is in progress.
  if (authInFlight) {
    return authInFlight;
  }

  stopDashboardServices('paused', 'SSE: Paused', 'pill-neutral');
  transitionAuthState(
    AuthState.AUTHENTICATING,
    fromReload ? 'Validating saved session credentials...' : 'Validating operator bearer token against /api/v1/health...',
    'info'
  );

  const attemptPromise = (async () => {
    let res;
    try {
      res = await fetch('/api/v1/health', {
        method: 'GET',
        headers: {
          'Authorization': 'Bearer ' + candidate,
          'Accept': 'application/json',
        },
        cache: 'no-store',
      });
    } catch (err) {
      if (!fromReload) clearCredentials();
      transitionAuthState(AuthState.CONNECTION_ERROR, classifyFetchFailure(err), 'warn');
      return false;
    }

    const text = await res.text();
    let data = {};
    try { data = text ? JSON.parse(text) : {}; } catch { data = {}; }

    if (res.status === 401) {
      clearCredentials();
      if (fromReload) {
        transitionAuthState(
          AuthState.SESSION_EXPIRED,
          'Saved session credentials expired or were revoked (HTTP 401). Sign in again.',
          'error'
        );
      } else {
        transitionAuthState(
          AuthState.AUTH_ERROR,
          'Authentication failed (HTTP 401): invalid operator bearer token.',
          'error'
        );
      }
      return false;
    }

    if (res.status === 403) {
      clearCredentials();
      transitionAuthState(
        AuthState.AUTH_ERROR,
        'Access denied (HTTP 403): token is not authorized for control-plane operator access.',
        'error'
      );
      return false;
    }

    if (res.status >= 500) {
      const detail = sanitizeMessage(data.error || res.statusText || 'internal server error', candidate);
      transitionAuthState(
        AuthState.CONNECTION_ERROR,
        `Control plane server error (HTTP ${res.status}): ${detail}`,
        'warn'
      );
      return false;
    }

    if (!res.ok) {
      const detail = sanitizeMessage(data.error || res.statusText || 'unexpected response', candidate);
      transitionAuthState(
        AuthState.AUTH_ERROR,
        `Authentication rejected (HTTP ${res.status}): ${detail}`,
        'error'
      );
      return false;
    }

    // Verified against /api/v1/health: establish authenticated session.
    sessionGeneration += 1;
    activeToken = candidate;
    writeSessionToken(candidate);
    scrubLegacyStorage();
    const input = document.getElementById('authTokenInput');
    if (input) input.value = '';

    transitionAuthState(AuthState.AUTHENTICATED, '', 'info');
    setDashboardBanner('');
    renderHealthSnapshot(data);
    await startDashboardServices(sessionGeneration);
    return true;
  })();

  authInFlight = attemptPromise;
  try {
    return await attemptPromise;
  } finally {
    if (authInFlight === attemptPromise) {
      authInFlight = null;
    }
  }
}

function logout() {
  sessionGeneration += 1;
  authInFlight = null;
  clearCredentials();
  stopDashboardServices('paused', 'SSE: Paused', 'pill-neutral');
  clearDashboardViews();
  transitionAuthState(AuthState.UNAUTHENTICATED, 'Signed out. Session credentials cleared.', 'info');
}

async function api(path, opts = {}) {
  const method = String(opts.method || 'GET').toUpperCase();
  if (authState !== AuthState.AUTHENTICATED || !activeToken) {
    throw new ApiError('Not authenticated', { kind: 'auth_401', status: 401, method, path });
  }

  const gen = sessionGeneration;
  const headers = { ...(opts.headers || {}) };
  headers['Authorization'] = 'Bearer ' + activeToken;
  if (opts.body && !headers['Content-Type']) {
    headers['Content-Type'] = 'application/json';
  }

  let res;
  try {
    res = await fetch(path, { ...opts, method, headers, cache: 'no-store' });
  } catch (err) {
    if (err && err.name === 'AbortError') {
      throw new ApiError('Request aborted', { kind: 'aborted', method, path });
    }
    if (gen === sessionGeneration && authState === AuthState.AUTHENTICATED) {
      setDashboardBanner(classifyFetchFailure(err), 'warn');
    }
    throw new ApiError(classifyFetchFailure(err), { kind: 'network_or_tls', method, path });
  }

  // Never recursively retry on 401 or replay unsafe mutations.
  if (res.status === 401) {
    handleUnauthorized('api:' + path, method, gen);
    throw new ApiError('Unauthorized (HTTP 401)', { kind: 'auth_401', status: 401, method, path });
  }
  if (res.status === 403) {
    handleForbidden('api:' + path, gen);
    throw new ApiError('Forbidden (HTTP 403)', { kind: 'auth_403', status: 403, method, path });
  }

  const text = await res.text();
  let data = null;
  try { data = text ? JSON.parse(text) : {}; } catch { data = { raw: text }; }

  if (res.status >= 500) {
    const msg = sanitizeMessage(data.error || res.statusText || 'server error');
    if (gen === sessionGeneration && authState === AuthState.AUTHENTICATED) {
      setDashboardBanner(`Control plane error (HTTP ${res.status}): ${msg}`, 'warn');
    }
    throw new ApiError(msg, { kind: 'server_5xx', status: res.status, method, path });
  }

  if (!res.ok) {
    const msg = sanitizeMessage(data.error || res.statusText || `HTTP ${res.status}`);
    throw new ApiError(msg, { kind: 'client_4xx', status: res.status, method, path });
  }

  if (gen === sessionGeneration && authState === AuthState.AUTHENTICATED) {
    setDashboardBanner('');
  }
  return data;
}

function renderHealthSnapshot(h) {
  if (!h) return;
  if (h.resources && typeof h.resources.process_rss_mb === 'number') {
    document.getElementById('rssBadge').textContent = `RSS: ${h.resources.process_rss_mb.toFixed(1)} MB`;
  }
  if (h.hardware && h.hardware.total_ram_bytes) {
    const availMB = Math.round(h.hardware.avail_ram_bytes / (1024 * 1024));
    const totalMB = Math.round(h.hardware.total_ram_bytes / (1024 * 1024));
    document.getElementById('ramBadge').textContent = `Host RAM: ${availMB}/${totalMB} MB free`;
  }
  if (h.pool) renderPoolSnapshot(h.pool);
}

async function refreshHealth() {
  if (authState !== AuthState.AUTHENTICATED) return;
  try {
    const h = await api('/api/v1/health');
    renderHealthSnapshot(h);
  } catch (e) {
    if (e.kind !== 'auth_401' && e.kind !== 'auth_403') {
      console.warn('health check failed:', sanitizeMessage(e.message));
    }
  }
}

async function refreshPool() {
  if (authState !== AuthState.AUTHENTICATED) return;
  try {
    const p = await api('/api/v1/pool');
    renderPoolSnapshot(p);
  } catch (e) {
    if (e.kind !== 'auth_401' && e.kind !== 'auth_403') {
      console.warn('pool refresh failed:', sanitizeMessage(e.message));
    }
  }
}

function renderPoolSnapshot(p) {
  const badge = document.getElementById('poolBadge');
  const sum = document.getElementById('poolCapSummary');
  const grid = document.getElementById('poolMetricsGrid');
  const slotsEl = document.getElementById('poolSlotsGrid');
  const decEl = document.getElementById('poolDecisionsFeed');
  if (!badge || !p) return;

  const active = p.active_workers ?? 0;
  const effCap = p.effective_max_admitted ?? 0;
  const reqCap = p.requested_concurrency ?? 0;
  badge.textContent = `Pool: ${active}/${effCap} (req ${reqCap})`;
  badge.className = active > 0 ? 'pill pill-ok' : 'pill pill-neutral';
  if (sum) sum.textContent = `${active} active / ${effCap} effective max (req ${reqCap})`;

  const cg = p.cgroup || null;
  const cgMem = cg && cg.has_memory_max ? `${Math.round(cg.memory_max_bytes / (1024 * 1024))} MiB cap` : 'no cgroup mem cap';
  const cgPids = cg && cg.has_pids_max ? `${cg.pids_current}/${cg.pids_max} pids` : 'unlimited pids';
  const treeMB = ((p.sampled_tree_rss_bytes || 0) / (1024 * 1024)).toFixed(1);
  if (grid) {
    grid.innerHTML = `
      <div class="kv-box"><div class="kv-label">Worker Admission</div><div class="kv-val">Active ${active} / Eff ${effCap} (Req ${reqCap})</div></div>
      <div class="kv-box"><div class="kv-label">Memory Budget</div><div class="kv-val">Reserved ${p.reserved_memory_mb || 0} MiB &bull; Avail ${p.available_host_ram_mb || 0}/${p.total_host_ram_mb || 0} MiB</div></div>
      <div class="kv-box"><div class="kv-label">Cgroup v2</div><div class="kv-val">${escapeHtml(cgMem)} &bull; ${escapeHtml(cgPids)}</div></div>
      <div class="kv-box"><div class="kv-label">Sampled Process Tree</div><div class="kv-val">${treeMB} MiB<div class="muted">${escapeHtml(p.sample_note || '')}</div></div></div>
    `;
  }
  if (slotsEl) {
    const slots = p.slots || [];
    if (reqCap === 0 && effCap === 0) {
      slotsEl.innerHTML = '<div class="kv-box"><div class="kv-label">Local Worker Pool</div><div class="kv-val">Remote-only control plane (0 local worker slots)</div><div class="muted">Tasks dispatch to enrolled remote compute nodes.</div></div>';
    } else if (slots.length) {
      slotsEl.innerHTML = slots.map(s => `
        <div class="kv-box">
          <div class="kv-label">${escapeHtml(s.worker_id)} &bull; ${s.busy ? 'BUSY' : 'IDLE'}</div>
          <div class="kv-val">${s.busy ? `<strong>${escapeHtml(s.assigned_role || '-')}</strong> (${escapeHtml(s.child_task_id || '-')})` : 'Available slot'}</div>
          <div class="muted">${s.busy ? `${escapeHtml(s.provider_id || '')} att #${s.attempt_number || 0}` : escapeHtml(s.node_id || '')}</div>
        </div>
      `).join('');
    } else {
      slotsEl.innerHTML = '<div class="muted">No local worker slots active.</div>';
    }
  }
  if (decEl) {
    const decs = (p.recent_decisions || []).slice(-10).reverse();
    decEl.innerHTML = decs.length
      ? decs.map(d => `<div class="event-row">[${d.admitted ? 'ADMIT' : 'DEFER'}] child=${escapeHtml(d.child_task_id)} reason=${escapeHtml(d.reason_code)} (${d.active_workers}/${d.effective_cap}) ${escapeHtml(d.reason_detail)}</div>`).join('')
      : '<div class="muted">No admission decisions recorded yet.</div>';
  }
}

async function refreshProjects() {
  if (authState !== AuthState.AUTHENTICATED) return;
  try {
    const projects = await api('/api/v1/projects');
    const filterSel = document.getElementById('projectFilter');
    const modalSel = document.getElementById('taskProjectSelect');
    const prevFilter = filterSel.value;

    filterSel.innerHTML = '<option value="">All Projects</option>';
    modalSel.innerHTML = '';
    if (!projects.length) {
      const placeholder = new Option('No projects registered yet', '');
      placeholder.disabled = true;
      placeholder.selected = true;
      modalSel.add(placeholder);
    } else {
      for (const p of projects) {
        filterSel.add(new Option(`${p.name} (${p.repo_path})`, p.id));
        modalSel.add(new Option(`${p.name}`, p.id));
      }
    }
    filterSel.value = prevFilter;
  } catch (e) {
    if (e.kind !== 'auth_401' && e.kind !== 'auth_403') {
      console.warn('projects refresh failed:', sanitizeMessage(e.message));
    }
  }
}

async function refreshNodes() {
  if (authState !== AuthState.AUTHENTICATED) return;
  let snap = null;
  try {
    snap = await api('/api/v1/cluster');
  } catch (err) {
    // Only fall back to legacy /api/v1/nodes when /api/v1/cluster does not exist (404).
    // Never trigger a secondary call on 401/403/5xx/network failure.
    if (err && err.status === 404) {
      try {
        const legacy = await api('/api/v1/nodes');
        snap = {
          nodes: legacy,
          online_nodes: legacy.filter(x => x.status === 'online').length,
          global_active_workers: 0,
          global_max_workers: 4,
          active_assignments: [],
        };
      } catch (e2) {
        if (e2.kind !== 'auth_401' && e2.kind !== 'auth_403') {
          console.warn('nodes fallback failed:', sanitizeMessage(e2.message));
        }
        return;
      }
    } else {
      if (err && err.kind !== 'auth_401' && err.kind !== 'auth_403') {
        console.warn('cluster refresh failed:', sanitizeMessage(err.message));
      }
      return;
    }
  }

  const nodes = snap.nodes || [];
  const badge = document.getElementById('clusterSummaryBadge');
  if (badge) {
    badge.textContent = `${snap.online_nodes || 0}/${nodes.length} online • ${snap.global_active_workers || 0}/${snap.global_max_workers || 4} active`;
  }
  const el = document.getElementById('nodeList');
  if (!nodes.length) {
    el.innerHTML = '<div class="muted">No registered nodes.</div>';
  } else {
    el.innerHTML = nodes.map(n => {
      const tel = n.telemetry || {};
      const pol = n.authorized_policy || {};
      const cpu = tel.cpu_cores || n.capabilities?.cpu_cores || n.capabilities?.cpu || '?';
      const ram = tel.avail_ram_mb && tel.total_ram_mb ? `${tel.avail_ram_mb}/${tel.total_ram_mb} MB` : `${n.capabilities?.ram_mb || '?'} MB`;
      const sbx = tel.primary_sandbox || n.capabilities?.sandbox || 'unknown';
      const agg = tel.aggregate_limits_enforced ? 'cgroup-agg=true' : 'cgroup-agg=false';
      const maxW = pol.max_workers !== undefined ? `max_workers=${pol.max_workers}` : 'unbounded-local';
      let actions = '';
      if (n.role !== 'control_plane' && n.status !== 'revoked') {
        if (n.status === 'draining' || n.status === 'quarantined') {
          actions += `<button class="btn btn-ok btn-sm" onclick="nodeAction('${escapeHtml(n.id)}','resume')">Resume</button>`;
        } else {
          actions += `<button class="btn btn-warn btn-sm" onclick="nodeAction('${escapeHtml(n.id)}','drain')">Drain</button>`;
        }
        actions += `<button class="btn btn-secondary btn-sm" onclick="nodeAction('${escapeHtml(n.id)}','quarantine')">Quarantine</button>`;
        actions += `<button class="btn btn-danger btn-sm" onclick="nodeAction('${escapeHtml(n.id)}','revoke')">Revoke</button>`;
      }
      return `
        <div class="kv-box">
          <div class="kv-label">${escapeHtml(n.role)} &bull; <span class="state-badge">${escapeHtml(n.status)}</span></div>
          <div class="kv-val"><strong>${escapeHtml(n.name)}</strong> (${escapeHtml(n.id)})</div>
          <div class="muted">Epoch ${n.lease_epoch} &bull; ${escapeHtml(cpu)} CPU &bull; RAM ${escapeHtml(ram)}</div>
          <div class="muted">${escapeHtml(sbx)} &bull; ${agg} &bull; ${escapeHtml(maxW)}</div>
          ${actions ? `<div>${actions}</div>` : ''}
        </div>
      `;
    }).join('');
  }
  const asgEl = document.getElementById('clusterAssignmentsList');
  if (asgEl) {
    const asgs = snap.active_assignments || [];
    asgEl.innerHTML = asgs.length
      ? asgs.map(a => `<div class="event-row">Assignment ${escapeHtml(a.id)} &rarr; node=${escapeHtml(a.node_id)} child=${escapeHtml(a.plan_task_id)} att#${a.attempt_number} [${escapeHtml(a.state)}] lease=${a.lease_token}</div>`).join('')
      : '<div class="muted">No active distributed assignments.</div>';
  }
}

async function nodeAction(nodeId, action) {
  const reason = `${action} via dashboard`;
  try {
    await api(`/api/v1/cluster/nodes/${encodeURIComponent(nodeId)}/${action}`, {
      method: 'POST',
      body: JSON.stringify({ actor: 'mobile_operator', reason }),
    });
    await refreshNodes();
  } catch (e) {
    if (e.kind !== 'auth_401' && e.kind !== 'auth_403') {
      setDashboardBanner(`Node ${action} failed: ${sanitizeMessage(e.message)}`, 'error');
    }
  }
}

async function refreshTasks() {
  if (authState !== AuthState.AUTHENTICATED) return;
  try {
    const projId = document.getElementById('projectFilter').value;
    const stateFilter = document.getElementById('stateFilter').value;
    const tasks = await api(`/api/v1/tasks?project_id=${encodeURIComponent(projId)}`);

    const filtered = tasks.filter(t => {
      if (!stateFilter) return true;
      if (stateFilter === 'ACTIVE') return !['COMPLETED', 'FAILED', 'ESCALATED', 'CANCELLED', 'AWAITING_APPROVAL'].includes(t.state);
      if (stateFilter === 'FAILED_ESC') return ['FAILED', 'ESCALATED', 'CANCELLED'].includes(t.state);
      return t.state === stateFilter;
    });

    document.getElementById('taskCount').textContent = String(filtered.length);
    const listEl = document.getElementById('taskList');
    if (!filtered.length) {
      listEl.innerHTML = '<div class="empty-state">No tasks match filter.</div>';
    } else {
      listEl.innerHTML = filtered.map(t => `
        <div class="task-item ${t.id === selectedTaskId ? 'active' : ''}" onclick="selectTask('${escapeHtml(t.id)}')">
          <div class="task-item-top">
            <span class="task-title">${escapeHtml(t.title)}</span>
            <span class="state-badge state-${escapeHtml(t.state)}">${escapeHtml(t.state)}</span>
          </div>
          <div class="muted">${escapeHtml(t.id)} &bull; ${escapeHtml(t.complexity)} &bull; ${escapeHtml(t.provider_id)}</div>
        </div>
      `).join('');
    }

    if (selectedTaskId) {
      await loadTaskDetails(selectedTaskId);
    }
  } catch (e) {
    if (e.kind !== 'auth_401' && e.kind !== 'auth_403') {
      console.warn('tasks refresh failed:', sanitizeMessage(e.message));
    }
  }
}

async function selectTask(taskId) {
  selectedTaskId = taskId;
  await refreshTasks();
}

async function loadTaskDetails(taskId) {
  if (authState !== AuthState.AUTHENTICATED) return;
  try {
    const [detail, diffRes, evidence, hyps, ledgers, debateRes, childrenRes, intRes] = await Promise.all([
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/diff`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/evidence`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/hypotheses`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/ledgers`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/debate`).catch(e => { if (e.kind === 'auth_401' || e.kind === 'auth_403') throw e; return null; }),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/children`).catch(e => { if (e.kind === 'auth_401' || e.kind === 'auth_403') throw e; return null; }),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/integration`).catch(e => { if (e.kind === 'auth_401' || e.kind === 'auth_403') throw e; return null; }),
    ]);
    const t = detail.task;
    document.getElementById('inspectorEmpty').classList.add('hidden');
    document.getElementById('inspectorBody').classList.remove('hidden');

    const stEl = document.getElementById('inspState');
    stEl.textContent = t.state;
    stEl.className = `state-badge state-${t.state}`;
    document.getElementById('inspTitle').textContent = t.title;
    document.getElementById('inspMeta').textContent = `${t.id} • Provider: ${t.provider_id} • Lease #${t.lease_token} • Retries: ${t.retry_count}/${t.max_retries} • Rework: ${t.rework_count}/${t.max_rework_cycles}`;

    const actions = [];
    if (t.state === 'AWAITING_APPROVAL') {
      actions.push(`<button class="btn btn-ok" onclick="taskAction('${escapeHtml(t.id)}','approve')">Approve</button>`);
      actions.push(`<button class="btn btn-warn" onclick="taskAction('${escapeHtml(t.id)}','rework')">Request Rework</button>`);
      actions.push(`<button class="btn btn-danger" onclick="taskAction('${escapeHtml(t.id)}','reject')">Reject</button>`);
    } else if (t.state === 'PAUSED') {
      actions.push(`<button class="btn btn-primary" onclick="taskAction('${escapeHtml(t.id)}','resume')">Resume</button>`);
      actions.push(`<button class="btn btn-danger" onclick="taskAction('${escapeHtml(t.id)}','cancel')">Cancel</button>`);
    } else if (!['COMPLETED', 'FAILED', 'ESCALATED', 'CANCELLED'].includes(t.state)) {
      actions.push(`<button class="btn btn-secondary" onclick="taskAction('${escapeHtml(t.id)}','pause')">Pause</button>`);
      actions.push(`<button class="btn btn-danger" onclick="taskAction('${escapeHtml(t.id)}','cancel')">Cancel</button>`);
    }
    document.getElementById('inspActions').innerHTML = actions.join('');

    const tl = ledgers.task_ledger || {};
    const pl = ledgers.progress_ledger || {};
    document.getElementById('tab-overview').innerHTML = `
      <div class="kv-grid">
        <div class="kv-box"><div class="kv-label">Baseline Commit</div><div class="kv-val">${escapeHtml(t.baseline_commit || '-')}</div></div>
        <div class="kv-box"><div class="kv-label">MAST Failure</div><div class="kv-val">${escapeHtml(t.mast_failure_code || 'NONE')}</div></div>
        <div class="kv-box"><div class="kv-label">Progress Step</div><div class="kv-val">${escapeHtml(pl.current_step || '-')} (loops=${pl.loop_count || 0})</div></div>
        <div class="kv-box"><div class="kv-label">Stall Monitor</div><div class="kv-val">${pl.stalled ? escapeHtml(pl.stall_reason) : 'Healthy'}</div></div>
      </div>
      ${t.error_message ? `<pre class="code-block" style="color:#f87171">${escapeHtml(t.error_message)}</pre>` : ''}
      <h4>Description</h4>
      <pre class="code-block">${escapeHtml(t.description || '(none)')}</pre>
      <h4>Task Ledger (Facts / Plan / Rework Feedback)</h4>
      <pre class="code-block">${escapeHtml(JSON.stringify(tl, null, 2))}</pre>
    `;

    let debateHtml = '';
    if (debateRes && (debateRes.telemetry || debateRes.resolution_decision || (debateRes.rounds && debateRes.rounds.length))) {
      const tel = debateRes.telemetry || {};
      const dec = debateRes.resolution_decision || {};
      const plan = debateRes.synthesized_plan || null;
      const rounds = debateRes.rounds || [];
      debateHtml += `
        <div class="kv-grid" style="margin-bottom:10px">
          <div class="kv-box"><div class="kv-label">Resolution</div><div class="kv-val">${escapeHtml(dec.outcome || tel.plan_acceptance_outcome || '-')} (validated=${Boolean(debateRes.validated)})</div></div>
          <div class="kv-box"><div class="kv-label">Claims</div><div class="kv-val">Supported=${tel.claims_supported ?? 0} / Refuted=${tel.claims_refuted ?? 0} / Unresolved=${tel.claims_unresolved ?? 0}</div></div>
          <div class="kv-box"><div class="kv-label">Debate Budget</div><div class="kv-val">Rounds=${tel.debate_rounds ?? rounds.length} &bull; Calls=${tel.provider_calls ?? 0} &bull; Tokens=${escapeHtml(tel.observable_token_usage || 'UNKNOWN')}</div></div>
          <div class="kv-box"><div class="kv-label">Plan SHA-256</div><div class="kv-val">${escapeHtml((debateRes.plan_sha256 || '-').slice(0, 16))}</div></div>
        </div>`;
      if (rounds.length) {
        debateHtml += '<h4>Structured Debate Rounds</h4>' + rounds.map(r => {
          const claims = (r.submissions || []).flatMap(sub => (sub.claims || []).map(c =>
            `<li><code>${escapeHtml(sub.agent_role)}</code> <strong>${escapeHtml(c.claim_id)}</strong> [${escapeHtml(c.status)}]: ${escapeHtml(c.statement)}</li>`
          )).join('');
          const verifs = (r.executed_verifications || []).map(v =>
            `<div class="muted">Verification: <code>${escapeHtml(v.command)}</code> &rarr; exit=${v.exit_code} verified=${v.verified}</div>`
          ).join('');
          return `<div class="kv-box" style="margin-bottom:8px">
            <div class="kv-label">Round ${r.round} &bull; Supported=${r.supported_claims} Refuted=${r.refuted_claims} Blocking=${r.active_blocking_issues}</div>
            ${claims ? `<ul style="margin:6px 0;padding-left:18px">${claims}</ul>` : ''}
            ${verifs}
          </div>`;
        }).join('');
      }
      if (plan) {
        debateHtml += `<h4>Synthesized DAG Plan</h4><pre class="code-block">${escapeHtml(JSON.stringify(plan, null, 2))}</pre>`;
      }
    }

    const subs = (debateRes && debateRes.submissions && debateRes.submissions.length) ? debateRes.submissions : hyps;
    const subsHtml = subs.length
      ? '<h4>Blinded Commit-Reveal Submissions</h4>' + subs.map(h => `
          <div class="kv-box" style="margin-bottom:8px">
            <div class="kv-label">${escapeHtml(h.agent_role)} &bull; Round ${h.round} &bull; ${h.revealed ? 'REVEALED' : 'BLINDED'} &bull; ${escapeHtml(h.provider_id || '')}</div>
            <div class="muted">SHA-256 Commit: ${escapeHtml(h.commitment_sha256 || h.canonical_sha256 || '')}</div>
            <pre class="code-block">${escapeHtml(h.revealed ? h.payload_json : '[REDACTED UNTIL PEER COMMITS]')}</pre>
          </div>
        `).join('')
      : (debateHtml ? '' : '<div class="empty-state">Trivial fast-path or no Sublead hypotheses recorded yet.</div>');

    document.getElementById('tab-hypotheses').innerHTML = debateHtml + subsHtml;

    const childList = (childrenRes && childrenRes.children) ? childrenRes.children : [];
    const attemptsMap = (childrenRes && childrenRes.attempts) ? childrenRes.attempts : {};
    const p3Tel = (childrenRes && childrenRes.telemetry) ? childrenRes.telemetry : null;
    const intQueue = (intRes && intRes.queue) ? intRes.queue : [];
    const intCP = (intRes && intRes.checkpoint) ? intRes.checkpoint : null;
    let p3Html = '';
    if (p3Tel) {
      p3Html += `
        <div class="kv-grid" style="margin-bottom:10px">
          <div class="kv-box"><div class="kv-label">Child DAG</div><div class="kv-val">${p3Tel.completed_children}/${p3Tel.total_children} done (fail=${p3Tel.failed_children}, blk=${p3Tel.blocked_children})</div></div>
          <div class="kv-box"><div class="kv-label">Concurrency</div><div class="kv-val">Peak ${p3Tel.peak_concurrent_workers} / Eff ${p3Tel.effective_concurrency} (Req ${p3Tel.requested_concurrency})</div></div>
          <div class="kv-box"><div class="kv-label">Timing (ms)</div><div class="kv-val">Wait=${p3Tel.queue_wait_total_ms} &bull; Exec=${p3Tel.execution_total_ms} &bull; Int=${p3Tel.integration_total_ms} &bull; Ver=${p3Tel.verification_total_ms}</div></div>
          <div class="kv-box"><div class="kv-label">RSS / Sandbox</div><div class="kv-val">${escapeHtml(p3Tel.sandbox_backend || '-')} &bull; Tree ${((p3Tel.sampled_peak_tree_rss_bytes || 0) / (1024 * 1024)).toFixed(1)} MiB</div></div>
        </div>`;
    }
    if (childList.length) {
      p3Html += '<h4>Child Task DAG</h4>' + childList.map(c => {
        const atts = attemptsMap[c.id] || [];
        return `<div class="kv-box" style="margin-bottom:8px">
          <div class="kv-label">${escapeHtml(c.plan_task_id)} (${escapeHtml(c.id)}) &bull; <span class="state-badge state-${escapeHtml(c.state)}">${escapeHtml(c.state)}</span></div>
          <div class="kv-val"><strong>${escapeHtml(c.title)}</strong></div>
          <div class="muted">Role: ${escapeHtml(c.assigned_worker_role || '-')} (${escapeHtml(c.assigned_worker_id || 'unassigned')}) &bull; Provider: ${escapeHtml(c.provider_id)} &bull; Attempts: ${atts.length} &bull; Retries: ${c.retry_count}/${c.max_retries} &bull; Rework: ${c.rework_count}/${c.max_rework_cycles}</div>
          <div class="muted">Deps: ${escapeHtml((c.dependencies || []).join(', ') || 'none')} &bull; Scope: ${escapeHtml((c.authorized_scope || []).join(', ') || '-')}</div>
          ${c.integrated_commit ? `<div class="muted">Integrated Commit: ${escapeHtml(c.integrated_commit)}</div>` : ''}
          ${c.error_message ? `<div class="muted" style="color:#f87171">${escapeHtml(c.mast_failure_code || '')} ${escapeHtml(c.error_message)}</div>` : ''}
        </div>`;
      }).join('');
    } else {
      p3Html += '<div class="empty-state">No P3 child tasks materialized for this task (trivial fast-path or pre-execution).</div>';
    }
    if (intCP || intQueue.length) {
      p3Html += '<h4>Serialized Candidate Integration</h4>';
      if (intCP) {
        p3Html += `<div class="kv-box" style="margin-bottom:8px"><div class="kv-label">Candidate Checkpoint</div><div class="muted">Commit: ${escapeHtml(intCP.candidate_commit)} &bull; Integrated: ${escapeHtml((intCP.integrated_child_ids || []).join(', ') || 'none')}</div></div>`;
      }
      if (intQueue.length) {
        p3Html += intQueue.map(it => `<div class="event-row">Queue ${escapeHtml(it.id)} child=${escapeHtml(it.child_task_id)} att#${it.attempt_number} &rarr; <strong>${escapeHtml(it.state)}</strong> commit=${escapeHtml(it.integrated_commit || '-')}</div>`).join('');
      }
    }
    document.getElementById('tab-children').innerHTML = p3Html;

    document.getElementById('tab-diff').innerHTML = renderDiff(diffRes.diff || '');

    document.getElementById('tab-evidence').innerHTML = evidence.length
      ? evidence.map(ev => `
          <div class="kv-box" style="margin-bottom:10px">
            <div class="kv-label">${escapeHtml(ev.step)} &bull; exit=${ev.exit_code} &bull; verified=${ev.verified} &bull; ${ev.duration_ms}ms</div>
            <div class="muted">Command: <code>${escapeHtml(ev.command)}</code></div>
            <div class="muted">Commit: ${escapeHtml(ev.commit_sha)} &bull; Artifact SHA-256: ${escapeHtml(ev.artifact_hash)}</div>
            <pre class="code-block">${escapeHtml((ev.stdout_excerpt || '') + (ev.stderr_excerpt ? '\n--- STDERR ---\n' + ev.stderr_excerpt : ''))}</pre>
          </div>
        `).join('')
      : '<div class="empty-state">No verification evidence recorded yet.</div>';
  } catch (e) {
    if (e.kind !== 'auth_401' && e.kind !== 'auth_403') {
      console.warn('loadTaskDetails failed:', sanitizeMessage(e.message));
    }
  }
}

function renderDiff(diff) {
  if (!diff.trim()) return '<div class="empty-state">No file changes recorded yet.</div>';
  const lines = diff.split('\n').map(line => {
    const esc = escapeHtml(line);
    if (line.startsWith('+') && !line.startsWith('+++')) return `<span class="diff-add">${esc}</span>`;
    if (line.startsWith('-') && !line.startsWith('---')) return `<span class="diff-del">${esc}</span>`;
    if (line.startsWith('@@')) return `<span class="diff-hunk">${esc}</span>`;
    return esc;
  });
  return `<pre class="code-block">${lines.join('\n')}</pre>`;
}

async function taskAction(taskId, action) {
  const reason = `${action} via dashboard`;
  try {
    await api(`/api/v1/tasks/${encodeURIComponent(taskId)}/${action}`, {
      method: 'POST',
      body: JSON.stringify({ actor: 'mobile_operator', reason }),
    });
    await Promise.all([refreshTasks(), refreshHealth()]);
  } catch (e) {
    if (e.kind !== 'auth_401' && e.kind !== 'auth_403') {
      setDashboardBanner(`Task ${action} failed: ${sanitizeMessage(e.message)}`, 'error');
    }
  }
}

function scheduleSSERefresh() {
  if (authState !== AuthState.AUTHENTICATED) return;
  if (sseRefreshTimer !== null) return;
  sseRefreshTimer = setTimeout(() => {
    sseRefreshTimer = null;
    if (authState !== AuthState.AUTHENTICATED) return;
    refreshTasks();
    refreshHealth();
    refreshPool();
    refreshNodes();
  }, 250);
}

function dispatchSSEFrame(frame) {
  if (!frame.data) return;
  const parsedId = frame.id ? parseInt(frame.id, 10) : NaN;
  if (!Number.isNaN(parsedId)) {
    if (parsedId <= lastSeq) {
      // Deduplicate already-processed sequence IDs cleanly.
      return;
    }
    lastSeq = parsedId;
  }
  try {
    const ev = JSON.parse(frame.data);
    if (typeof ev.seq === 'number') {
      if (Number.isNaN(parsedId) && ev.seq <= lastSeq) {
        return;
      }
      if (ev.seq > lastSeq) lastSeq = ev.seq;
    }
    const feed = document.getElementById('eventFeed');
    if (feed) {
      const row = document.createElement('div');
      row.className = 'event-row';
      row.dataset.eventSeq = String(ev.seq ?? parsedId ?? '');
      row.textContent = `[#${ev.seq}] ${ev.type} task=${ev.task_id || '-'} actor=${ev.actor} ${ev.payload_json}`;
      feed.prepend(row);
      while (feed.children.length > 60) feed.removeChild(feed.lastChild);
    }
  } catch {}
  scheduleSSERefresh();
}

function scheduleSSEReconnect(gen) {
  if (gen !== sessionGeneration || authState !== AuthState.AUTHENTICATED) {
    return;
  }
  const delay = Math.min(SSE_MAX_BACKOFF_MS, SSE_BASE_BACKOFF_MS * Math.pow(2, sseAttempt));
  sseAttempt = Math.min(sseAttempt + 1, 10);
  setSSEBadge('reconnecting', `SSE: Reconnecting (${Math.round(delay / 1000)}s)`, 'pill-warn');
  sseReconnectTimer = setTimeout(() => {
    sseReconnectTimer = null;
    if (gen === sessionGeneration && authState === AuthState.AUTHENTICATED) {
      connectSSE(gen);
    }
  }, delay);
}

async function connectSSE(gen = sessionGeneration) {
  if (gen !== sessionGeneration || authState !== AuthState.AUTHENTICATED || !activeToken) {
    return;
  }

  // Always close any previous SSE stream before establishing a replacement without resetting backoff.
  disconnectSSE('connecting', 'SSE: Connecting', 'pill-warn', false);
  const connId = ++sseConnectionId;
  const controller = new AbortController();
  sseAbortController = controller;

  const headers = {
    'Authorization': 'Bearer ' + activeToken,
    'Accept': 'text/event-stream',
  };
  if (lastSeq > 0) {
    headers['Last-Event-ID'] = String(lastSeq);
  }

  try {
    // Strictly header-authenticated fetch stream; never put bearer token in URL query string.
    const res = await fetch('/api/v1/events', {
      method: 'GET',
      headers,
      cache: 'no-store',
      signal: controller.signal,
    });

    if (connId !== sseConnectionId || gen !== sessionGeneration) return;

    if (res.status === 401) {
      handleUnauthorized('sse', 'GET', gen);
      return;
    }
    if (res.status === 403) {
      handleForbidden('sse', gen);
      return;
    }
    if (!res.ok || !res.body) {
      setDashboardBanner(`Event stream error (HTTP ${res.status}). Reconnecting with backoff.`, 'warn');
      scheduleSSEReconnect(gen);
      return;
    }

    sseAttempt = 0;
    setSSEBadge('connected', 'SSE: Connected', 'pill-ok');
    setDashboardBanner('');

    const reader = res.body.getReader();
    const decoder = new TextDecoder('utf-8');
    let buffer = '';
    let frame = { id: '', event: '', dataLines: [] };

    const flushFrame = () => {
      if (frame.dataLines.length > 0) {
        dispatchSSEFrame({
          id: frame.id,
          event: frame.event || 'message',
          data: frame.dataLines.join('\n'),
        });
      }
      frame = { id: '', event: '', dataLines: [] };
    };

    while (connId === sseConnectionId && gen === sessionGeneration && authState === AuthState.AUTHENTICATED) {
      const { value, done } = await reader.read();
      if (done) break;
      buffer += decoder.decode(value, { stream: true });

      let nlIdx;
      while ((nlIdx = buffer.indexOf('\n')) !== -1) {
        let line = buffer.slice(0, nlIdx);
        buffer = buffer.slice(nlIdx + 1);
        if (line.endsWith('\r')) line = line.slice(0, -1);

        if (line === '') {
          flushFrame();
          continue;
        }
        if (line.startsWith(':')) {
          continue; // SSE comment / keepalive
        }
        const colon = line.indexOf(':');
        const field = colon === -1 ? line : line.slice(0, colon);
        let val = colon === -1 ? '' : line.slice(colon + 1);
        if (val.startsWith(' ')) val = val.slice(1);

        if (field === 'id') {
          frame.id = val;
        } else if (field === 'event') {
          frame.event = val;
        } else if (field === 'data') {
          frame.dataLines.push(val);
        }
      }
    }

    if (connId === sseConnectionId && gen === sessionGeneration && authState === AuthState.AUTHENTICATED) {
      scheduleSSEReconnect(gen);
    }
  } catch (err) {
    if (err && err.name === 'AbortError') return;
    if (connId !== sseConnectionId || gen !== sessionGeneration || authState !== AuthState.AUTHENTICATED) return;
    setDashboardBanner(classifyFetchFailure(err), 'warn');
    scheduleSSEReconnect(gen);
  }
}

async function startDashboardServices(gen) {
  if (gen !== sessionGeneration || authState !== AuthState.AUTHENTICATED) return;
  stopPolling();

  await Promise.all([
    refreshPool(),
    refreshProjects(),
    refreshNodes(),
    refreshTasks(),
  ]);

  if (gen !== sessionGeneration || authState !== AuthState.AUTHENTICATED) return;
  connectSSE(gen);

  pollTimer = setInterval(() => {
    if (gen !== sessionGeneration || authState !== AuthState.AUTHENTICATED) {
      stopPolling();
      return;
    }
    refreshHealth();
    refreshPool();
    refreshNodes();
  }, POLL_INTERVAL_MS);
}

// Expose read-only state diagnostics (never exposing token bytes) for verification & debugging.
window.__haiseAuthState = () => ({
  state: authState,
  sseStatus,
  lastSeq,
  authenticated: authState === AuthState.AUTHENTICATED,
});

// Wire authentication UI controls
document.getElementById('authForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  const input = document.getElementById('authTokenInput');
  await authenticate(input ? input.value : '');
});

document.getElementById('btnAuthClear').addEventListener('click', () => {
  const input = document.getElementById('authTokenInput');
  if (input) {
    input.value = '';
    input.focus();
  }
  if (authState === AuthState.AUTH_ERROR || authState === AuthState.CONNECTION_ERROR) {
    transitionAuthState(AuthState.UNAUTHENTICATED, '', 'info');
  }
});

document.getElementById('btnLogout').addEventListener('click', () => {
  logout();
});

document.getElementById('btnRetryConnection').addEventListener('click', async () => {
  if (authState !== AuthState.AUTHENTICATED) return;
  setDashboardBanner('');
  await Promise.all([refreshHealth(), refreshPool(), refreshProjects(), refreshNodes(), refreshTasks()]);
  connectSSE(sessionGeneration);
});

// Wire dashboard tabs, modals, and filters
document.querySelectorAll('.tab').forEach(btn => {
  btn.addEventListener('click', () => {
    document.querySelectorAll('.tab').forEach(b => b.classList.remove('active'));
    document.querySelectorAll('.tab-panel').forEach(p => p.classList.remove('active'));
    btn.classList.add('active');
    document.getElementById('tab-' + btn.dataset.tab).classList.add('active');
  });
});

document.getElementById('btnOpenProjectModal').onclick = () => document.getElementById('projectModal').classList.remove('hidden');
document.getElementById('btnOpenTaskModal').onclick = () => document.getElementById('taskModal').classList.remove('hidden');
document.querySelectorAll('[data-close]').forEach(el => {
  el.onclick = () => document.getElementById(el.dataset.close).classList.add('hidden');
});

document.getElementById('projectFilter').onchange = refreshTasks;
document.getElementById('stateFilter').onchange = refreshTasks;

document.getElementById('projectForm').onsubmit = async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  try {
    await api('/api/v1/projects', {
      method: 'POST',
      body: JSON.stringify({
        name: fd.get('name'),
        repo_path: fd.get('repo_path'),
        default_branch: fd.get('default_branch'),
        verify_command: fd.get('verify_command'),
        require_approval: fd.get('require_approval') === 'on',
      }),
    });
    document.getElementById('projectModal').classList.add('hidden');
    e.target.reset();
    await refreshProjects();
  } catch (err) {
    if (err.kind !== 'auth_401' && err.kind !== 'auth_403') {
      setDashboardBanner(`Register project failed: ${sanitizeMessage(err.message)}`, 'error');
    }
  }
};

document.getElementById('taskForm').onsubmit = async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  const payload = {
    project_id: fd.get('project_id'),
    title: fd.get('title'),
    description: fd.get('description'),
    complexity: fd.get('complexity'),
    provider_id: fd.get('provider_id'),
    verify_command: fd.get('verify_command'),
    require_approval: fd.get('require_approval') === 'on',
  };
  if (fd.get('sublead_a_provider_id')) payload.sublead_a_provider_id = fd.get('sublead_a_provider_id');
  if (fd.get('sublead_b_provider_id')) payload.sublead_b_provider_id = fd.get('sublead_b_provider_id');
  try {
    const created = await api('/api/v1/tasks', {
      method: 'POST',
      body: JSON.stringify(payload),
    });
    document.getElementById('taskModal').classList.add('hidden');
    e.target.reset();
    selectedTaskId = created.id;
    await refreshTasks();
  } catch (err) {
    if (err.kind !== 'auth_401' && err.kind !== 'auth_403') {
      setDashboardBanner(`Submit task failed: ${sanitizeMessage(err.message)}`, 'error');
    }
  }
};

// Bootstrap: scrub legacy localStorage token; never fire dashboard requests or SSE before auth succeeds.
(async () => {
  scrubLegacyStorage();
  const saved = readSessionToken();
  if (saved) {
    await authenticate(saved, { fromReload: true });
  } else {
    transitionAuthState(AuthState.UNAUTHENTICATED, '', 'info');
    setSSEBadge('paused', 'SSE: Paused', 'pill-neutral');
  }
})();
