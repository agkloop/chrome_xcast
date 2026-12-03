// Pure helpers of the popup: no DOM, no chrome.*. Everything here turns
// numbers and short codes into the words on screen, so it can be tested with
// plain node (see test/lib.test.mjs).

// ---- formatters ----
export const fmtClock = (t) => {
  if (!Number.isFinite(t) || t < 0) return '--:--';
  const s = Math.floor(t % 60).toString().padStart(2, '0');
  const m = Math.floor(t / 60) % 60;
  const h = Math.floor(t / 3600);
  return h ? `${h}:${m.toString().padStart(2, '0')}:${s}` : `${m}:${s}`;
};
export const fmtBytes = (n) => (n >= 1e9 ? `${(n / 1e9).toFixed(2)} GB` : n >= 1e6 ? `${Math.round(n / 1e6)} MB` : `${Math.round(n / 1e3)} KB`);
export const fmtSecs = (ms) => `${(ms / 1000).toFixed(1)} s`;
export const fmtBitrate = (bps) => (bps >= 1e6 ? `${(bps / 1e6).toFixed(1)} Mbps` : `${Math.round(bps / 1e3)} kbps`);

// Turns a metrics snapshot into the texts on screen.
export function describeMetrics(m) {
  const relayed = m.mode === 'proxy';
  const stallTime = m.stalls ? ` (${fmtSecs(m.stallMs)})` : '';
  const hit = m.segments > 0 ? ` · read-ahead ${Math.round((100 * m.prefetchHits) / m.segments)}%` : '';
  const count = (n, word) => `${n} ${word}${n === 1 ? '' : 's'}`;
  const trouble = m.retries || m.errors ? ` · ${count(m.retries, 'retry').replace('retrys', 'retries')}, ${count(m.errors, 'error')}` : '';
  return {
    speed: relayed ? `${m.mbps.toFixed(1)} Mbps` : '–',
    stalls: `${m.stalls}${stallTime}`,
    start: Number.isFinite(m.startMs) ? fmtSecs(m.startMs) : '–',
    totals: relayed
      ? `Relayed ${fmtBytes(m.bytes)}${hit}${trouble} · site answers in ${Math.round(m.ttfbMs)} ms`
      : 'Direct: the TV fetches the video itself, so there is no relay traffic to measure.',
  };
}

// ---- the clock ----
// The TV reports its position when something changes, and the helper asks it
// every couple of seconds while it plays. Between two reports the remote
// counts along by itself, but only while the last report says PLAYING: a TV
// that is loading (BUFFERING, also the helper's "stalled") stands still, and
// so does the clock. `fresh` is how long a report may be counted on (0: no
// limit, for a helper that does not send regular reports).
export function positionAt(m, total, now, fresh = 0) {
  if (!m || !Number.isFinite(m.currentTime)) return NaN;
  let since = 0;
  if (m.state === 'PLAYING' && m.stalled !== true && Number.isFinite(m.at)) {
    since = Math.max(now - m.at, 0);
    if (fresh > 0) since = Math.min(since, fresh);
  }
  return Math.min(Math.max(m.currentTime + since / 1000, 0), total || Infinity);
}

// ---- quality ----
const LADDER = [144, 240, 360, 480, 540, 576, 720, 1080, 1440, 2160, 4320];

// The class a picture belongs to ("1080p"), from its pixel size. A wide film
// is less tall than its class (1920x800 is still 1080p), a portrait clip is
// named by its short side. 0: unknown.
export function qualityOf(width, height) {
  const w = Number.isFinite(width) && width > 0 ? Math.round(width) : 0;
  const h = Number.isFinite(height) && height > 0 ? Math.round(height) : 0;
  if (!h && !w) return 0;
  const q = !w ? h : !h ? Math.round((w * 9) / 16) : h > w ? w : Math.max(h, Math.round((w * 9) / 16));
  let best = LADDER[0];
  for (const rung of LADDER) if (Math.abs(rung - q) < Math.abs(best - q)) best = rung;
  return Math.abs(best - q) <= best * 0.08 ? best : q;
}

export const qualityLabel = (q) => (q > 0 ? `${q}p` : '');

// A quality named in an address or in a player's own label for it: "1080p",
// "1920x1080", "_720.", "hd1080". Bare numbers count only when they are a
// usual picture height and stand alone, so an id or a date is not taken for
// one. 0: nothing said.
export function qualityHint(text) {
  if (typeof text !== 'string' || !text) return 0;
  const s = text.slice(0, 4096).toLowerCase();
  let m = /(?:^|[^a-z0-9])(\d{3,4})x(\d{3,4})(?![0-9])/.exec(s);
  if (m && LADDER.includes(qualityOf(Number(m[1]), Number(m[2])))) return qualityOf(Number(m[1]), Number(m[2]));
  m = /(?:^|[^0-9])(4320|2160|1440|1080|720|576|540|480|360|240|144)p(?![a-z0-9])/.exec(s);
  if (m) return Number(m[1]);
  if (/(?:^|[^a-z0-9])(4k|uhd)(?![a-z0-9])/.test(s)) return 2160;
  m = /(?:^|[^a-z0-9])(?:hd|sd|q|res|h|x)?[_-]?(2160|1440|1080|720|480|360|240)(?![a-z0-9])/.exec(s);
  return m ? Number(m[1]) : 0;
}

// What the page knew about one stream, as numbers only: nothing a page wrote
// is ever shown as text.
export function guessQuality({ url, label, width, height } = {}) {
  const fromVideo = qualityOf(width, height);
  if (fromVideo) return fromVideo;
  let path = '';
  try {
    const u = new URL(url);
    path = decodeURIComponent(u.pathname);
  } catch {}
  return qualityHint(label) || qualityHint(path);
}

// ---- what the helper found out ----
const CODE = /^[a-z0-9.+-]{1,16}$/;
const int = (v, max) => (Number.isInteger(v) && v > 0 && v <= max ? v : 0);
const num = (v, max) => (typeof v === 'number' && Number.isFinite(v) && v > 0 && v <= max ? v : 0);
const code = (v) => (typeof v === 'string' && CODE.test(v) ? v : '');

// Keeps the fields this popup knows, each checked: whatever else arrives (from
// a newer helper, or because something went wrong) is dropped, not shown.
export function cleanInfo(raw) {
  if (!raw || typeof raw !== 'object') return null;
  const kind = ['file', 'hls', 'dash'].includes(raw.kind) ? raw.kind : '';
  if (!kind) return null;
  const heights = Array.isArray(raw.heights) ? [...new Set(raw.heights.map((h) => int(h, 10000)).filter(Boolean))].sort((a, b) => b - a).slice(0, 12) : [];
  return {
    kind,
    container: code(raw.container),
    live: raw.live === true,
    width: int(raw.width, 20000),
    height: int(raw.height, 20000),
    heights,
    videoCodec: code(raw.videoCodec),
    audioCodec: code(raw.audioCodec),
    channels: int(raw.channels, 64),
    duration: num(raw.duration, 1e7),
    size: num(raw.size, 1e15),
    bitrate: num(raw.bitrate, 1e12),
    convert: raw.convert === 'audio' ? 'audio' : '',
    ffmpeg: raw.ffmpeg === true,
    converted: raw.converted === true,
  };
}

const VIDEO = new Map([
  ['h264', ['H.264', 'The most widely supported picture format. Every Chromecast and TV plays it.']],
  ['hevc', ['HEVC (H.265)', 'A newer picture format: the same quality in about half the data. 4K Chromecasts and recent TVs play it; older ones may show a black screen.']],
  ['av1', ['AV1', 'The newest picture format, very compact. Only recent TVs and Chromecasts decode it.']],
  ['vp9', ['VP9', "Google's picture format, common on the web. Chromecasts from the Ultra onward play it."]],
  ['vp8', ['VP8', 'An older web picture format. Every Chromecast plays it.']],
  ['mpeg4', ['MPEG-4 Part 2', 'An old picture format (DivX, Xvid). Most Cast players refuse it.']],
]);
const AUDIO = new Map([
  ['aac', 'AAC'],
  ['ac3', 'Dolby Digital'],
  ['eac3', 'Dolby Digital Plus'],
  ['mp3', 'MP3'],
  ['opus', 'Opus'],
  ['flac', 'FLAC'],
  ['vorbis', 'Vorbis'],
]);
const LAYOUT = new Map([[1, 'mono'], [2, 'stereo'], [6, '5.1'], [8, '7.1']]);

export const videoName = (c) => VIDEO.get(c)?.[0] || (c ? c.toUpperCase() : '');
export function audioName(c, channels) {
  const name = AUDIO.get(c) || (c ? c.toUpperCase() : '');
  const layout = LAYOUT.get(channels) || (channels > 0 ? `${channels} channels` : '');
  return [name, layout].filter(Boolean).join(' ');
}

const TYPE = new Map([['mp4', 'MP4'], ['webm', 'WebM'], ['mp3', 'MP3'], ['hls', 'HLS'], ['dash', 'DASH'], ['mov', 'MOV'], ['m4a', 'M4A'], ['aac', 'AAC']]);

// The type shown before the helper has looked: from the address alone.
export function typeFromUrl(url) {
  let p = '';
  try {
    p = new URL(url).pathname.toLowerCase();
  } catch {}
  if (p.endsWith('.m3u8')) return 'HLS';
  if (p.endsWith('.mpd')) return 'DASH';
  if (p.endsWith('.webm')) return 'WebM';
  if (p.endsWith('.mov')) return 'MOV';
  if (/\.(mp4|m4v)$/.test(p)) return 'MP4';
  return 'Video';
}

// One row of the list: the big quality, the type next to it, and two short
// lines of specifics. `info` is the helper's answer (cleanInfo), `guess` what the page
// suggested until then.
export function summarize(url, info, guess = 0) {
  const adaptive = info && info.kind !== 'file';
  const best = info ? qualityOf(info.width, info.height) || info.heights[0] || 0 : 0;
  const q = best || guess;
  const out = {
    quality: qualityLabel(q) || (info && !info.videoCodec && info.audioCodec ? 'Audio' : ''),
    exact: !!best,
    type: (info && (TYPE.get(info.container) || TYPE.get(info.kind))) || typeFromUrl(url),
    facts: [], // what it is made of: picture and sound formats
    shape: [], // how much of it there is: length and size, or the qualities on offer
    warn: '',
  };
  if (!info) return out;
  if (info.videoCodec) out.facts.push(videoName(info.videoCodec));
  const sound = audioName(info.audioCodec, info.channels);
  if (sound) out.facts.push(sound);
  if (info.live) out.shape.push('Live');
  if (adaptive && info.heights.length > 1) out.shape.push(`${info.heights.length} qualities`);
  if (!adaptive && info.duration) out.shape.push(fmtClock(info.duration));
  if (!adaptive && info.size) out.shape.push(fmtBytes(info.size));
  if (info.convert === 'audio') out.warn = info.ffmpeg ? 'Sound gets converted for the TV' : 'The TV may refuse this sound';
  return out;
}

// ---- the explained details ----
// How the video travels. `host` is the site's host name (shown as text).
export function routeOf({ mode, privateRelay, converted }) {
  if (mode === 'direct') return { key: 'direct', label: 'Direct', via: false };
  if (mode !== 'proxy') return { key: '', label: '', via: false };
  if (converted) return { key: 'convert', label: 'Relay, sound converted', via: true };
  return privateRelay ? { key: 'private', label: 'Private relay', via: true } : { key: 'relay', label: 'Relay', via: true };
}

const ROUTE_WHY = {
  direct: 'The TV fetches the video from the site by itself. This computer only told it where to look: nothing passes through here, and the video keeps playing if you close Chrome or this computer sleeps.',
  relay: 'The site would not serve the TV on its own (it wants your cookies, the page you came from, or a browser), so this computer fetches the video and passes it to the TV over your home network. Keep this computer awake while it plays.',
  private: 'Private relay is on: the site only ever talks to this computer and never learns about the TV. The video passes through here, so keep this computer awake while it plays.',
  convert: 'This TV refuses the sound as the site sends it, so XCast converts the sound to Dolby Digital on this computer while it plays. The picture is passed on untouched. The converted pieces sit in XCast’s own folder and are deleted when the cast ends.',
};

const CONTAINER_WHY = {
  file: 'One file that holds picture and sound. The TV reads it from start to end and can jump anywhere in it.',
  hls: 'The video is cut into short pieces listed in a playlist. Where several qualities are offered, the TV picks the one your connection can carry and may switch while playing.',
  dash: 'The video is cut into short pieces described by a manifest. Where several qualities are offered, the TV picks the one your connection can carry and may switch while playing.',
};

function soundWhy(info) {
  const many = info.channels > 2;
  const layout = many ? `${LAYOUT.get(info.channels) || info.channels} means ${info.channels} separate channels: surround sound.` : info.channels === 2 ? 'Stereo: two channels, left and right.' : info.channels === 1 ? 'Mono: one channel.' : '';
  if (info.converted) return `${layout} This TV's player does not decode AAC with more than two channels, so XCast converts it to Dolby Digital, which the TV hands to a sound bar or receiver as surround.`.trim();
  if (info.convert === 'audio' && info.ffmpeg) return `${layout} This TV's player usually refuses AAC with more than two channels. XCast will convert it to Dolby Digital while casting.`.trim();
  if (info.convert === 'audio') return `${layout} This TV's player usually refuses AAC with more than two channels and stops with an error. To have XCast convert it while casting, install ffmpeg (brew install ffmpeg), then run ./install.sh again.`.trim();
  if (info.audioCodec === 'ac3' || info.audioCodec === 'eac3') return `${layout} A Dolby format: the TV passes it to a sound bar or receiver as it is.`.trim();
  return `${layout} The format the sound is stored in. This one plays on every Chromecast.`.trim();
}

// The rows of a details panel: what is known, each with what it means. With
// `cast` (mode, privateRelay) the first row says how the video travels.
// flag: 'note' for what XCast does about it, 'warn' for what may go wrong.
// open: the line explains itself without being asked (the one thing to know
// about this video); the others open when the user wants them.
export function describeStream(info, cast = null) {
  const rows = [];
  const add = (key, term, value, why, flag = '', open = false) => value && rows.push({ key, term, value, why, flag, open });
  if (cast) {
    const route = routeOf({ mode: cast.mode, privateRelay: cast.privateRelay, converted: info?.converted });
    add('route', 'Sent', route.label, ROUTE_WHY[route.key] || '', route.key === 'convert' ? 'note' : '', true);
  }
  if (!info) return rows;
  const q = qualityOf(info.width, info.height);
  if (info.width && info.height) {
    const wide = q > info.height ? ' The picture is less tall than its class because the black bars above and below are left out of the file.' : '';
    add('resolution', 'Resolution', `${info.width} × ${info.height}`, `The picture's size in pixels: ${qualityLabel(q)}. More pixels look sharper on a large screen and need a faster connection.${wide}`);
  } else if (info.heights.length || info.height) {
    const list = (info.heights.length ? info.heights : [info.height]).map(qualityLabel);
    add('resolution', 'Resolution', list.length > 1 ? `up to ${list[0]}` : list[0], list.length > 1 ? `Offered in ${list.join(', ')}. The TV chooses, and changes its mind when the connection does.` : 'The height of the picture in pixels. More pixels look sharper on a large screen and need a faster connection.');
  }
  if (info.videoCodec) add('video', 'Picture format', videoName(info.videoCodec), VIDEO.get(info.videoCodec)?.[1] || 'How the picture is compressed. The TV has to know this format to show it.');
  const sound = audioName(info.audioCodec, info.channels);
  if (sound) {
    const becomes = info.converted ? `${sound} → Dolby Digital${LAYOUT.get(info.channels) ? ` ${LAYOUT.get(info.channels)}` : ''}` : sound;
    const flag = info.convert === 'audio' && !info.ffmpeg && !info.converted ? 'warn' : info.converted || info.convert === 'audio' ? 'note' : '';
    // Before a cast this is the news; during one the first line has said it.
    add('audio', 'Sound', becomes, soundWhy(info), flag, flag === 'warn' || (flag === 'note' && !cast));
  }
  const type = TYPE.get(info.container) || TYPE.get(info.kind) || '';
  add('container', 'Packaging', info.live ? `${type}, live` : type, `${CONTAINER_WHY[info.kind]}${info.live ? ' This one is live: it has no end and cannot be rewound.' : ''}`);
  if (info.bitrate) add('bitrate', 'Bitrate', fmtBitrate(info.bitrate), 'How much data one second of video takes. The site, your Wi-Fi and (when relayed) this computer all have to keep up with it, or the TV stops to buffer.');
  if (info.size) add('size', 'Size', fmtBytes(info.size), info.converted ? 'The whole file as the site has it. The converted copy takes about as much space in XCast’s folder until the cast ends.' : 'The whole file as the site has it. Nothing is saved on this computer.');
  if (info.duration) add('duration', 'Length', fmtClock(info.duration), 'The running time written in the file.');
  return rows;
}

// ---- small things ----
// A short, stable name for a URL in the session store: the address itself is
// never written anywhere.
export async function urlKey(url) {
  const hash = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(url));
  return [...new Uint8Array(hash).slice(0, 12)].map((b) => b.toString(16).padStart(2, '0')).join('');
}

// Runs jobs a few at a time; what is added while all slots are busy waits.
export function queue(limit) {
  const waiting = [];
  let running = 0;
  const next = () => {
    if (running >= limit || !waiting.length) return;
    const { job, resolve } = waiting.shift();
    running++;
    Promise.resolve()
      .then(job)
      .then(
        (v) => v,
        () => null,
      )
      .then((v) => {
        running--;
        resolve(v);
        next();
      });
  };
  return (job) =>
    new Promise((resolve) => {
      waiting.push({ job, resolve });
      next();
    });
}
