let selectedTaskId = null;
let lastSeq = 0;
let eventSource = null;

async function api(path, opts = {}) {
  const token = localStorage.getItem('haise_token') || '';
  const headers = { ...(opts.headers || {}) };
  if (token) headers['Authorization'] = 'Bearer ' + token;
  if (opts.body && !headers['Content-Type']) headers['Content-Type'] = 'application/json';
  const res = await fetch(path, { ...opts, headers });
  if (res.status === 401) {
    const t = prompt('Enter HAISE bearer auth token:');
    if (t) {
      localStorage.setItem('haise_token', t.trim());
      return api(path, opts);
    }
  }
  const text = await res.text();
  let data = null;
  try { data = text ? JSON.parse(text) : {}; } catch { data = { raw: text }; }
  if (!res.ok) throw new Error(data.error || res.statusText);
  return data;
}

function escapeHtml(s) {
  return String(s ?? '').replace(/[&<>"']/g, c => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;'
  }[c]));
}

async function refreshHealth() {
  try {
    const h = await api('/api/v1/health');
    document.getElementById('rssBadge').textContent = `RSS: ${h.resources.process_rss_mb.toFixed(1)} MB`;
    if (h.hardware && h.hardware.total_ram_bytes) {
      const availMB = Math.round(h.hardware.avail_ram_bytes / (1024 * 1024));
      const totalMB = Math.round(h.hardware.total_ram_bytes / (1024 * 1024));
      document.getElementById('ramBadge').textContent = `Host RAM: ${availMB}/${totalMB} MB free`;
    }
  } catch (e) {
    console.warn('health check failed', e);
  }
}

async function refreshProjects() {
  const projects = await api('/api/v1/projects');
  const filterSel = document.getElementById('projectFilter');
  const modalSel = document.getElementById('taskProjectSelect');
  const prevFilter = filterSel.value;

  filterSel.innerHTML = '<option value="">All Projects</option>';
  modalSel.innerHTML = '';
  for (const p of projects) {
    const opt1 = new Option(`${p.name} (${p.repo_path})`, p.id);
    const opt2 = new Option(`${p.name}`, p.id);
    filterSel.add(opt1);
    modalSel.add(opt2);
  }
  filterSel.value = prevFilter;
}

async function refreshNodes() {
  const nodes = await api('/api/v1/nodes');
  const el = document.getElementById('nodeList');
  if (!nodes.length) {
    el.innerHTML = '<div class="muted">No registered nodes.</div>';
    return;
  }
  el.innerHTML = nodes.map(n => `
    <div class="kv-box">
      <div class="kv-label">${escapeHtml(n.role)} &bull; ${escapeHtml(n.status)}</div>
      <div class="kv-val"><strong>${escapeHtml(n.name)}</strong> (${escapeHtml(n.id)})</div>
      <div class="muted">Epoch ${n.lease_epoch} &bull; ${escapeHtml(n.capabilities?.cpu_cores || '?')} CPU / ${escapeHtml(n.capabilities?.ram_mb || '?')} MB</div>
    </div>
  `).join('');
}

async function refreshTasks() {
  const projId = document.getElementById('projectFilter').value;
  const stateFilter = document.getElementById('stateFilter').value;
  const tasks = await api(`/api/v1/tasks?project_id=${encodeURIComponent(projId)}`);

  const filtered = tasks.filter(t => {
    if (!stateFilter) return true;
    if (stateFilter === 'ACTIVE') return !['COMPLETED','FAILED','ESCALATED','CANCELLED','AWAITING_APPROVAL'].includes(t.state);
    if (stateFilter === 'FAILED_ESC') return ['FAILED','ESCALATED','CANCELLED'].includes(t.state);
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
}

async function selectTask(taskId) {
  selectedTaskId = taskId;
  await refreshTasks();
}

async function loadTaskDetails(taskId) {
  try {
    const [detail, diffRes, evidence, hyps, ledgers, debateRes] = await Promise.all([
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/diff`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/evidence`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/hypotheses`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/ledgers`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/debate`).catch(() => null),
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
      actions.push(`<button class="btn btn-ok" onclick="taskAction('${t.id}','approve')">Approve</button>`);
      actions.push(`<button class="btn btn-warn" onclick="taskAction('${t.id}','rework')">Request Rework</button>`);
      actions.push(`<button class="btn btn-danger" onclick="taskAction('${t.id}','reject')">Reject</button>`);
    } else if (t.state === 'PAUSED') {
      actions.push(`<button class="btn btn-primary" onclick="taskAction('${t.id}','resume')">Resume</button>`);
      actions.push(`<button class="btn btn-danger" onclick="taskAction('${t.id}','cancel')">Cancel</button>`);
    } else if (!['COMPLETED','FAILED','ESCALATED','CANCELLED'].includes(t.state)) {
      actions.push(`<button class="btn btn-secondary" onclick="taskAction('${t.id}','pause')">Pause</button>`);
      actions.push(`<button class="btn btn-danger" onclick="taskAction('${t.id}','cancel')">Cancel</button>`);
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
    console.warn('loadTaskDetails failed', e);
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
  let reason = '';
  if (['rework', 'reject', 'cancel'].includes(action)) {
    reason = prompt(`Reason for ${action}:`) || `${action} via dashboard`;
  } else {
    reason = `${action} via dashboard`;
  }
  await api(`/api/v1/tasks/${encodeURIComponent(taskId)}/${action}`, {
    method: 'POST',
    body: JSON.stringify({ actor: 'mobile_operator', reason }),
  });
  await Promise.all([refreshTasks(), refreshHealth()]);
}

function connectSSE() {
  if (eventSource) eventSource.close();
  const token = localStorage.getItem('haise_token') || '';
  const url = `/api/v1/events?after=${lastSeq}` + (token ? `&token=${encodeURIComponent(token)}` : '');
  const badge = document.getElementById('sseBadge');
  eventSource = new EventSource(url);

  eventSource.onopen = () => {
    badge.textContent = 'SSE: Connected';
    badge.className = 'pill pill-ok';
  };
  eventSource.onerror = () => {
    badge.textContent = 'SSE: Reconnecting';
    badge.className = 'pill pill-warn';
  };

  const handleEvent = (e) => {
    if (e.lastEventId) lastSeq = Math.max(lastSeq, parseInt(e.lastEventId, 10) || 0);
    try {
      const ev = JSON.parse(e.data);
      const feed = document.getElementById('eventFeed');
      const row = document.createElement('div');
      row.className = 'event-row';
      row.textContent = `[#${ev.seq}] ${ev.type} task=${ev.task_id || '-'} actor=${ev.actor} ${ev.payload_json}`;
      feed.prepend(row);
      while (feed.children.length > 60) feed.removeChild(feed.lastChild);
    } catch {}
    refreshTasks();
    refreshHealth();
  };

  for (const evType of ['project.registered','task.submitted','task.lease_acquired','task.state_changed','evidence.recorded','hypothesis.committed','hypotheses.revealed','debate.round_completed','debate.plan_synthesized','supervisor.shadow_evaluated','task.recovered']) {
    eventSource.addEventListener(evType, handleEvent);
  }
  eventSource.onmessage = handleEvent;
}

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
  const created = await api('/api/v1/tasks', {
    method: 'POST',
    body: JSON.stringify(payload),
  });
  document.getElementById('taskModal').classList.add('hidden');
  e.target.reset();
  selectedTaskId = created.id;
  await refreshTasks();
};

(async () => {
  await Promise.all([refreshHealth(), refreshProjects(), refreshNodes(), refreshTasks()]);
  connectSSE();
  setInterval(refreshHealth, 10000);
})();
