'use strict';

const $ = (sel) => document.querySelector(sel);
const ALL_SITES = { origins: ['<all_urls>'] };

function say(node, text, isError = false) {
  node.textContent = text;
  node.classList.toggle('error', isError);
  node.hidden = !text;
}

async function render() {
  const cfg = await getConfig();
  const paired = Boolean(cfg.server && cfg.token);
  $('#paired').hidden = !paired;
  $('#pair-form').hidden = paired;
  if (paired) {
    $('#paired-server').textContent = cfg.server;
    $('#paired-name').textContent = cfg.deviceName || 'this browser';
    $('#open-ui').href = cfg.server;
  } else {
    $('#server').value = $('#server').value || cfg.server;
    $('#name').value = $('#name').value || cfg.deviceName || defaultDeviceName();
  }
  $('#menu-connections').value = cfg.menuConnections;
  $('#send-cookies').checked = cfg.sendCookies;
  // Firefox treats access to websites as optional and may not have it yet.
  $('#access-note').hidden = await ext.permissions.contains(ALL_SITES).catch(() => true);
}

$('#pair-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  // Must come first: the browser only shows the prompt while it still counts
  // this as the direct result of a click.
  await ext.permissions.request(ALL_SITES).catch(() => false);

  const message = $('#pair-message');
  const button = e.target.querySelector('button[type="submit"]');
  say(message, '');
  button.disabled = true;
  try {
    const server = normalizeServer($('#server').value);
    const name = $('#name').value.trim();
    const res = await apiFetch({ server }, 'POST', '/api/pair', { code: $('#code').value, name });
    await setConfig({ server, token: res.token, deviceName: res.name });
    $('#code').value = '';
    await render();
    say($('#paired-message'), 'Paired. You can now right-click links or use the toolbar button.');
  } catch (err) {
    say(message, err.message, true);
  } finally {
    button.disabled = false;
  }
});

$('#test').addEventListener('click', async () => {
  const message = $('#paired-message');
  say(message, 'Checking…');
  try {
    const res = await apiFetch(await getConfig(), 'GET', '/api/ping');
    say(message, `Connected to gogetit ${res.version}.`);
  } catch (err) {
    say(message, err.message, true);
  }
});

$('#unpair').addEventListener('click', async () => {
  const cfg = await getConfig();
  // Best effort: revoke on the server too. If it is unreachable the token is
  // still forgotten here and can be revoked later in the web UI.
  let revoked = true;
  try { await apiFetch(cfg, 'POST', '/api/unpair'); } catch (err) { revoked = err instanceof NotPairedError; }
  await setConfig({ token: '' });
  await render();
  say($('#pair-message'), revoked
    ? 'Unpaired.'
    : 'Unpaired here, but the server could not be reached. Revoke this browser in the gogetit web page under Extensions.', !revoked);
});

$('#menu-connections').addEventListener('change', (e) => setConfig({ menuConnections: e.target.value }));
$('#send-cookies').addEventListener('change', (e) => setConfig({ sendCookies: e.target.checked }));
$('#grant').addEventListener('click', async () => {
  await ext.permissions.request(ALL_SITES).catch(() => false);
  render();
});

render();
