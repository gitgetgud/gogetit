// Background script: context menus and media detection.
// Chrome runs this as a service worker; Firefox as an event page that lists
// common.js before this file in its manifest.
'use strict';

if (typeof importScripts === 'function') importScripts('common.js');

// ---- context menus -------------------------------------------------------

function createMenus() {
  // Calls reach the browser in order, so there is no need to wait in between.
  ext.contextMenus.removeAll();
  ext.contextMenus.create({ id: 'link', title: 'Download link with gogetit', contexts: ['link'] });
  ext.contextMenus.create({ id: 'media', title: 'Download this file with gogetit', contexts: ['video', 'audio', 'image'] });
  ext.contextMenus.create({ id: 'page', title: 'Send this page\'s address to gogetit', contexts: ['page'] });
}

ext.runtime.onInstalled.addListener(createMenus);
ext.runtime.onStartup.addListener(createMenus);

ext.contextMenus.onClicked.addListener(async (info, tab) => {
  const pageUrl = info.pageUrl || (tab && tab.url) || '';
  const url = info.menuItemId === 'link' ? info.linkUrl
    : info.menuItemId === 'media' ? info.srcUrl
    : pageUrl;
  const tabId = tab && tab.id;
  try {
    if (!/^https?:\/\//i.test(url || '')) {
      throw new Error('This item is streamed inside the page and has no address that can be downloaded.');
    }
    const cfg = await getConfig();
    await sendToServer([{ url, referer: pageUrl }], cfg.menuConnections);
    flash(tabId, true, 'Sent to gogetit');
  } catch (err) {
    flash(tabId, false, err.message);
    if (err instanceof NotPairedError) ext.runtime.openOptionsPage();
  }
});

// flash shows the outcome of a right-click send on the toolbar button.
function flash(tabId, ok, message) {
  if (typeof tabId !== 'number' || tabId < 0) return;
  const ignore = () => {}; // the tab may have been closed meanwhile
  ext.action.setBadgeBackgroundColor({ tabId, color: ok ? '#15803d' : '#b91c1c' }).catch(ignore);
  ext.action.setBadgeText({ tabId, text: ok ? '✓' : '!' }).catch(ignore);
  ext.action.setTitle({ tabId, title: `gogetit: ${message}` }).catch(ignore);
  setTimeout(() => {
    ext.action.setTitle({ tabId, title: 'gogetit' }).catch(ignore);
    enqueue(() => updateBadge(tabId));
  }, ok ? 2500 : 6000);
}

// ---- media detection -----------------------------------------------------
//
// Watches response headers (never bodies) and remembers, per tab, responses
// that look like complete media files. HLS/DASH playlists and their segments
// are skipped: the server downloads plain files and cannot stitch streams.

const MEDIA_EXTENSIONS = new Set([
  'mp4', 'm4v', 'webm', 'mkv', 'mov', 'avi', 'flv', 'wmv', 'mpg', 'mpeg', 'ogv', '3gp',
  'mp3', 'm4a', 'aac', 'ogg', 'oga', 'opus', 'flac', 'wav', 'wma', 'weba',
]);
const SEGMENT_EXTENSIONS = new Set(['m3u8', 'mpd', 'ts', 'm4s', 'vtt', 'srt', 'key']);
const STREAM_TYPES = new Set([
  'video/mp2t', 'application/vnd.apple.mpegurl', 'application/x-mpegurl',
  'audio/mpegurl', 'audio/x-mpegurl', 'application/dash+xml',
]);
const MIN_MEDIA_BYTES = 512 * 1024;
const MAX_PER_TAB = 40;

// Storage updates are read-modify-write, so they run one at a time.
let queue = Promise.resolve();
function enqueue(task) {
  queue = queue.then(task).catch((err) => console.warn('gogetit:', err));
  return queue;
}

function urlExtension(url) {
  try {
    const match = /\.([a-z0-9]{2,5})$/i.exec(new URL(url).pathname);
    return match ? match[1].toLowerCase() : '';
  } catch {
    return '';
  }
}

function inspectResponse(details) {
  if (details.tabId < 0) return;
  if (details.type === 'main_frame') {
    // A new page: what was found on the previous one no longer applies.
    enqueue(() => clearTab(details.tabId));
  }
  if (details.statusCode !== 200 && details.statusCode !== 206) return;

  const headers = {};
  for (const h of details.responseHeaders || []) headers[h.name.toLowerCase()] = h.value || '';
  const type = (headers['content-type'] || '').split(';')[0].trim().toLowerCase();
  const extension = urlExtension(details.url);
  if (SEGMENT_EXTENSIONS.has(extension) || STREAM_TYPES.has(type)) return;
  if (!type.startsWith('video/') && !type.startsWith('audio/') && !MEDIA_EXTENSIONS.has(extension)) return;

  // For a range response the total is the number after the slash.
  let size = -1;
  const range = /\/(\d+)\s*$/.exec(headers['content-range'] || '');
  if (range) size = Number(range[1]);
  else if (details.statusCode === 200 && /^\d+$/.test(headers['content-length'] || '')) size = Number(headers['content-length']);
  if (size >= 0 && size < MIN_MEDIA_BYTES) return; // icons, UI sounds, stream fragments

  enqueue(() => addMedia(details.tabId, { url: details.url, type, size, time: Date.now() }));
}

ext.webRequest.onHeadersReceived.addListener(
  inspectResponse,
  { urls: ['http://*/*', 'https://*/*'], types: ['main_frame', 'sub_frame', 'media', 'xmlhttprequest', 'object', 'other'] },
  ['responseHeaders'],
);

async function addMedia(tabId, item) {
  const key = mediaKey(tabId);
  const list = (await ext.storage.session.get(key))[key] || [];
  const known = list.find((m) => m.url === item.url);
  if (known) {
    if (known.size >= 0 || item.size < 0) return;
    known.size = item.size;
  } else {
    list.push(item);
    if (list.length > MAX_PER_TAB) list.shift();
  }
  await ext.storage.session.set({ [key]: list });
  await updateBadge(tabId);
}

async function clearTab(tabId) {
  await ext.storage.session.remove(mediaKey(tabId));
  await updateBadge(tabId);
}

async function updateBadge(tabId) {
  const key = mediaKey(tabId);
  const count = ((await ext.storage.session.get(key))[key] || []).length;
  try {
    await ext.action.setBadgeBackgroundColor({ tabId, color: '#2563eb' });
    await ext.action.setBadgeText({ tabId, text: count ? String(count) : '' });
  } catch {
    // The tab is gone.
  }
}

ext.tabs.onRemoved.addListener((tabId) => {
  enqueue(() => ext.storage.session.remove(mediaKey(tabId)));
});
