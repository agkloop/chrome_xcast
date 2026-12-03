// sw.js is a plain service-worker script, not a module: each test runs it in a
// vm context of its own with a stub `chrome`, plays the native helper by hand
// and asks for `state` the way the popup does.

import assert from 'node:assert/strict';
import fs from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const source = fs.readFileSync(new URL('../sw.js', import.meta.url), 'utf8');
const POPUP = { id: 'x', url: 'chrome-extension://x/popup.html' };

const settle = () => new Promise((resolve) => setImmediate(resolve));

function load() {
  const posted = []; // what sw.js sent to the helper
  const sent = []; // what it broadcast to the popup
  let fromHost, onMessage;
  const ev = () => ({ addListener() {} });
  const chrome = {
    storage: {
      local: { setAccessLevel() {}, get: async () => ({}), set: async () => {} },
      session: { get: async () => ({}), remove: async () => {} },
      onChanged: ev(),
    },
    runtime: {
      id: 'x',
      lastError: null,
      getURL: (p) => `chrome-extension://x/${p}`,
      onInstalled: ev(),
      connectNative: () => ({
        onMessage: { addListener: (f) => (fromHost = f) },
        onDisconnect: ev(),
        postMessage: (m) => posted.push(m),
        disconnect() {},
      }),
      sendMessage: async (m) => void sent.push(m),
      onMessage: { addListener: (f) => (onMessage = f) },
    },
    permissions: { onAdded: ev(), onRemoved: ev(), getAll: async () => ({}) },
    scripting: {},
    tabs: {},
  };
  // sw.js arms a timeout per helper call and one for idle shutdown. They are
  // real but unref'd, so a test that leaves one pending does not hold node open.
  const timeout = (fn, ms) => setTimeout(fn, ms).unref();
  vm.runInNewContext(source, { chrome, setTimeout: timeout, clearTimeout, Date, URL, console }, { filename: 'sw.js' });

  const ask = (msg, sender = POPUP) => new Promise((resolve) => onMessage(msg, sender, resolve));
  return { posted, sent, ask, onMessage, host: (m) => fromHost(m) };
}

// Opens the native port with a cast and lets the helper accept it: from here
// on sw.js is in the state it has while something is playing.
async function casting() {
  const sw = load();
  const cast = sw.ask({ cmd: 'cast', device: {}, media: {} });
  await settle();
  sw.host({ id: sw.posted.find((m) => m.type === 'cast').id, ok: true, mode: 'proxy' });
  assert.equal((await cast).ok, true);
  return sw;
}

test('a media report is dated when it arrives', async () => {
  const sw = await casting();
  const before = Date.now();
  sw.host({ type: 'media', state: 'PLAYING', currentTime: 12.5, idleReason: '', duration: 600 });
  const after = Date.now();

  const { active, media } = await sw.ask({ cmd: 'state' });
  assert.equal(active, true);
  assert.equal(media.currentTime, 12.5);
  assert.ok(Number.isFinite(media.at) && media.at >= before && media.at <= after, `at = ${media.at}`);
  assert.equal(sw.sent.at(-1).at, media.at, 'the open popup gets the same date');
});

test('the duration is kept when a later report leaves it out', async () => {
  const sw = await casting();
  sw.host({ type: 'media', state: 'BUFFERING', currentTime: 0, idleReason: '', duration: 600 });
  sw.host({ type: 'media', state: 'PLAYING', currentTime: 12.5, idleReason: '' });

  const { media } = await sw.ask({ cmd: 'state' });
  assert.equal(media.state, 'PLAYING');
  assert.equal(media.duration, 600);
  assert.equal(sw.sent.at(-1).duration, 600, 'the open popup gets it too');
});

test('a duration of 0 replaces the old one', async () => {
  const sw = await casting();
  sw.host({ type: 'media', state: 'PLAYING', currentTime: 12.5, idleReason: '', duration: 600 });
  // A live stream: 0 is a value, not a missing one.
  sw.host({ type: 'media', state: 'PLAYING', currentTime: 3, idleReason: '', duration: 0 });
  sw.host({ type: 'media', state: 'PAUSED', currentTime: 4, idleReason: '' });

  const { media } = await sw.ask({ cmd: 'state' });
  assert.equal(media.duration, 0);
});

test('nothing is carried across a disconnect', async () => {
  const sw = await casting();
  sw.host({ type: 'media', state: 'PLAYING', currentTime: 12.5, idleReason: '', duration: 600 });
  sw.host({ type: 'disconnected' });

  let state = await sw.ask({ cmd: 'state' });
  assert.equal(state.active, false);
  assert.equal(state.media, null);

  sw.host({ type: 'media', state: 'PLAYING', currentTime: 1, idleReason: '' });
  state = await sw.ask({ cmd: 'state' });
  assert.equal(state.media.duration, undefined);
});

test('a final IDLE ends the cast', async () => {
  const sw = await casting();
  sw.host({ type: 'media', state: 'IDLE', currentTime: 0, idleReason: '' }); // between two videos
  assert.equal((await sw.ask({ cmd: 'state' })).active, true);

  sw.host({ type: 'media', state: 'IDLE', currentTime: 0, idleReason: 'FINISHED' });
  const { active, media } = await sw.ask({ cmd: 'state' });
  assert.equal(active, false);
  assert.equal(media.idleReason, 'FINISHED');
});

test('only our own extension pages are answered', async () => {
  const sw = load();
  const strangers = {
    'a content script': { ...POPUP, tab: { id: 1 } },
    'another extension': { ...POPUP, id: 'y' },
    'a web page': { id: 'x', url: 'https://example.com/' },
  };
  for (const [who, sender] of Object.entries(strangers)) {
    let replied = false;
    assert.equal(sw.onMessage({ cmd: 'state' }, sender, () => (replied = true)), false, who);
    await settle();
    assert.equal(replied, false, who);
  }
  assert.equal(sw.posted.length, 0, 'and none of them woke the helper');

  let answer;
  assert.equal(sw.onMessage({ cmd: 'state' }, POPUP, (r) => (answer = r)), true);
  await settle();
  assert.equal(answer.ok, true);
});

// The extension and the helper are installed separately. On every new
// connection sw.js asks the helper which protocol it speaks.
test('a helper that is older than the extension is reported to the popup', async () => {
  const outdated = (sw) => sw.sent.filter((m) => m.type === 'helper' && m.outdated === true).length;
  const hello = (sw) => sw.posted.find((m) => m.type === 'hello');

  let sw = await casting();
  assert.ok(hello(sw), 'asked on connect');
  sw.host({ id: hello(sw).id, ok: true, proto: 2 });
  await settle();
  assert.equal(outdated(sw), 0, 'a current helper is not news');

  sw = await casting(); // one from before probes and stream details
  sw.host({ id: hello(sw).id, ok: true, proto: 1 });
  await settle();
  assert.equal(outdated(sw), 1, 'the version before this one');

  sw = await casting(); // a helper from before the question existed
  sw.host({ id: hello(sw).id, ok: false, code: 'BAD_REQUEST', error: 'unknown request type' });
  await settle();
  assert.equal(outdated(sw), 1);

  sw = await casting();
  sw.host({ id: hello(sw).id, ok: true, proto: 0 });
  await settle();
  assert.equal(outdated(sw), 1, 'an answer below what the extension needs');
});

// What a stream is made of (picture size, formats) is asked of the helper
// without casting anything.
test('a probe is passed to the helper and its answer back', async () => {
  const sw = load();
  const media = { url: 'https://cdn.example/film.mp4', referer: 'https://example.com/watch' };
  const asked = sw.ask({ cmd: 'probe', media });
  await settle();
  const sent = sw.posted.find((m) => m.type === 'probe');
  assert.deepEqual(sent.media, media);
  assert.equal(sent.device, undefined, 'no TV is involved');
  sw.host({ id: sent.id, ok: true, info: { kind: 'file', height: 1080 } });
  const answer = await asked;
  assert.equal(answer.ok, true);
  assert.equal(answer.info.height, 1080);
  assert.equal((await sw.ask({ cmd: 'state' })).active, false, 'looking is not casting');
});

test('a probe the helper refuses is an error, not a hang', async () => {
  const sw = load();
  const asked = sw.ask({ cmd: 'probe', media: { url: 'https://cdn.example/film.mp4' } });
  await settle();
  sw.host({ id: sw.posted.find((m) => m.type === 'probe').id, ok: false, code: 'BAD_REQUEST', error: 'unknown request type' });
  const answer = await asked;
  assert.equal(answer.ok, false);
  assert.equal(answer.code, 'BAD_REQUEST');
});

// How a cast travels and what is in it: said in the answer to the cast, kept
// for a popup opened later, replaced when the helper loads the video another
// way, gone with the cast.
test('the stream details of a cast are kept for the popup', async () => {
  const sw = load();
  const cast = sw.ask({ cmd: 'cast', device: {}, media: {} });
  await settle();
  sw.host({ id: sw.posted.find((m) => m.type === 'cast').id, ok: true, mode: 'direct', stream: { kind: 'file', height: 800, converted: false } });
  assert.equal((await cast).stream.height, 800, 'the popup that cast gets them at once');

  let state = await sw.ask({ cmd: 'state' });
  assert.equal(state.mode, 'direct');
  assert.equal(state.stream.height, 800);

  // The TV gave up on fetching it itself: the helper went through the relay.
  sw.host({ type: 'stream', mode: 'proxy', stream: { kind: 'file', height: 800, converted: true } });
  state = await sw.ask({ cmd: 'state' });
  assert.equal(state.mode, 'proxy');
  assert.equal(state.stream.converted, true);
  assert.equal(sw.sent.at(-1).type, 'stream', 'an open popup is told');

  sw.host({ type: 'disconnected' });
  state = await sw.ask({ cmd: 'state' });
  assert.equal(state.mode, '');
  assert.equal(state.stream, null);
});

test('a new cast does not inherit the details of the one before', async () => {
  const sw = load();
  const answer = async (reply) => {
    const before = sw.posted.filter((m) => m.type === 'cast').length;
    const cast = sw.ask({ cmd: 'cast', device: {}, media: {} });
    await settle();
    sw.host({ id: sw.posted.filter((m) => m.type === 'cast')[before].id, ok: true, ...reply });
    await cast;
  };
  await answer({ mode: 'proxy', stream: { kind: 'hls', heights: [1080, 720] } });
  await answer({ mode: 'direct' }); // say, an older helper: no details at all
  const state = await sw.ask({ cmd: 'state' });
  assert.equal(state.mode, 'direct');
  assert.equal(state.stream, null);
});

test('a stalled report reaches the popup as it is, with its hint', async () => {
  const sw = await casting();
  sw.host({ type: 'media', state: 'BUFFERING', stalled: true, currentTime: 40, idleReason: '', duration: 600 });
  let { media } = await sw.ask({ cmd: 'state' });
  assert.equal(media.state, 'BUFFERING');
  assert.equal(media.stalled, true);

  sw.host({ type: 'media', state: 'PLAYING', currentTime: 41, idleReason: '' });
  ({ media } = await sw.ask({ cmd: 'state' }));
  assert.equal(media.stalled, undefined, 'not carried over to the next report');

  sw.host({ type: 'media', state: 'IDLE', currentTime: 0, idleReason: 'ERROR', hint: 'Install ffmpeg' });
  ({ media } = await sw.ask({ cmd: 'state' }));
  assert.equal(media.hint, 'Install ffmpeg');
});
