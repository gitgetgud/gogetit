'use strict';

const $ = (sel) => document.querySelector(sel);
let config = null;
let tab = null;
let pollTimer = null;

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function say(text, isError = false) {
  const node = $('#message');
  node.textContent = text;
  node.classList.toggle('error', isError);
  node.hidden = !text;
}

function setStatus(text, state) {
  const node = $('#status');
  node.textContent = text;
  node.dataset.state = state;
}

async function send(items, button) {
  const label = button.textContent;
  button.disabled = true;
  say('');
  try {
    await sendToServer(items, $('#connections').value);
    button.textContent = 'Sent';
    refreshDownloads();
  } catch (err) {
    say(err.message, true);
    button.textContent = label;
    if (err instanceof NotPairedError) showUnpaired();
  } finally {
    setTimeout(() => { button.textContent = label; button.disabled = false; }, 1200);
  }
}

// ---- detected media ------------------------------------------------------

function renderMedia(list) {
  const items = [...list].sort((a, b) => b.size - a.size || b.time - a.time);
  $('#media').replaceChildren(...items.map((m) => {
    const row = el('li');
    const info = el('div', 'info');
    const name = el('div', 'name', fileNameFromUrl(m.url));
    name.title = m.url;
    const meta = [m.type || 'media', m.size >= 0 ? fmtBytes(m.size) : 'size unknown'].join(' · ');
    info.append(name, el('div', 'meta', meta));
    const button = el('button', '', 'Send');
    button.type = 'button';
    button.addEventListener('click', () => send([{ url: m.url, referer: tab && tab.url }], button));
    row.append(info, button);
    return row;
  }));
  $('#media-empty').hidden = items.length > 0;
}

async function loadMedia() {
  if (!tab) return;
  const key = mediaKey(tab.id);
  renderMedia((await ext.storage.session.get(key))[key] || []);
}

ext.storage.onChanged.addListener((changes, area) => {
  if (area === 'session' && tab && changes[mediaKey(tab.id)]) {
    renderMedia(changes[mediaKey(tab.id)].newValue || []);
  }
});

// ---- downloads on the server ---------------------------------------------

function renderDownloads(jobs) {
  const order = { running: 0, queued: 1, paused: 2, failed: 3, done: 4 };
  const shown = jobs
    .filter((j) => j.status !== 'done' || Date.now() - new Date(j.finished_at).getTime() < 10 * 60 * 1000)
    .sort((a, b) => order[a.status] - order[b.status] || new Date(b.created_at) - new Date(a.created_at))
    .slice(0, 6);
  $('#downloads').replaceChildren(...shown.map((j) => {
    const row = el('li', 'download');
    const info = el('div', 'info');
    const name = el('div', 'name', j.filename);
    name.title = j.url;
    const pct = j.status === 'done' ? 100 : j.size > 0 ? Math.floor((j.downloaded / j.size) * 100) : 0;
    const bar = el('div', 'bar');
    const fill = el('div', 'fill');
    fill.style.width = `${pct}%`;
    fill.dataset.status = j.status;
    bar.append(fill);
    let meta;
    switch (j.status) {
      case 'running':
        meta = [j.size > 0 ? `${pct}%` : fmtBytes(j.downloaded), `${fmtBytes(j.speed)}/s`,
          `${j.active_connections || 1} conn.`].join(' · ');
        break;
      case 'failed': meta = `Failed: ${j.error}`; break;
      case 'done': meta = `Done · ${fmtBytes(j.size)}`; break;
      case 'paused': meta = `Paused${j.size > 0 ? ` at ${pct}%` : ''}`; break;
      default: meta = 'Queued';
    }
    info.append(name, bar, el('div', 'meta', meta));
    row.append(info);
    return row;
  }));
  $('#downloads-empty').hidden = shown.length > 0;
}

async function refreshDownloads() {
  try {
    const data = await apiFetch(config, 'GET', '/api/downloads');
    setStatus('Connected', 'ok');
    renderDownloads(data.jobs || []);
  } catch (err) {
    if (err instanceof NotPairedError) {
      showUnpaired(err.message);
      return;
    }
    setStatus('Unreachable', 'bad');
    say(err.message, true);
  }
}

// ---- start ---------------------------------------------------------------

function showUnpaired(message) {
  clearInterval(pollTimer);
  $('#main').hidden = true;
  $('#unpaired').hidden = false;
  if (message) $('#unpaired p').textContent = message;
  setStatus('Not paired', 'bad');
}

$('#open-options').addEventListener('click', () => ext.runtime.openOptionsPage());
$('#pair-now').addEventListener('click', () => ext.runtime.openOptionsPage());
$('#connections').addEventListener('change', (e) => setConfig({ popupConnections: e.target.value }));
$('#send-tab').addEventListener('click', (e) => send([{ url: tab && tab.url }], e.currentTarget));

(async function init() {
  config = await getConfig();
  [tab] = await ext.tabs.query({ active: true, currentWindow: true });
  if (!config.server || !config.token) {
    showUnpaired();
    return;
  }
  $('#main').hidden = false;
  $('#connections').value = config.popupConnections;
  $('#open-ui').href = config.server;
  $('#send-tab').disabled = !tab || !/^https?:\/\//i.test(tab.url || '');
  await loadMedia();
  await refreshDownloads();
  pollTimer = setInterval(refreshDownloads, 1000);
})();
