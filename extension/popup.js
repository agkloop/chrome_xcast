import { cleanInfo, describeMetrics, describeStream, fmtClock as fmt, guessQuality, positionAt, qualityOf, queue, routeOf, summarize, urlKey } from './lib.js';

const $ = (id) => document.getElementById(id);
const state = {
  tab: null,
  streams: [],
  picked: 0,
  devices: new Map(),
  media: null,
  grant: null,
  action: null,
  allowLocal: new Set(),
  casting: false,
  tvName: '',
  mode: '',
  stream: null, // what the helper found in the video that is playing
  site: '', // host the playing video comes from
  privateRelay: false,
  rows: new Map(), // url -> the elements of its row in the list
  probes: new Map(), // url -> what the helper found in it (null: nothing)
  probing: new Set(),
};

// Runs inside the page (each frame). Must be self-contained: it is serialized.
function detect() {
  // Matched against the path only: a page must not be able to dress up an
  // arbitrary endpoint as a video with "?x=.mp4".
  const MEDIA = /\.(m3u8|mpd|mp4|m4v|webm|mov)$/i;
  const out = [];
  const seen = new Set();
  const parse = (url) => {
    try {
      const u = new URL(url);
      return /^https?:$/.test(u.protocol) && url.length <= 4096 ? u : null;
    } catch {
      return null; // e.g. <video src="https://[">: reflected raw, unparsable
    }
  };
  const TYPE = /mpegurl|dash\+xml|^video\//i;
  // hint: what the page itself knows about the picture (the size the player
  // decoded, or the name its quality menu gives this source).
  const add = (url, how, type = '', hint = {}) => {
    if (typeof url !== 'string' || seen.has(url) || out.length >= 40) return;
    const u = parse(url);
    // A network entry counts as video by its path, or by its response type
    // (playlists are often served from extension-less addresses).
    if (!u || (how === 'net' && !MEDIA.test(u.pathname) && !TYPE.test(type))) return;
    seen.add(url);
    out.push({ url: u.href, how, w: hint.w || 0, h: hint.h || 0, label: typeof hint.label === 'string' ? hint.label.slice(0, 64) : '' });
  };
  // Players built as web components keep their <video> in a shadow root.
  const videos = [];
  const walk = (root, depth) => {
    videos.push(...root.querySelectorAll('video'));
    if (depth > 4) return;
    for (const el of root.querySelectorAll('*')) if (el.shadowRoot) walk(el.shadowRoot, depth + 1);
  };
  walk(document, 0);
  let video = null;
  for (const v of videos) {
    add(v.currentSrc || v.src, 'video', '', { w: v.videoWidth, h: v.videoHeight });
    for (const s of v.querySelectorAll('source')) {
      const label = ['label', 'size', 'res', 'data-quality', 'data-res', 'title'].map((a) => s.getAttribute(a)).find(Boolean);
      add(s.src, 'video', '', { label });
    }
    const area = v.clientWidth * v.clientHeight;
    if (!video || area > video.area) video = { area, currentTime: v.currentTime || 0, duration: v.duration || 0, w: v.videoWidth || 0, h: v.videoHeight || 0 };
  }
  // MSE players expose only blob: URLs; the real manifest shows up here. A
  // busy page has thousands of entries: only the likely ones are parsed (the
  // exact test, on the parsed path, is still add's).
  const LIKELY = /\.(m3u8|mpd|mp4|m4v|webm|mov)(?:[?#]|$)/i;
  for (const e of performance.getEntriesByType('resource')) {
    const type = e.contentType || '';
    if (LIKELY.test(e.name) || TYPE.test(type)) add(e.name, 'net', type);
  }
  // On watched sites watch.js has recorded these since page load (it applied
  // the same path-or-type test, so they are taken as they are).
  for (const url of globalThis.__xcastSeen || []) add(url, 'net', 'video/');
  return {
    frameUrl: location.href,
    title: document.title,
    video,
    streams: out,
    iframes: [...document.querySelectorAll('iframe[src]')].map((f) => parse(f.src)?.origin).filter(Boolean).slice(0, 20),
  };
}

// Sites XCast cannot help with, and what to do there instead. Matched on the
// host in the address bar (exact or a subdomain).
const OWN_CAST = ['youtube.com', 'youtu.be', 'music.youtube.com', 'spotify.com', 'twitch.tv', 'vimeo.com', 'dailymotion.com'];
const DRM = ['netflix.com', 'disneyplus.com', 'primevideo.com', 'amazon.com', 'max.com', 'hulu.com', 'tv.apple.com', 'peacocktv.com', 'paramountplus.com', 'shahid.mbc.net', 'osnplus.com'];
function siteAdvice(tabUrl) {
  let host;
  try {
    host = new URL(tabUrl).hostname.replace(/^www\./, '');
  } catch {
    return '';
  }
  const on = (list) => list.some((d) => host === d || host.endsWith(`.${d}`));
  if (on(OWN_CAST)) return `${host} has its own Cast button. Use the Cast icon in its player, or Chrome's menu > Cast: the TV's own app then plays it in full quality.`;
  if (on(DRM)) return `${host} streams are DRM-protected, so XCast cannot cast them. Use the site's own Cast button, or Chrome's menu > Cast > Cast tab.`;
  return '';
}

function score(s, order) {
  const p = new URL(s.url).pathname.toLowerCase();
  let v = 20;
  if (p.endsWith('.m3u8')) v = /master|index|playlist|manifest/.test(p) ? 60 : 50;
  else if (p.endsWith('.mpd')) v = 45;
  else if (s.how === 'video') v = 40;
  if (s.video?.duration > 60) v += 5;
  return v - order * 0.001;
}

function setStatus(text, kind = '') {
  $('status').textContent = text;
  $('status').dataset.kind = kind;
}

// Two views: the form to pick and cast ('choose'), and the remote for the
// running cast ('playing'). Switching views never touches playback.
function setView(view) {
  const focused = document.activeElement;
  $('choose').hidden = view !== 'choose';
  $('controls').hidden = view !== 'playing';
  $('backToPlaying').hidden = !state.casting;
  showTv();
  // Keyboard users: do not leave the focus on a control that just disappeared.
  if (focused?.closest?.('[hidden]')) $(view === 'playing' ? 'playPause' : 'device').focus();
}

// cast() knows the casting TV's name. After the popup is reopened mid-cast
// the picker's selection (the TV last cast to) stands in for it.
function showTv() {
  if (state.casting && !state.tvName) state.tvName = state.devices.get($('device').value)?.name || '';
  $('tvName').textContent = state.tvName || 'TV';
}

function castEnded() {
  state.casting = false;
  state.media = state.seeking = state.scrub = null;
  $('progress').classList.remove('scrubbing');
  state.tvName = state.mode = state.site = '';
  state.stream = null;
  state.privateRelay = false;
  // Nothing about a cast outlives it, not even in Chrome's session memory.
  chrome.storage.session.remove('castNote').catch(() => {});
  setView('choose');
  showPlayer();
}

async function send(msg) {
  const r = await chrome.runtime.sendMessage(msg);
  if (!r?.ok) throw Object.assign(new Error(r?.error || 'Failed'), { code: r?.code });
  return r;
}

async function scan() {
  const [tab] = await chrome.tabs.query({ active: true, currentWindow: true });
  state.tab = tab;
  // injectImmediately + a deadline: a frame that never finishes loading must
  // not be able to hang the popup.
  const inject = (allFrames) =>
    Promise.race([
      chrome.scripting.executeScript({ target: { tabId: tab.id, allFrames }, func: detect, world: 'ISOLATED', injectImmediately: true }),
      new Promise((_, reject) => setTimeout(() => reject(new Error('timeout')), 3000)),
    ]);
  let results;
  try {
    if (!tab?.id) throw new Error('no tab');
    results = await inject(true);
  } catch {
    try {
      results = await inject(false);
    } catch {
      state.streams = [];
      renderStreams('XCast cannot read this page.');
      return;
    }
  }

  const all = [];
  const scannedOrigins = new Set();
  const iframeOrigins = [];
  for (const { frameId, result } of results) {
    try {
      if (!result) continue;
      scannedOrigins.add(new URL(result.frameUrl).origin);
      iframeOrigins.push(...result.iframes);
      for (const s of result.streams) {
        new URL(s.url); // throws on anything unparsable: skip that frame, not the scan
        // A guess at the quality, from what the page knows: a number, never
        // the page's own words. A player that feeds the video through script
        // shows only what it is decoding right now, which stands in for its
        // playlist until the helper has read that.
        const manifest = /\.(m3u8|mpd)$/i.test(new URL(s.url).pathname);
        const guess = guessQuality({ url: s.url, label: s.label, width: s.w, height: s.h }) || (manifest ? qualityOf(result.video?.w, result.video?.h) : 0);
        all.push({ url: s.url, how: s.how, frameId, frameUrl: String(result.frameUrl).slice(0, 4096), video: result.video, guess });
      }
    } catch {}
  }
  const unique = new Map();
  all.forEach((s, i) => unique.has(s.url) || unique.set(s.url, { ...s, rank: score(s, i) }));
  // A later scan (see below) keeps the stream the user chose; until they
  // choose, the best one found so far is preselected.
  const chosen = state.userPicked ? state.streams[state.picked]?.url : null;
  state.streams = [...unique.values()].sort((a, b) => b.rank - a.rank).slice(0, 10);
  state.picked = Math.max(state.streams.findIndex((s) => s.url === chosen), 0);
  if (state.streams[state.picked]?.url !== chosen) state.userPicked = false;

  // Nothing found: offer the one grant that can help. A cross-origin player
  // iframe needs access to be scanned at all; otherwise the page may be too
  // busy for the browser's buffer, and watching it from load fixes that.
  state.grant = null;
  const advice = state.streams.length ? '' : siteAdvice(tab.url || '');
  const auto = await isAuto();
  if (!state.streams.length && !advice && !auto) {
    const frame = iframeOrigins.find((o) => o.startsWith('https:') && !scannedOrigins.has(o));
    const page = /^https:/.test(tab.url || '') ? new URL(tab.url).origin : '';
    if (frame) {
      state.grant = { origin: frame, reload: false, text: `Scan embedded player from ${new URL(frame).host}` };
    } else if (page && !(await isWatched(page))) {
      state.grant = { origin: page, reload: true, text: `Watch ${new URL(page).host} for video (reloads the page)` };
    }
  }
  $('grantSite').hidden = !state.grant;
  if (state.grant) $('grantSite').textContent = state.grant.text;
  renderStreams(advice || (auto ? 'No video yet. Press play on the page: XCast keeps looking.' : 'No video found. Start playing it, then reopen XCast.'));
  // Many players only fetch the stream once you press play: keep looking for
  // a while instead of making the user reopen the popup. Once something is
  // found the list is still refreshed for a minute, more slowly: the real
  // video often starts after an advert's.
  clearTimeout(state.rescan);
  if (advice) return;
  const found = state.streams.length > 0;
  const count = found ? 'refreshes' : 'rescans';
  if ((state[count] = (state[count] || 0) + 1) <= 20) state.rescan = setTimeout(rescan, found ? 3000 : 1500);
}

function rescan() {
  // Not behind the remote, and not while a cast is being set up.
  if ($('choose').hidden || state.busy) state.rescan = setTimeout(rescan, 3000);
  else scan().catch(() => {});
}

// ---- the list of videos ----
const SVG = 'http://www.w3.org/2000/svg';
function icon(shapes) {
  const svg = document.createElementNS(SVG, 'svg');
  svg.setAttribute('class', 'icon');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('aria-hidden', 'true');
  for (const [tag, attrs] of shapes) {
    const el = document.createElementNS(SVG, tag);
    for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, v);
    svg.append(el);
  }
  return svg;
}
const ICON_COPY = [
  ['rect', { x: 9, y: 9, width: 11, height: 11, rx: 2 }],
  ['path', { d: 'M5 15V6a2 2 0 0 1 2-2h9' }],
];
const ICON_DONE = [['path', { d: 'M5 12.5l4.5 4.5L19 7.5' }]];
const el = (tag, className, text) => {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text != null) node.textContent = text;
  return node;
};

// A row names a video by what it is, not by where it is: the address is long
// and says little. It stays one click away (the copy button) and in the
// row's tooltip.
function renderStreams(emptyText) {
  // Rescans mostly find what is already shown: leave the list (and the focus
  // inside it) alone then.
  const key = JSON.stringify([state.streams.map((s) => s.url), emptyText]);
  if (key === state.streamsKey) {
    paintRows();
    return updateCastButton();
  }
  state.streamsKey = key;
  const ul = $('streams');
  ul.replaceChildren();
  state.rows = new Map();
  if (!state.streams.length) ul.append(el('li', 'empty', emptyText));
  state.streams.forEach((s, i) => {
    const li = el('li');
    const label = el('label');
    const input = el('input');
    input.type = 'radio';
    input.name = 'stream';
    input.checked = i === state.picked;
    input.addEventListener('change', () => {
      state.picked = i;
      state.userPicked = true;
      showAbout();
    });
    const row = { quality: el('span', 'quality'), type: el('span', 'type'), facts: el('span', 'facts'), shape: el('span', 'shape'), warn: el('span', 'warn') };
    const head = el('span', 'head');
    head.append(row.type, row.facts);
    const main = el('span', 'main');
    main.append(head, row.shape, row.warn);
    label.title = s.url;
    label.append(input, row.quality, main);
    const copy = el('button', 'icon-btn copy');
    copy.type = 'button';
    copy.title = 'Copy link';
    copy.setAttribute('aria-label', `Copy the link to video ${i + 1}, from ${new URL(s.url).host}`);
    copy.append(icon(ICON_COPY));
    copy.addEventListener('click', () => copyLink(s.url, copy));
    li.append(label, copy);
    ul.append(li);
    state.rows.set(s.url, row);
  });
  paintRows();
  updateCastButton();
  probeSome();
}

// Fills the rows with what is known by now. Called again when the helper has
// looked into a stream: only texts change, the rows themselves stay.
function paintRows() {
  for (const s of state.streams) {
    const row = state.rows.get(s.url);
    if (!row) continue;
    const info = state.probes.get(s.url) || null;
    const sum = summarize(s.url, info, s.guess);
    // A guess is marked as one until the helper has read the real size.
    row.quality.textContent = sum.quality ? (sum.exact || sum.quality === 'Audio' ? sum.quality : `~${sum.quality}`) : state.probes.has(s.url) ? '–' : '···';
    row.quality.title = sum.exact ? 'Read from the video itself' : sum.quality ? 'A guess from the page; XCast is checking' : state.probes.has(s.url) ? 'Quality unknown' : 'Checking the quality';
    row.quality.classList.toggle('guess', !sum.exact);
    row.type.textContent = sum.type;
    row.facts.textContent = sum.facts.join(', ');
    // Where it is from comes last: it is the part that may be cut short.
    row.shape.textContent = [...sum.shape, new URL(s.url).hostname].join(', ');
    row.warn.textContent = sum.warn;
    row.warn.hidden = !sum.warn;
    row.warn.dataset.kind = info?.convert === 'audio' && !info.ffmpeg ? 'warn' : 'note';
  }
  showAbout();
}

// The explained details of the picked video, once the helper has read it.
function showAbout() {
  const s = state.streams[state.picked];
  const rows = describeStream((s && state.probes.get(s.url)) || null);
  $('about').hidden = !rows.length;
  renderSpecs($('aboutRows'), rows);
}

// A list of facts, each a line that opens to say what it means. Rebuilt only
// when a fact changes, and what the user had opened stays open.
const specKeys = new WeakMap();
function renderSpecs(ul, rows) {
  const key = JSON.stringify(rows);
  if (specKeys.get(ul) === key) return;
  specKeys.set(ul, key);
  const had = new Set([...ul.querySelectorAll('details')].map((d) => `${d.dataset.key}:${d.dataset.flag || ''}`));
  const focused = ul.contains(document.activeElement) ? document.activeElement.closest('details')?.dataset.key : null;
  const open = new Set([...ul.querySelectorAll('details[open]')].map((d) => d.dataset.key));
  ul.replaceChildren(
    ...rows.map((r) => {
      const d = el('details', 'spec');
      d.dataset.key = r.key;
      if (r.flag) d.dataset.flag = r.flag;
      // A line that is new and matters (how the video travels, sound the TV
      // may refuse) explains itself without being asked.
      d.open = open.has(r.key) || (!had.has(`${r.key}:${r.flag}`) && r.open === true);
      const summary = el('summary');
      summary.append(el('span', 'term', r.term), el('span', 'value', r.value));
      d.append(summary, el('p', 'why', r.why));
      const li = el('li');
      li.append(d);
      return li;
    }),
  );
  // Keyboard users: a rebuilt list does not drop the focus they had in it.
  if (focused) ul.querySelector(`details[data-key="${CSS.escape(focused)}"] summary`)?.focus();
}

async function copyLink(url, button) {
  try {
    await navigator.clipboard.writeText(url);
    setStatus('Link copied', 'ok');
    button.replaceChildren(icon(ICON_DONE));
    button.dataset.done = '1';
    clearTimeout(button.timer);
    button.timer = setTimeout(() => {
      button.replaceChildren(icon(ICON_COPY));
      delete button.dataset.done;
    }, 1600);
  } catch {
    setStatus('Chrome did not allow copying. The link is in the row\'s tooltip.', 'err');
  }
}

// Asks the helper what is in the listed videos: the first few, two at a time
// (the helper serves only a handful of requests at once, and finding TVs
// shares that budget). A video it cannot read keeps the page's guess.
const PROBE_ROWS = 6;
const PROBE_TTL = 3 * 60_000;
const probeSlot = queue(2);
function probeSome() {
  if ($('choose').hidden) return;
  for (const s of state.streams.slice(0, PROBE_ROWS)) {
    if (state.probes.has(s.url) || state.probing.has(s.url)) continue;
    state.probing.add(s.url);
    probeSlot(() => probe(s)).then((info) => {
      state.probing.delete(s.url);
      state.probes.set(s.url, info || null);
      paintRows();
    });
  }
}

// Answers are kept for a few minutes, in memory that Chrome clears when it
// closes, under a hash: reopening the popup does not ask the site again, and
// the address is written nowhere.
async function probe(s) {
  const key = await urlKey(s.url);
  const { probes = {} } = await chrome.storage.session.get('probes');
  const kept = probes[key];
  if (kept && Date.now() - kept.at < PROBE_TTL) return cleanInfo(kept.info);
  const media = { url: s.url, referer: s.frameUrl, userAgent: navigator.userAgent };
  if (state.allowLocal.has(s.url)) media.allowLocal = true;
  const info = cleanInfo((await send({ cmd: 'probe', media })).info);
  if (info) {
    const { probes: now = {} } = await chrome.storage.session.get('probes');
    now[key] = { info, at: Date.now() };
    const newest = Object.entries(now).sort((a, b) => b[1].at - a[1].at).slice(0, 30);
    await chrome.storage.session.set({ probes: Object.fromEntries(newest) });
  }
  return info;
}

function renderDevices() {
  const sel = $('device');
  const current = sel.value;
  sel.replaceChildren();
  const list = [...state.devices.values()].sort((a, b) => a.name.localeCompare(b.name));
  if (!list.length) {
    const o = document.createElement('option');
    o.textContent = state.searched ? 'No TV found' : 'Searching…';
    o.value = '';
    sel.append(o);
  }
  const names = new Map();
  for (const d of list) names.set(d.name, (names.get(d.name) || 0) + 1);
  for (const d of list) {
    const o = document.createElement('option');
    o.value = d.id;
    // A TV never cast to before, or one sharing its name with another, is
    // shown with its address so a look-alike cannot pass for the real one.
    const tag = [d.known ? '' : 'new', !d.known || names.get(d.name) > 1 ? d.host : ''].filter(Boolean).join(' · ');
    o.textContent = `${d.name}${d.model ? ` (${d.model})` : ''}${tag ? ` [${tag}]` : ''}`;
    sel.append(o);
  }
  if (current && state.devices.has(current)) sel.value = current;
  updateCastButton();
}

function updateCastButton() {
  $('cast').disabled = state.busy || !state.streams.length || !state.devices.has($('device').value);
}

async function loadDevices() {
  const { devices = {}, lastDevice } = await chrome.storage.local.get(['devices', 'lastDevice']);
  for (const d of Object.values(devices)) state.devices.set(d.id, d);
  renderDevices();
  if (lastDevice && state.devices.has(lastDevice)) $('device').value = lastDevice;
  updateCastButton();
  showTv();
  warm();
}

// Has the helper connect to the picked TV now, so that Cast does not wait for
// it. Only for a TV that was cast to before; the helper checks that again.
function warm() {
  const d = state.devices.get($('device').value);
  if (d?.known) send({ cmd: 'warm', device: { id: d.id, host: d.host, port: d.port } }).catch(() => {});
}

async function discover() {
  $('rescan').disabled = true;
  state.searched = false;
  if (!state.devices.size) renderDevices();
  try {
    const r = await send({ cmd: 'discover' });
    for (const d of r.devices) state.devices.set(d.id, d);
    renderDevices();
    if (!state.devices.size) setStatus('No TV found on this network', 'err');
  } catch (e) {
    setStatus(e.message, 'err');
  } finally {
    $('rescan').disabled = false;
    state.searched = true;
    if (!state.devices.size) renderDevices();
  }
}

const hostOf = (url) => new URL(url).host;
const consentKey = (streamUrl) => `${hostOf(state.tab.url)}|${hostOf(streamUrl)}`;

const ALL_SITES = 'https://*/*';
async function isAuto() {
  const { auto } = await chrome.storage.local.get('auto');
  return !!auto && (await chrome.permissions.contains({ origins: [ALL_SITES] }));
}

async function isWatched(origin) {
  const { watchOrigins = [] } = await chrome.storage.local.get('watchOrigins');
  return watchOrigins.includes(`${origin}/*`) && (await chrome.permissions.contains({ origins: [`${origin}/*`] }));
}

// Cookies are sent only when ALL of these hold:
//  - the user said yes for exactly this pair (site in the address bar, video
//    host). The Chrome permission alone is not consent: it is also granted
//    for scanning iframes, and `cookies` is global once granted anywhere.
//  - https, and the stream is on the consented host
//  - per cookie, what Chrome itself would attach to such a request: all of
//    them when the page's own host is covered by the cookie, otherwise only
//    SameSite=None ones. (Chrome refuses cookies scoped to public suffixes, so
//    "covered by the cookie" cannot be faked from a shared-hosting sibling.)
async function cookiesFor(url) {
  const u = new URL(url);
  if (u.protocol !== 'https:' || !chrome.cookies) return '';
  const { cookieConsent = [] } = await chrome.storage.local.get('cookieConsent');
  if (!cookieConsent.includes(consentKey(url))) return '';
  if (!(await chrome.permissions.contains({ permissions: ['cookies'], origins: [`${u.origin}/*`] }))) return '';
  const pageHost = new URL(state.tab.url).hostname;
  const covers = (c) => {
    const d = c.domain.replace(/^\./, '');
    return pageHost === d || (!c.hostOnly && pageHost.endsWith(`.${d}`));
  };
  const jar = (await chrome.cookies.getAll({ url })).filter((c) => covers(c) || (c.sameSite === 'no_restriction' && c.secure));
  const header = jar.map((c) => `${c.name}=${c.value}`).join('; ');
  return header.length <= 8192 ? header : '';
}

// The TV shows this title and repeats it to every Cast controller on the
// network (phones included), so it never carries the page's real title.
const tvTitle = () => ($('relay').checked ? 'XCast' : `XCast · ${new URL(state.tab.url).hostname}`.slice(0, 120));

async function cast() {
  const s = state.streams[state.picked];
  const d = state.devices.get($('device').value);
  if (!s || !d) return;
  setAction(null);
  setBusy(true);
  setStatus('Casting…');
  resetMetrics();
  try {
    const media = {
      url: s.url,
      referer: s.frameUrl,
      userAgent: navigator.userAgent,
      currentTime: s.video?.currentTime || 0,
      title: tvTitle(),
    };
    if (state.allowLocal.has(s.url)) media.allowLocal = true;
    // Private relay: the TV never talks to the site, so the site sees one
    // client (this computer, behind its VPN if any) and no TV fingerprint.
    if ($('relay').checked) media.mode = 'proxy';
    const cookie = await cookiesFor(s.url);
    if (cookie) media.cookie = cookie;
    const r = await send({ cmd: 'cast', device: { id: d.id, host: d.host, port: d.port }, media });
    d.known = true;
    chrome.storage.local.set({ lastDevice: d.id }).catch(() => {});
    state.casting = true;
    state.tvName = d.name;
    state.mode = r.mode;
    state.stream = cleanInfo(r.stream);
    state.site = hostOf(s.url);
    state.privateRelay = media.mode === 'proxy';
    setStatus(castText(), 'ok');
    // For a popup opened later: the helper knows how the video travels, but
    // not which site it is from or whether Private relay was asked for.
    chrome.storage.session.set({ castNote: { site: state.site, privateRelay: state.privateRelay } }).catch(() => {});
    setView('playing');
    showPlayer();
    chrome.scripting
      .executeScript({ target: { tabId: state.tab.id, frameIds: [s.frameId] }, func: () => document.querySelectorAll('video').forEach((v) => v.pause()) })
      .catch(() => {});
  } catch (e) {
    setStatus(e.message, 'err');
    const host = new URL(s.url).host;
    if (e.code === 'UPSTREAM_AUTH') {
      // Compared with the address bar, by exact host: anything else gets the warning.
      const pageHost = hostOf(state.tab.url);
      const where = `${host}${new URL(s.url).pathname}`.slice(0, 80);
      const ask =
        host === pageHost
          ? `Site needs your login. Send your ${host} cookies with this video (${where})`
          : `Careful: this video is on ${host}, not on ${pageHost}. Only if you trust this page, send your ${host} cookies (${where})`;
      setAction(ask, async () => {
        if (!(await chrome.permissions.request({ permissions: ['cookies'], origins: [`${new URL(s.url).origin}/*`] }))) return;
        const { cookieConsent = [] } = await chrome.storage.local.get('cookieConsent');
        await chrome.storage.local.set({ cookieConsent: [...new Set([...cookieConsent, consentKey(s.url)])].slice(-200) });
        cast();
      });
    } else if (e.code === 'LOCAL_STREAM') {
      setAction(`${host} is a device on your own network. Cast from it anyway`, () => {
        state.allowLocal.add(s.url);
        cast();
      });
    } else if (e.code === 'DEVICE_IDENTITY') {
      setAction(`This is NOT the TV used before as "${d.name}" (${d.host}). Only if you replaced or factory-reset it: trust it again`, () => {
        setAction(`Confirm: forget the old "${d.name}" and trust the device at ${d.host}`, async () => {
          await send({ cmd: 'forget', device: { id: d.id, host: d.host, port: d.port } });
          cast();
        });
      });
    }
  } finally {
    setBusy(false);
  }
}

const castText = () => ({ direct: 'Playing on TV', convert: 'Playing on TV, relayed with its sound converted' })[routeOf({ mode: state.mode, converted: state.stream?.converted }).key] || 'Playing on TV, relayed';

// A cast is being set up: this can take a few seconds (the TV starts its
// player, the helper probes the stream).
function setBusy(busy) {
  state.busy = busy;
  $('cast').textContent = busy ? 'Casting…' : 'Cast';
  $('cast').setAttribute('aria-busy', String(busy));
  updateCastButton();
}

// One contextual follow-up link under the Cast button.
function setAction(text, run) {
  state.action = run || null;
  $('action').hidden = !run;
  $('action').textContent = text || '';
}

// Sends one command to the TV. The remote has usually shown its effect
// already (see predict); if it failed, the remote goes back to what the TV
// last reported.
async function control(action, value, trackIds) {
  try {
    await send({ cmd: 'control', action, value, trackIds });
  } catch (e) {
    setStatus(e.message, 'err');
    send({ cmd: 'state' })
      .then((r) => (r.active ? r.media && showMedia(r.media) : castEnded()))
      .catch(() => {});
  }
}

// One request at a time; while it runs only the newest value waits. Dragging
// a slider or holding a key then costs the TV a few commands, not hundreds.
function latest(run, idle = () => {}) {
  let busy = false;
  let next = null;
  const go = (v) => {
    if (busy) {
      next = { v };
      return;
    }
    busy = true;
    run(v).finally(() => {
      busy = false;
      const waiting = next;
      next = null;
      if (waiting) go(waiting.v);
      else idle();
    });
  };
  return go;
}
// state.seeking: where the user asked to go, until the TV has been told the
// last of it. Reports that arrive meanwhile are about an earlier request and
// must not move the bar back (see showMedia).
const sendSeek = latest(
  (t) => control('seek', t),
  () => (state.seeking = null),
);
const sendVolume = latest((v) => control('volume', v));

// The remote shows a command's effect at once instead of after the TV's
// answer; the TV's next report replaces the guess.
function predict(patch) {
  if (!state.media) return;
  state.media = { ...state.media, ...patch, at: Date.now() };
  showPlayer();
}

function togglePlay() {
  const m = state.media;
  const paused = m?.state === 'PAUSED';
  if (m) predict({ state: paused ? 'PLAYING' : 'PAUSED', currentTime: positionNow(m, duration(m)) });
  control(paused ? 'play' : 'pause');
}

function seekTo(t) {
  state.seeking = t;
  predict({ currentTime: t, state: state.media?.state === 'PLAYING' ? 'BUFFERING' : state.media?.state });
  sendSeek(t);
}

function seekBy(delta) {
  const m = state.media || {};
  const now = positionNow(m, duration(m));
  // No position reported yet: the helper asks the TV where it is.
  if (!Number.isFinite(now)) return void control('seekBy', delta);
  seekTo(Math.max(now + delta, 0));
}

// The slider follows the hand; the TV's echo of an older value must not pull
// it back while it moves.
let volumeTouched = 0;
function showVolume(level) {
  $('volume').value = level;
  $('volume').setAttribute('aria-valuetext', `${Math.round(Number($('volume').value) * 100)}%`);
}
function setVolume(level) {
  volumeTouched = Date.now();
  showVolume(Math.min(Math.max(level, 0), 1));
  sendVolume(Number($('volume').value));
}

// Stop takes the helper and its relay down whether or not the TV answers
// (the service worker sees to that), so the remote does not wait for it.
function stop() {
  castEnded();
  setStatus('Stopped');
  send({ cmd: 'control', action: 'stop', value: 0 }).catch((e) => setStatus(`Stopped here, but the TV did not confirm: ${e.message}`, 'err'));
}

// ---- stats for the running cast (helper sends one snapshot a second) ----
let sparkLine = null;
function drawSpark(values) {
  if (!sparkLine?.isConnected) {
    const NS = 'http://www.w3.org/2000/svg';
    const base = document.createElementNS(NS, 'line');
    for (const [k, v] of Object.entries({ x1: 0, y1: 39, x2: 300, y2: 39 })) base.setAttribute(k, v);
    sparkLine = document.createElementNS(NS, 'polyline');
    $('spark').replaceChildren(base, sparkLine);
  }
  const top = Math.max(1, ...values);
  sparkLine.setAttribute('points', values.map((v, i) => `${((i / 59) * 300).toFixed(1)},${(38 - (v / top) * 34).toFixed(1)}`).join(' '));
}

function showMetrics(m) {
  const num = (v) => typeof v === 'number' && Number.isFinite(v);
  if (!m || !['mbps', 'bytes', 'stalls', 'stallMs', 'segments', 'prefetchHits', 'retries', 'errors', 'ttfbMs'].every((k) => num(m[k]))) return;
  const t = describeMetrics(m);
  $('mSpeed').textContent = t.speed;
  $('mStalls').textContent = t.stalls;
  $('mStart').textContent = t.start;
  $('mTotals').textContent = t.totals;
  state.spark = [...(state.spark || []), m.mode === 'proxy' ? m.mbps : 0].slice(-60);
  // An attribute, not the property: <svg> has no `hidden` property.
  $('spark').toggleAttribute('hidden', m.mode !== 'proxy');
  if (m.mode === 'proxy') drawSpark(state.spark);
  if (m.mode !== state.mode) {
    state.mode = m.mode;
    showPlayer();
  }
}

function resetMetrics() {
  state.spark = [];
  for (const id of ['mSpeed', 'mStart']) $(id).textContent = '–';
  $('mStalls').textContent = '0';
  $('mTotals').textContent = '';
  $('spark').replaceChildren();
}

const STATE_TEXT = new Map([['PLAYING', 'Playing'], ['PAUSED', 'Paused'], ['BUFFERING', 'Buffering…'], ['IDLE', 'Idle']]);

// Where playback is now: the TV's last report plus the time since (dated by
// the service worker), but only while that report says the TV is playing. A
// current helper reports every couple of seconds; when its reports stop
// coming, the clock stops too instead of running off on its own. NaN: no
// position reported yet.
const REPORT_FRESH = 8000;
const positionNow = (m, total) => positionAt(m, total, Date.now(), state.stream ? REPORT_FRESH : 0);

// No duration: a live stream (or not known yet).
const duration = (m) => (m?.duration > 0 && Number.isFinite(m.duration) ? m.duration : 0);

// Draws the remote from state.media (null: the TV has not reported yet).
function showPlayer() {
  const m = state.media || {};
  const paused = m.state === 'PAUSED';
  $('iconPlay').toggleAttribute('hidden', !paused);
  $('iconPause').toggleAttribute('hidden', paused);
  $('playPause').title = paused ? 'Play (Space)' : 'Pause (Space)';
  $('playPause').setAttribute('aria-label', paused ? 'Play' : 'Pause');

  const text = m.idleReason === 'FINISHED' ? 'Finished' : STATE_TEXT.get(m.state) || 'Starting';
  const flow = STATE_TEXT.has(m.state) ? m.state.toLowerCase() : '';
  $('pill').dataset.state = flow;
  if ($('pillText').textContent !== text) $('pillText').textContent = text; // announced only when it changes
  showRoute(flow);
  renderSpecs($('castRows'), state.mode ? describeStream(state.stream, { mode: state.mode, privateRelay: state.privateRelay }) : []);
  $('castInfo').hidden = !state.mode;
  showProgress();
  showTracks(m);
}

// The path the video takes, drawn as it is: from the site straight to the
// TV, or through this computer. The line moves while the TV plays and stands
// still while it waits.
function showRoute(flow) {
  const route = routeOf({ mode: state.mode, privateRelay: state.privateRelay, converted: state.stream?.converted });
  const site = state.site || 'the site';
  $('route').hidden = !route.key;
  $('route').dataset.route = route.key;
  $('route').dataset.flow = flow;
  $('routeMac').hidden = $('routeWire2').hidden = !route.via;
  $('routeMacIcon').toggleAttribute('hidden', !route.via); // an attribute: <svg> has no `hidden` property
  // The host's name without its port: the line is short, and the full
  // address is one click away in the list.
  $('routeSite').textContent = state.site.replace(/:\d+$/, '') || 'Site';
  $('routeSite').title = state.site;
  $('routeMac').textContent = route.key === 'convert' ? 'Converts sound' : route.key === 'private' ? 'Private relay' : 'Relays';
  const text = !route.key
    ? ''
    : route.via
      ? `${route.label}: from ${site} through this computer to the TV.`
      : `Direct: the TV fetches the video from ${site} itself.`;
  if ($('routeText').textContent !== text) $('routeText').textContent = text;
}

// The bar and the clock: all that changes between two reports from the TV.
// While the bar is dragged it shows where the hand is, not where the TV is.
function showProgress() {
  const m = state.media || {};
  const total = duration(m); // none: the bar is inactive
  const now = state.scrub ?? positionNow(m, total);
  const bar = $('progress');
  $('progressFill').style.width = `${total ? (100 * (now || 0)) / total : 0}%`;
  bar.setAttribute('aria-disabled', String(!total));
  bar.setAttribute('aria-valuemax', String(Math.round(total)));
  bar.setAttribute('aria-valuenow', String(total ? Math.round(now || 0) : 0));
  bar.setAttribute('aria-valuetext', total ? `${fmt(now)} of ${fmt(total)}` : fmt(now));
  $('timeNow').textContent = fmt(now);
  $('timeTotal').textContent = total ? fmt(total) : '';
}

// Subtitle and audio tracks the TV found in the stream. Their names come from
// the site's manifest: text only. The pickers are rebuilt only when the list
// or the TV's choice changes, not on every tick: that would close an open one.
function showTracks(m) {
  const tracks = (Array.isArray(m.tracks) ? m.tracks : []).filter((t) => Number.isInteger(t?.id) && (t.type === 'TEXT' || t.type === 'AUDIO')).slice(0, 64);
  const active = new Set(Array.isArray(m.activeTrackIds) ? m.activeTrackIds : []);
  const key = JSON.stringify([tracks, [...active]]);
  if (key === state.tracksKey) return;
  state.tracksKey = key;
  const fill = (select, row, list, off) => {
    select.replaceChildren();
    if (off) select.append(new Option('Off', ''));
    list.forEach((t, i) => select.append(new Option([t.name, t.language].filter((s) => typeof s === 'string' && s).join(' · ') || `Track ${i + 1}`, String(t.id))));
    select.value = String(list.find((t) => active.has(t.id))?.id ?? (off ? '' : list[0]?.id));
    row.hidden = list.length < (off ? 1 : 2); // one audio track is no choice
  };
  fill($('subs'), $('subsRow'), tracks.filter((t) => t.type === 'TEXT'), true);
  fill($('audio'), $('audioRow'), tracks.filter((t) => t.type === 'AUDIO'), false);
  $('tracks').hidden = $('subsRow').hidden && $('audioRow').hidden;
}

// The TV wants the full list of tracks that are on: the audio one too.
function pickTracks() {
  const m = state.media || {};
  const isAudio = (id) => Array.isArray(m.tracks) && m.tracks.some((t) => t.id === id && t.type === 'AUDIO');
  // No audio picker (one track, or none listed): what the TV plays now stays.
  const audio = $('audioRow').hidden ? (Array.isArray(m.activeTrackIds) ? m.activeTrackIds.filter(isAudio) : []) : [Number($('audio').value)];
  control('tracks', 0, [...audio, ...($('subs').value ? [Number($('subs').value)] : [])]);
}

// Between the TV's reports the remote counts along by itself.
setInterval(() => {
  if (state.media?.state === 'PLAYING' && !$('controls').hidden) showProgress();
}, 500);

function showMedia(m) {
  if (m.state === 'IDLE' && m.idleReason) {
    // A new cast replaces what was playing: the old video's farewell is not news.
    if (state.busy && m.idleReason === 'INTERRUPTED') return;
    // Over for the service worker too: a remote for nothing helps nobody, so
    // back to the form, where the next cast starts.
    castEnded();
    // The helper may know why (say, sound the TV cannot decode) and what to do.
    const hint = typeof m.hint === 'string' ? m.hint.slice(0, 400) : '';
    setStatus(m.idleReason === 'FINISHED' ? 'Finished' : hint || `TV stopped: ${m.idleReason.toLowerCase()}`, m.idleReason === 'ERROR' ? 'err' : '');
    return;
  }
  // The TV says it plays, the helper sees its position standing still: it is
  // loading. Shown as buffering, and the clock waits (see positionAt).
  if (m.stalled === true && m.state === 'PLAYING') m = { ...m, state: 'BUFFERING' };
  state.media = state.seeking == null ? m : { ...m, currentTime: state.seeking };
  showPlayer();
}

chrome.runtime.onMessage.addListener((m, sender) => {
  if (sender.id !== chrome.runtime.id || sender.tab || !sender.url?.startsWith(chrome.runtime.getURL(''))) return;
  if (!m || typeof m !== 'object') return;
  if (m.type === 'device') {
    if (typeof m.device?.id !== 'string' || typeof m.device.name !== 'string' || typeof m.device.host !== 'string') return;
    state.devices.set(m.device.id, m.device);
    renderDevices();
  } else if (m.type === 'media' && typeof m.state === 'string') {
    showMedia(m);
  } else if (m.type === 'volume' && typeof m.level === 'number') {
    if (Date.now() - volumeTouched > 1000) showVolume(m.level);
  } else if (m.type === 'metrics') {
    showMetrics(m);
  } else if (m.type === 'stream' && typeof m.mode === 'string') {
    // The helper loaded the video another way (through the relay, after the
    // TV gave up on fetching it itself).
    const was = state.mode;
    state.mode = m.mode;
    state.stream = cleanInfo(m.stream);
    if (state.casting) {
      if (was === 'direct' && m.mode === 'proxy') setStatus('The TV could not fetch this video itself, so it is now relayed through this computer.', 'ok');
      showPlayer();
    }
  } else if (m.type === 'helper' && m.outdated === true) {
    setStatus('The helper is older than this extension. Run install.sh again to update it.', 'err');
  } else if (m.type === 'disconnected') {
    castEnded();
    if (typeof m.reason === 'string') setStatus(m.reason.slice(0, 200), 'err');
  }
});

$('device').addEventListener('change', () => {
  updateCastButton();
  warm();
});
$('relay').addEventListener('change', (e) => chrome.storage.local.set({ relay: e.target.checked }));
chrome.storage.local.get('relay').then(({ relay }) => ($('relay').checked = !!relay));
$('rescan').addEventListener('click', discover);
$('cast').addEventListener('click', cast);
$('stop').addEventListener('click', stop);
$('playPause').addEventListener('click', togglePlay);
$('volume').addEventListener('input', (e) => setVolume(Number(e.target.value)));
for (const b of document.querySelectorAll('[data-seek]')) b.addEventListener('click', () => seekBy(Number(b.dataset.seek)));

// The progress bar is a slider: click or drag to jump (the TV is told once,
// on release), arrow keys for 10 s steps, Page Up/Down for a minute, Home for
// the start. A live stream (no duration) cannot be seeked.
const bar = $('progress');
const pointed = (e) => {
  const box = bar.getBoundingClientRect();
  return Math.min(Math.max((e.clientX - box.left) / box.width, 0), 1);
};
bar.addEventListener('pointerdown', (e) => {
  const total = duration(state.media);
  if (!total || e.button !== 0) return;
  try {
    bar.setPointerCapture(e.pointerId); // the drag may leave the thin bar
  } catch {}
  bar.classList.add('scrubbing');
  state.scrub = pointed(e) * total;
  showProgress();
});
bar.addEventListener('pointermove', (e) => {
  const total = duration(state.media);
  if (!total) return;
  const at = pointed(e);
  const tip = $('scrubTip');
  tip.textContent = fmt(at * total);
  tip.style.left = `clamp(20px, ${(100 * at).toFixed(2)}%, calc(100% - 20px))`;
  tip.hidden = false;
  if (state.scrub == null) return;
  state.scrub = at * total;
  showProgress();
});
const endScrub = (commit) => () => {
  if (!bar.matches(':hover')) $('scrubTip').hidden = true;
  if (state.scrub == null) return;
  const t = state.scrub;
  state.scrub = null;
  bar.classList.remove('scrubbing');
  if (commit) seekTo(t);
  else showProgress();
};
bar.addEventListener('pointerup', endScrub(true));
bar.addEventListener('pointercancel', endScrub(false));
bar.addEventListener('pointerleave', () => {
  if (state.scrub == null) $('scrubTip').hidden = true;
});
const SEEK_KEYS = new Map([['ArrowLeft', -10], ['ArrowDown', -10], ['ArrowRight', 10], ['ArrowUp', 10], ['PageDown', -60], ['PageUp', 60]]);
bar.addEventListener('keydown', (e) => {
  if (!duration(state.media) || !(SEEK_KEYS.has(e.key) || e.key === 'Home')) return;
  e.preventDefault();
  if (e.key === 'Home') seekTo(0);
  else seekBy(SEEK_KEYS.get(e.key));
});

// The remote's keys, wherever the focus is, unless the focused control has
// its own use for them: Space or K plays and pauses, Left/Right seek 10 s,
// Up/Down change the volume.
document.addEventListener('keydown', (e) => {
  if ($('controls').hidden || e.defaultPrevented || e.ctrlKey || e.metaKey || e.altKey) return;
  if (e.target.closest?.('select, input, [role="slider"]')) return;
  if (e.key === 'k' || e.key === 'K' || (e.key === ' ' && !e.target.closest?.('button, summary'))) togglePlay();
  else if (e.key === 'ArrowLeft') seekBy(-10);
  else if (e.key === 'ArrowRight') seekBy(10);
  else if (e.key === 'ArrowUp') setVolume(Number($('volume').value) + 0.05);
  else if (e.key === 'ArrowDown') setVolume(Number($('volume').value) - 0.05);
  else return;
  e.preventDefault();
});

// Whether the stats are open is the user's choice, kept across popups.
chrome.storage.local.get('statsOpen').then(({ statsOpen }) => {
  if (statsOpen === false) $('metrics').open = false;
  $('metrics').addEventListener('toggle', () => chrome.storage.local.set({ statsOpen: $('metrics').open }));
});
$('gear').addEventListener('click', () => {
  const open = $('settings').hidden;
  $('settings').hidden = !open;
  $('gear').setAttribute('aria-expanded', String(open));
});
$('subs').addEventListener('change', pickTracks);
$('audio').addEventListener('change', pickTracks);
$('castOther').addEventListener('click', () => {
  setView('choose');
  probeSome();
});
chrome.storage.local.get('aboutOpen').then(({ aboutOpen }) => {
  $('about').open = aboutOpen === true;
  $('about').addEventListener('toggle', () => chrome.storage.local.set({ aboutOpen: $('about').open }));
});
chrome.storage.local.get('castInfoOpen').then(({ castInfoOpen }) => {
  if (castInfoOpen === false) $('castInfo').open = false;
  $('castInfo').addEventListener('toggle', () => chrome.storage.local.set({ castInfoOpen: $('castInfo').open }));
});
$('backToPlaying').addEventListener('click', () => setView('playing'));
// Asks Chrome for site access. Must be called straight from a click: Chrome
// only accepts the request during the click itself, so it goes first, before
// any await. Until the user answers nothing else would change on screen, so
// say what is going on and offer the tab route in case the prompt is hidden.
function askForAccess(pattern, label, fallback) {
  const asking = chrome.permissions.request({ origins: [pattern] });
  setStatus(`Chrome is asking for access to ${label}. Click Allow in its prompt.`);
  setAction('No prompt from Chrome? Ask in a tab instead', () => chrome.tabs.create({ url: chrome.runtime.getURL(`grant.html#${new URLSearchParams(fallback)}`) }));
  return asking.then(
    (granted) => {
      setAction(null);
      setStatus(granted ? '' : 'Access was not allowed.', granted ? '' : 'err');
      return granted;
    },
    (e) => {
      setStatus(`Chrome refused the request: ${e.message}`, 'err');
      return false;
    },
  );
}

$('grantSite').addEventListener('click', () => {
  const g = state.grant;
  if (!g) return;
  const pattern = `${g.origin}/*`;
  const asked = askForAccess(pattern, new URL(g.origin).host, { origin: g.origin, tab: String(state.tab.id), watch: g.reload ? '1' : '' });
  // Chrome may close this popup while its prompt is open, so the follow-up
  // (reloading a watched site) is left to the service worker.
  if (g.reload) chrome.storage.session.set({ pendingReload: { tabId: state.tab.id, origin: pattern, watch: true } }).catch(() => {});
  asked.then((granted) => {
    if (!granted) return chrome.storage.session.remove('pendingReload');
    if (!g.reload) return scan();
    $('grantSite').hidden = true;
    setStatus('Play the video, then reopen XCast');
  });
});

// Automatic mode: one permission for every HTTPS site, once. After that the
// scan reaches embedded players by itself and the watcher runs everywhere.
$('auto').addEventListener('change', (e) => {
  if (!e.target.checked) {
    chrome.storage.local.set({ auto: false });
    chrome.permissions.remove({ origins: [ALL_SITES] }).finally(() => scan().catch(() => {}));
    return setStatus('Automatic mode is off: XCast asks per site again.');
  }
  askForAccess(ALL_SITES, 'all HTTPS sites', { all: '1' }).then(async (granted) => {
    e.target.checked = granted;
    await chrome.storage.local.set({ auto: granted });
    if (granted) {
      setStatus('Automatic mode is on. Pages opened from now on are watched from the start.', 'ok');
      state.rescans = 0;
      scan().catch(() => {});
    }
  });
});
isAuto().then((on) => ($('auto').checked = on));

// If access arrives by another route (the tab fallback) while this popup is
// still open, pick it up.
chrome.permissions.onAdded.addListener(async () => {
  setAction(null);
  setStatus('');
  $('auto').checked = await isAuto();
  state.rescans = 0;
  scan().catch(() => {});
});
$('action').addEventListener('click', () => (async () => state.action?.())().catch((e) => setStatus(e.message, 'err')));

// Everything starts in parallel: cached TVs render instantly, discovery and
// page scanning run concurrently, and an active session restores controls.
loadDevices();
discover();
scan().catch(() => renderStreams('XCast cannot read this page.'));
send({ cmd: 'state' })
  .then(async (r) => {
    if (r.active) {
      state.casting = true;
      if (typeof r.mode === 'string') state.mode = r.mode;
      state.stream = cleanInfo(r.stream);
      const { castNote } = await chrome.storage.session.get('castNote').catch(() => ({}));
      if (typeof castNote?.site === 'string') state.site = castNote.site.slice(0, 255);
      state.privateRelay = castNote?.privateRelay === true;
      setView('playing');
      showPlayer();
    }
    if (r.active && r.media) showMedia(r.media);
    if (typeof r.volume?.level === 'number') showVolume(r.volume.level);
    if (r.active && r.metrics) showMetrics(r.metrics);
  })
  .catch(() => {});
