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
    if (h.pool) renderPoolSnapshot(h.pool);
  } catch (e) {
    console.warn('health check failed', e);
  }
}

async function refreshPool() {
  try {
    const p = await api('/api/v1/pool');
    renderPoolSnapshot(p);
  } catch (e) {
    console.warn('pool refresh failed', e);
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
    slotsEl.innerHTML = slots.map(s => `
      <div class="kv-box">
        <div class="kv-label">${escapeHtml(s.worker_id)} &bull; ${s.busy ? 'BUSY' : 'IDLE'}</div>
        <div class="kv-val">${s.busy ? `<strong>${escapeHtml(s.assigned_role || '-')}</strong> (${escapeHtml(s.child_task_id || '-')})` : 'Available slot'}</div>
        <div class="muted">${s.busy ? `${escapeHtml(s.provider_id || '')} att #${s.attempt_number || 0}` : escapeHtml(s.node_id || '')}</div>
      </div>
    `).join('');
  }
  if (decEl) {
    const decs = (p.recent_decisions || []).slice(-10).reverse();
    decEl.innerHTML = decs.length
      ? decs.map(d => `<div class="event-row">[${d.admitted ? 'ADMIT' : 'DEFER'}] child=${escapeHtml(d.child_task_id)} reason=${escapeHtml(d.reason_code)} (${d.active_workers}/${d.effective_cap}) ${escapeHtml(d.reason_detail)}</div>`).join('')
      : '<div class="muted">No admission decisions recorded yet.</div>';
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
  let snap = null;
  try {
    snap = await api('/api/v1/cluster');
  } catch {
    const legacy = await api('/api/v1/nodes');
    snap = { nodes: legacy, online_nodes: legacy.filter(x => x.status === 'online').length, global_active_workers: 0, global_max_workers: 4, active_assignments: [] };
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
  let reason = `${action} via dashboard`;
  if (['quarantine', 'revoke'].includes(action)) {
    reason = prompt(`Reason to ${action} node ${nodeId}:`) || reason;
  }
  await api(`/api/v1/cluster/nodes/${encodeURIComponent(nodeId)}/${action}`, {
    method: 'POST',
    body: JSON.stringify({ actor: 'mobile_operator', reason }),
  });
  await refreshNodes();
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
    const [detail, diffRes, evidence, hyps, ledgers, debateRes, childrenRes, intRes] = await Promise.all([
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/diff`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/evidence`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/hypotheses`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/ledgers`),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/debate`).catch(() => null),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/children`).catch(() => null),
      api(`/api/v1/tasks/${encodeURIComponent(taskId)}/integration`).catch(() => null),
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
          <div class="kv-box"><div class="kv-label">RSS / Sandbox</div><div class="kv-val">${escapeHtml(p3Tel.sandbox_backend || '-')} &bull; Tree ${( (p3Tel.sampled_peak_tree_rss_bytes || 0)/(1024*1024)).toFixed(1)} MiB</div></div>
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
    refreshPool();
    refreshNodes();
  };

  for (const evType of [
    'project.registered','task.submitted','task.lease_acquired','task.state_changed',
    'evidence.recorded','hypothesis.committed','hypotheses.revealed',
    'debate.round_completed','debate.plan_synthesized','supervisor.shadow_evaluated','task.recovered',
    'p3.graph_materialized','p3.child_admitted','p3.admission_deferred',
    'p3.child_started','p3.child_state_changed','p3.child_recovered','p3.child_blocked',
    'p3.integration_queued','p3.child_integrated','p3.integration_conflict',
    'p4.enrollment_token_created','p4.node_enrolled','p4.node_policy_updated',
    'p4.node_status_changed','p4.node_offline','p4.node_revoked','p4.node_token_rotated',
    'p4.assignment_created','p4.assignment_progress','p4.artifact_received',
    'p4.assignment_completed','p4.assignment_failed','p4.assignment_expired','p4.assignment_recovered'
  ]) {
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
  await Promise.all([refreshHealth(), refreshPool(), refreshProjects(), refreshNodes(), refreshTasks()]);
  connectSSE();
  setInterval(() => { refreshHealth(); refreshPool(); refreshNodes(); }, 10000);
})();
