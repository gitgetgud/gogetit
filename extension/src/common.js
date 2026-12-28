// Shared by the background script, the popup and the options page.
// Loaded as a classic script everywhere, so everything here is a global.
'use strict';

const ext = globalThis.browser ?? globalThis.chrome;

const CONFIG_DEFAULTS = {
  server: '',           // origin of the gogetit server, e.g. http://host:8080
  token: '',            // device token obtained by pairing
  deviceName: '',
  menuConnections: '',  // connections for right-click sends, '' = server default
  popupConnections: '', // last choice made in the popup
  sendCookies: true,    // forward the site's cookies with each download
};

async function getConfig() {
  return { ...CONFIG_DEFAULTS, ...(await ext.storage.local.get(Object.keys(CONFIG_DEFAULTS))) };
}

function setConfig(values) {
  return ext.storage.local.set(values);
}

class NotPairedError extends Error {
  constructor(message = 'This browser is not paired with a gogetit server yet.') {
    super(message);
    this.name = 'NotPairedError';
  }
}

// Turns what a person types ("myhost:8080", "http://myhost:8080/") into an origin.
function normalizeServer(input) {
  let text = String(input || '').trim();
  if (!text) throw new Error('Enter the address of your gogetit server.');
  if (!/^[a-z][a-z0-9+.-]*:\/\//i.test(text)) text = `http://${text}`;
  let url;
  try {
    url = new URL(text);
  } catch {
    throw new Error('That does not look like a server address.');
  }
  if (url.protocol !== 'http:' && url.protocol !== 'https:') {
    throw new Error('The server address must start with http:// or https://');
  }
  return url.origin;
}

// Calls the gogetit API. cfg needs at least { server }, and { token } for
// everything except pairing.
async function apiFetch(cfg, method, path, body) {
  const headers = {};
  if (cfg.token) headers.Authorization = `Bearer ${cfg.token}`;
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  let res;
  try {
    res = await fetch(cfg.server + path, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      credentials: 'omit',
      cache: 'no-store',
      signal: AbortSignal.timeout(10000),
    });
  } catch {
    throw new Error(`Cannot reach ${cfg.server}. Is the server running and Tailscale connected?`);
  }
  let data = null;
  try { data = await res.json(); } catch { /* not JSON */ }
  if (res.status === 401 && cfg.token) {
    throw new NotPairedError('The server no longer accepts this browser. Pair it again in the options.');
  }
  if (!res.ok) throw new Error((data && data.error) || `The server answered with an error (${res.status}).`);
  return data;
}

async function cookieHeader(url) {
  try {
    const cookies = await ext.cookies.getAll({ url });
    return cookies.map((c) => `${c.name}=${c.value}`).join('; ');
  } catch {
    return '';
  }
}

// Queues downloads on the server. items: [{ url, referer?, filename? }].
// connections: number of parallel connections, or '' for the server default.
async function sendToServer(items, connections) {
  const cfg = await getConfig();
  if (!cfg.server || !cfg.token) throw new NotPairedError();
  const out = [];
  for (const item of items) {
    if (!/^https?:\/\//i.test(item.url || '')) throw new Error('Only http(s) addresses can be downloaded.');
    const entry = { url: item.url, user_agent: navigator.userAgent };
    if (item.filename) entry.filename = item.filename;
    if (item.referer && item.referer !== item.url && /^https?:\/\//i.test(item.referer)) entry.referer = item.referer;
    if (cfg.sendCookies) {
      const cookies = await cookieHeader(item.url);
      if (cookies) entry.cookies = cookies;
    }
    out.push(entry);
  }
  const body = { items: out };
  const n = Number(connections);
  if (Number.isInteger(n) && n >= 1) body.connections = n; // omitted: server default
  return apiFetch(cfg, 'POST', '/api/downloads', body);
}

function fmtBytes(n) {
  if (!(n >= 0)) return '';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let i = 0;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
  return `${i === 0 ? n : n.toFixed(n < 10 ? 2 : 1)} ${units[i]}`;
}

function fileNameFromUrl(url) {
  try {
    const u = new URL(url);
    const last = decodeURIComponent(u.pathname.split('/').filter(Boolean).pop() || '');
    return last || u.host;
  } catch {
    return url;
  }
}

function defaultDeviceName() {
  const ua = navigator.userAgent;
  const browser = /Firefox\//.test(ua) ? 'Firefox'
    : /Edg\//.test(ua) ? 'Edge'
    : /OPR\//.test(ua) ? 'Opera'
    : /Chrome\//.test(ua) ? 'Chrome'
    : 'Browser';
  const os = /Windows/.test(ua) ? 'Windows'
    : /Android/.test(ua) ? 'Android'
    : /Mac OS X/.test(ua) ? 'macOS'
    : /CrOS/.test(ua) ? 'ChromeOS'
    : /Linux/.test(ua) ? 'Linux'
    : '';
  return os ? `${browser} on ${os}` : browser;
}

const mediaKey = (tabId) => `media:${tabId}`;
