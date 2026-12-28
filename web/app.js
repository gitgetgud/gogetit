'use strict';

const $ = (sel) => document.querySelector(sel);
const jobs = new Map(); // id -> { job, el }
let events = null;

// ---- helpers -------------------------------------------------------------

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function fmtBytes(n) {
  if (n < 0 || !Number.isFinite(n)) return '?';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let i = 0;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
  return `${i === 0 ? n : n.toFixed(n < 10 ? 2 : 1)} ${units[i]}`;
}

function fmtDuration(s) {
  if (s < 0) return '';
  const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), sec = s % 60;
  const pad = (v) => String(v).padStart(2, '0');
  return h > 0 ? `${h}:${pad(m)}:${pad(sec)}` : `${m}:${pad(sec)}`;
}

function fmtAgo(iso) {
  const secs = Math.max(0, (Date.now() - new Date(iso).getTime()) / 1000);
  if (secs < 60) return 'just now';
  if (secs < 3600) return `${Math.floor(secs / 60)} min ago`;
  if (secs < 86400) return `${Math.floor(secs / 3600)} h ago`;
  return new Date(iso).toLocaleDateString();
}

function showError(node, message) {
  node.textContent = message || '';
  node.hidden = !message;
}

async function api(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: body ? { 'Content-Type': 'application/json' } : {},
    body: body ? JSON.stringify(body) : undefined,
  });
  let data = null;
  try { data = await res.json(); } catch { /* empty or non-JSON body */ }
  if (res.status === 401) {
    showLogin();
    throw new Error('Please log in.');
  }
  if (!res.ok) throw new Error((data && data.error) || `Request failed (${res.status})`);
  return data;
}

// ---- download list -------------------------------------------------------

const STATUS_LABEL = { queued: 'Queued', running: 'Downloading', paused: 'Paused', done: 'Done', failed: 'Failed' };

function describe(job) {
  const parts = [];
  const known = job.size >= 0;
  const conns = (n) => `${n} connection${n === 1 ? '' : 's'}`;
  switch (job.status) {
    case 'running':
      parts.push(known ? `${fmtBytes(job.downloaded)} of ${fmtBytes(job.size)}` : fmtBytes(job.downloaded));
      if (known && job.size > 0) parts.push(`${Math.floor((job.downloaded / job.size) * 100)}%`);
      parts.push(`${fmtBytes(job.speed)}/s`);
      if (job.eta >= 0) parts.push(`${fmtDuration(job.eta)} left`);
      if (job.active_connections > 0) {
        parts.push(job.active_connections === job.connections
          ? conns(job.connections)
          : `${job.active_connections} of ${conns(job.connections)}`);
      }
      break;
    case 'done':
      parts.push(fmtBytes(job.size));
      if (job.finished_at) parts.push(`finished ${fmtAgo(job.finished_at)}`);
      break;
    default:
      if (job.downloaded > 0) {
        parts.push(known ? `${fmtBytes(job.downloaded)} of ${fmtBytes(job.size)}` : fmtBytes(job.downloaded));
      } else if (known) {
        parts.push(fmtBytes(job.size));
      }
      parts.push(conns(job.connections));
      if (job.status === 'paused' && job.downloaded > 0 && !job.resumable) parts.push('will start over (server cannot resume)');
  }
  if (job.source && job.source !== 'web') parts.push(`from ${job.source}`);
  return parts.join(' · ');
}

function originOf(job) {
  let host = '';
  try { host = new URL(job.url).host; } catch { /* keep empty */ }
  return job.folder ? `${host} → ${job.folder}/` : host;
}

function actionButton(label, handler, className) {
  const btn = el('button', className, label);
  btn.type = 'button';
  btn.addEventListener('click', async () => {
    btn.disabled = true;
    try { await handler(); } catch (err) { alert(err.message); } finally { btn.disabled = false; }
  });
  return btn;
}

function buildActions(job) {
  const id = encodeURIComponent(job.id);
  const post = (action) => () => api('POST', `/api/downloads/${id}/${action}`);
  const buttons = [];
  if (job.status === 'running' || job.status === 'queued') buttons.push(actionButton('Pause', post('pause')));
  if (job.status === 'paused') buttons.push(actionButton('Resume', post('resume')));
  if (job.status === 'failed') buttons.push(actionButton('Retry', post('retry')));
  if (job.status === 'done') {
    buttons.push(actionButton('Hide', () => api('DELETE', `/api/downloads/${id}`)));
    buttons.push(actionButton('Delete file', async () => {
      if (confirm(`Delete "${job.filename}" from the server?`)) await api('DELETE', `/api/downloads/${id}?delete_file=1`);
    }, 'danger'));
  } else {
    buttons.push(actionButton('Remove', async () => {
      if (job.downloaded === 0 || confirm(`Remove "${job.filename}" and discard what was downloaded?`)) {
        await api('DELETE', `/api/downloads/${id}`);
      }
    }, 'danger'));
  }
  return buttons;
}

function createRow(job) {
  const row = el('li', 'job');
  const main = el('div', 'job-main');
  const title = el('div', 'job-title');
  const name = el('span', 'job-name');
  const chip = el('span', 'chip');
  const origin = el('span', 'job-origin');
  title.append(name, chip, origin);
  const bar = el('div', 'bar');
  const fill = el('div', 'bar-fill');
  bar.append(fill);
  bar.setAttribute('role', 'progressbar');
  bar.setAttribute('aria-valuemin', '0');
  bar.setAttribute('aria-valuemax', '100');
  const meta = el('div', 'job-meta');
  const error = el('div', 'job-error');
  main.append(title, bar, meta, error);
  const actions = el('div', 'job-actions');
  row.append(main, actions);
  return { el: row, name, chip, origin, bar, fill, meta, error, actions, status: null, filename: null };
}

function updateRow(view, job) {
  view.el.dataset.status = job.status;
  view.name.textContent = job.filename;
  view.name.title = job.url;
  view.chip.textContent = STATUS_LABEL[job.status] || job.status;
  view.origin.textContent = originOf(job);
  view.meta.textContent = describe(job);
  showError(view.error, job.status === 'failed' ? job.error : '');

  const known = job.size > 0;
  const pct = job.status === 'done' ? 100 : known ? Math.min(100, (job.downloaded / job.size) * 100) : 0;
  view.bar.classList.toggle('unknown', job.size < 0 && job.status === 'running');
  view.fill.style.width = `${pct}%`;
  view.bar.setAttribute('aria-label', `Progress of ${job.filename}`);
  if (known || job.status === 'done') view.bar.setAttribute('aria-valuenow', String(Math.floor(pct)));
  else view.bar.removeAttribute('aria-valuenow');

  // Buttons are rebuilt only when they would change, so focus and clicks survive progress updates.
  if (view.status !== job.status || view.filename !== job.filename) {
    view.actions.replaceChildren(...buildActions(job));
    view.status = job.status;
    view.filename = job.filename;
  }
}

function upsert(job, { append = false } = {}) {
  let entry = jobs.get(job.id);
  if (!entry) {
    entry = { job, view: createRow(job) };
    jobs.set(job.id, entry);
    if (append) $('#jobs').append(entry.view.el);
    else $('#jobs').prepend(entry.view.el); // newest on top
  }
  entry.job = job;
  updateRow(entry.view, job);
}

function removeJob(id) {
  const entry = jobs.get(id);
  if (!entry) return;
  entry.view.el.remove();
  jobs.delete(id);
}

function replaceAll(list) {
  const keep = new Set(list.map((j) => j.id));
  for (const id of [...jobs.keys()]) if (!keep.has(id)) removeJob(id);
  // The server lists oldest first; walking backwards puts the newest on top.
  for (let i = list.length - 1; i >= 0; i--) upsert(list[i], { append: true });
}

function refreshSummary() {
  let speed = 0, running = 0, queued = 0, done = 0;
  for (const { job } of jobs.values()) {
    if (job.status === 'running') { running++; speed += job.speed; }
    if (job.status === 'queued') queued++;
    if (job.status === 'done') done++;
  }
  const parts = [];
  if (running) parts.push(`${running} downloading at ${fmtBytes(speed)}/s`);
  if (queued) parts.push(`${queued} queued`);
  $('#stats').textContent = parts.join(' · ') || 'Idle';
  document.title = running ? `↓ ${fmtBytes(speed)}/s · gogetit` : 'gogetit';
  $('#empty').hidden = jobs.size > 0;
  $('#btn-clear').hidden = done === 0;
}

function connect() {
  if (events) events.close();
  events = new EventSource('/api/events');
  events.addEventListener('snapshot', (e) => { replaceAll(JSON.parse(e.data).jobs); refreshSummary(); });
  events.addEventListener('job', (e) => { upsert(JSON.parse(e.data)); refreshSummary(); });
  events.addEventListener('remove', (e) => { removeJob(JSON.parse(e.data).id); refreshSummary(); });
  events.onopen = () => { $('#offline').hidden = true; };
  events.onerror = async () => {
    $('#offline').hidden = false;
    // The browser reconnects by itself, unless the reason is a missing login.
    try {
      const s = await (await fetch('/api/session')).json();
      if (!s.authenticated) { events.close(); $('#offline').hidden = true; showLogin(); }
    } catch { /* server unreachable: keep waiting */ }
  };
}

// ---- add form ------------------------------------------------------------

$('#add-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const errorNode = $('#add-error');
  showError(errorNode, '');
  const urls = $('#add-urls').value.split(/\s+/).filter(Boolean);
  if (urls.length === 0) {
    showError(errorNode, 'Paste at least one link.');
    return;
  }
  const body = { items: urls.map((url) => ({ url })) };
  const folder = $('#add-folder').value.trim();
  if (folder) body.folder = folder;
  const connections = $('#add-connections').value;
  if (connections) body.connections = Number(connections);
  const submit = e.target.querySelector('button[type="submit"]');
  submit.disabled = true;
  try {
    await api('POST', '/api/downloads', body);
    $('#add-urls').value = '';
  } catch (err) {
    showError(errorNode, err.message);
  } finally {
    submit.disabled = false;
  }
});

$('#add-urls').addEventListener('input', () => showError($('#add-error'), ''));

$('#add-urls').addEventListener('keydown', (e) => {
  if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) $('#add-form').requestSubmit();
});

$('#btn-clear').addEventListener('click', () => api('POST', '/api/downloads/clear').catch((err) => alert(err.message)));

// ---- extensions dialog ---------------------------------------------------

let pairTimer = null;
let knownDevices = new Set();

function stopPairing() {
  clearInterval(pairTimer);
  pairTimer = null;
  $('#pair-active').hidden = true;
  $('#pair-idle').hidden = false;
}

async function loadDevices() {
  const { devices } = await api('GET', '/api/devices');
  const list = $('#devices');
  list.replaceChildren(...devices.map((d) => {
    const item = el('li');
    const info = el('div');
    info.append(el('div', 'device-name', d.name), el('div', 'muted', `paired ${fmtAgo(d.created_at)} · last used ${fmtAgo(d.last_seen)}`));
    const revoke = actionButton('Revoke', async () => {
      if (!confirm(`Revoke "${d.name}"? It will have to be paired again.`)) return;
      await api('DELETE', `/api/devices/${encodeURIComponent(d.id)}`);
      await loadDevices();
    }, 'danger');
    item.append(info, revoke);
    return item;
  }));
  $('#devices-empty').hidden = devices.length > 0;
  return devices;
}

$('#btn-devices').addEventListener('click', async () => {
  showError($('#pair-error'), '');
  $('#pair-done').hidden = true;
  stopPairing();
  try {
    const devices = await loadDevices();
    knownDevices = new Set(devices.map((d) => d.id));
    $('#dlg-devices').showModal();
  } catch (err) { if (!$('#dlg-login').open) alert(err.message); }
});

$('#dlg-devices').addEventListener('close', stopPairing);

$('#btn-pair').addEventListener('click', async () => {
  showError($('#pair-error'), '');
  $('#pair-done').hidden = true;
  try {
    const { code, expires_at: expiresAt } = await api('POST', '/api/pairing-codes');
    const expires = new Date(expiresAt).getTime();
    $('#pair-code').textContent = code;
    $('#pair-server').textContent = location.origin;
    $('#pair-idle').hidden = true;
    $('#pair-active').hidden = false;

    let ticks = 0;
    const tick = async () => {
      const left = Math.round((expires - Date.now()) / 1000);
      if (left <= 0) {
        stopPairing();
        showError($('#pair-error'), 'The code expired before it was used. Create a new one.');
        return;
      }
      $('#pair-expiry').textContent = `Works once, expires in ${fmtDuration(left)}.`;
      if (++ticks % 2 === 0) {
        // Notice when the extension has used the code.
        const devices = await loadDevices().catch(() => null);
        const added = devices && devices.find((d) => !knownDevices.has(d.id));
        if (added && pairTimer) {
          knownDevices.add(added.id);
          stopPairing();
          $('#pair-done').textContent = `Paired with "${added.name}".`;
          $('#pair-done').hidden = false;
        }
      }
    };
    clearInterval(pairTimer);
    pairTimer = setInterval(tick, 1000);
    tick();
  } catch (err) {
    showError($('#pair-error'), err.message);
  }
});

$('#btn-copy-server').addEventListener('click', async () => {
  const btn = $('#btn-copy-server');
  try {
    await navigator.clipboard.writeText(location.origin);
    btn.textContent = 'Copied';
  } catch {
    // Clipboard access needs HTTPS or localhost; select the text instead.
    getSelection().selectAllChildren($('#pair-server'));
    btn.textContent = 'Selected';
  }
  setTimeout(() => { btn.textContent = 'Copy'; }, 1500);
});

// ---- settings dialog -----------------------------------------------------

$('#btn-settings').addEventListener('click', async () => {
  showError($('#settings-error'), '');
  try {
    const s = await api('GET', '/api/settings');
    $('#set-concurrent').value = s.max_concurrent;
    $('#set-connections').value = s.default_connections;
    $('#set-limit').value = Math.round(s.speed_limit / 1024);
    $('#dlg-settings').showModal();
  } catch (err) { if (!$('#dlg-login').open) alert(err.message); }
});

$('#settings-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    await api('PUT', '/api/settings', {
      max_concurrent: Number($('#set-concurrent').value),
      default_connections: Number($('#set-connections').value),
      speed_limit: Math.round(Number($('#set-limit').value) * 1024),
    });
    $('#dlg-settings').close();
  } catch (err) {
    showError($('#settings-error'), err.message);
  }
});

// ---- login ---------------------------------------------------------------

function showLogin() {
  const dlg = $('#dlg-login');
  if (dlg.open) return;
  for (const other of document.querySelectorAll('dialog[open]')) other.close();
  showError($('#login-error'), '');
  dlg.showModal();
  $('#login-password').focus();
}

$('#dlg-login').addEventListener('cancel', (e) => e.preventDefault()); // no way around it

$('#login-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    const res = await fetch('/api/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ password: $('#login-password').value }),
    });
    if (!res.ok) throw new Error((await res.json()).error || 'Login failed');
    $('#login-password').value = '';
    $('#dlg-login').close();
    start();
  } catch (err) {
    showError($('#login-error'), err.message);
  }
});

$('#btn-logout').addEventListener('click', async () => {
  await fetch('/api/logout', { method: 'POST' });
  location.reload();
});

// ---- start ---------------------------------------------------------------

async function start() {
  let session;
  try {
    session = await (await fetch('/api/session')).json();
  } catch {
    $('#offline').hidden = false;
    setTimeout(start, 3000);
    return;
  }
  $('#btn-logout').hidden = !session.password_required;
  if (!session.authenticated) {
    showLogin();
    return;
  }
  connect();
}

// "finished 3 min ago" keeps ageing even when no events arrive.
setInterval(() => {
  for (const { job, view } of jobs.values()) if (job.status === 'done') view.meta.textContent = describe(job);
}, 30000);

start();
