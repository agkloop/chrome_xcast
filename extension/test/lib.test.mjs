// The popup's pure helpers: what a stream is called, how its details are
// explained, and when the clock may run.

import assert from 'node:assert/strict';
import test from 'node:test';

import { audioName, cleanInfo, describeMetrics, describeStream, fmtBitrate, fmtClock, guessQuality, positionAt, qualityHint, qualityOf, queue, routeOf, summarize, typeFromUrl, urlKey } from '../lib.js';

test('a picture is named by its class, not by its bare height', () => {
  assert.equal(qualityOf(1920, 1080), 1080);
  assert.equal(qualityOf(1920, 800), 1080, 'a wide film without its black bars');
  assert.equal(qualityOf(1280, 536), 720);
  assert.equal(qualityOf(1080, 1920), 1080, 'portrait: the short side');
  assert.equal(qualityOf(3840, 2160), 2160);
  assert.equal(qualityOf(854, 480), 480);
  assert.equal(qualityOf(0, 720), 720, 'only the height known');
  assert.equal(qualityOf(1200, 900), 900, 'an odd size is given as it is');
  assert.equal(qualityOf(1920, 1036), 1080, 'a few lines short of a class still belongs to it');
  assert.equal(qualityOf(0, 0), 0);
  assert.equal(qualityOf(NaN, undefined), 0);
});

test('a quality is read from an address or a label only when it is clearly one', () => {
  assert.equal(qualityHint('/v/film_1080p.mp4'), 1080);
  assert.equal(qualityHint('/hls/720/index.m3u8'), 720);
  assert.equal(qualityHint('/out/1920x800/video.mp4'), 1080);
  assert.equal(qualityHint('/video_x1080.mp4'), 1080);
  assert.equal(qualityHint('HD 720'), 720);
  assert.equal(qualityHint('4K'), 2160);
  assert.equal(qualityHint('/d/xkxxtfvxz3b4quuongse4ikqj3hsqyita5sfcvt7yro577q5bs3m25iibpj36jkpuhhkh4jn/video.mp4'), 0, 'a token is not a quality');
  assert.equal(qualityHint('/2024/07201080/clip.mp4'), 0, 'nor is a number inside a longer one');
  assert.equal(qualityHint('/id/1080720/x.mp4'), 0);
  assert.equal(qualityHint('/p/7200/x.mp4'), 0);
  assert.equal(qualityHint(''), 0);
  assert.equal(qualityHint(null), 0);
});

test('the decoded size beats the label, the label beats the address', () => {
  assert.equal(guessQuality({ url: 'https://a.example/v_480p.mp4', label: '1080p', width: 1280, height: 720 }), 720);
  assert.equal(guessQuality({ url: 'https://a.example/v_480p.mp4', label: '1080p' }), 1080);
  assert.equal(guessQuality({ url: 'https://a.example/v_480p.mp4' }), 480);
  assert.equal(guessQuality({ url: 'https://a.example/v.mp4?res=1080p' }), 0, 'the query is ignored: anyone can write one');
  assert.equal(guessQuality({ url: 'not a url' }), 0);
  assert.equal(guessQuality(), 0);
});

test("only the fields the popup knows survive, each in its range", () => {
  assert.equal(cleanInfo(null), null);
  assert.equal(cleanInfo({ kind: 'exe' }), null);
  const info = cleanInfo({
    kind: 'hls',
    container: '<b>hls</b>',
    live: 'yes',
    width: 1920.5,
    height: 1080,
    heights: [720, 1080, 720, 'x', -1, 480],
    videoCodec: 'h264',
    audioCodec: 'AAC" onload=',
    channels: 6,
    duration: Infinity,
    size: 4e8,
    bitrate: -5,
    convert: 'audio',
    ffmpeg: 1,
    extra: 'dropped',
  });
  assert.deepEqual(info, {
    kind: 'hls',
    container: '',
    live: false,
    width: 0,
    height: 1080,
    heights: [1080, 720, 480],
    videoCodec: 'h264',
    audioCodec: '',
    channels: 6,
    duration: 0,
    size: 4e8,
    bitrate: 0,
    convert: 'audio',
    ffmpeg: false,
    converted: false,
  });
  assert.equal(cleanInfo({ kind: 'dash', heights: Array.from({ length: 40 }, (_, i) => 100 + i) }).heights.length, 12);
});

test('formats and sound layouts get their usual names', () => {
  assert.equal(audioName('aac', 6), 'AAC 5.1');
  assert.equal(audioName('aac', 2), 'AAC stereo');
  assert.equal(audioName('eac3', 8), 'Dolby Digital Plus 7.1');
  assert.equal(audioName('opus', 1), 'Opus mono');
  assert.equal(audioName('xyz', 4), 'XYZ 4 channels');
  assert.equal(audioName('', 0), '');
  assert.equal(fmtBitrate(1_538_000), '1.5 Mbps');
  assert.equal(fmtBitrate(96_000), '96 kbps');
  assert.equal(fmtClock(2215.8), '36:55');
  assert.equal(fmtClock(NaN), '--:--');
  assert.equal(typeFromUrl('https://a.example/x/master.m3u8?t=1'), 'HLS');
  assert.equal(typeFromUrl('https://a.example/x/video.MP4'), 'MP4');
  assert.equal(typeFromUrl('https://a.example/x/stream'), 'Video');
});

const FILM = cleanInfo({ kind: 'file', container: 'mp4', width: 1920, height: 800, videoCodec: 'h264', audioCodec: 'aac', channels: 6, duration: 2215.8, size: 426246908, bitrate: 1538000, convert: 'audio', ffmpeg: true });

test('a row leads with the quality and says what the video is', () => {
  const row = summarize('https://a.example/d/video.mp4', FILM, 0);
  assert.equal(row.quality, '1080p');
  assert.equal(row.exact, true);
  assert.equal(row.type, 'MP4');
  assert.deepEqual(row.facts, ['H.264', 'AAC 5.1']);
  assert.deepEqual(row.shape, ['36:55', '426 MB']);
  assert.equal(row.warn, 'Sound gets converted for the TV');

  const noTool = summarize('https://a.example/d/video.mp4', { ...FILM, ffmpeg: false }, 0);
  assert.equal(noTool.warn, 'The TV may refuse this sound');

  const guess = summarize('https://a.example/hls/master.m3u8', null, 720);
  assert.deepEqual([guess.quality, guess.exact, guess.type, guess.facts.length], ['720p', false, 'HLS', 0]);

  const adaptive = summarize('https://a.example/hls/master.m3u8', cleanInfo({ kind: 'hls', container: 'hls', heights: [1080, 720, 480], videoCodec: 'h264', audioCodec: 'aac', channels: 2 }), 480);
  assert.equal(adaptive.quality, '1080p', "the helper's answer replaces the page's guess");
  assert.deepEqual(adaptive.facts, ['H.264', 'AAC stereo']);
  assert.deepEqual(adaptive.shape, ['3 qualities']);
  assert.deepEqual(summarize('https://a.example/live.m3u8', cleanInfo({ kind: 'hls', live: true, heights: [720] }), 0).shape, ['Live']);

  assert.equal(summarize('https://a.example/a.mp4', cleanInfo({ kind: 'file', container: 'mp4', audioCodec: 'aac', channels: 2 }), 0).quality, 'Audio');
  assert.equal(summarize('https://a.example/a.mp4', null, 0).quality, '');
});

test('how a cast travels has four names', () => {
  assert.equal(routeOf({ mode: 'direct' }).key, 'direct');
  assert.equal(routeOf({ mode: 'direct', converted: true }).key, 'direct', 'nothing is converted on the way to a TV that fetches it itself');
  assert.equal(routeOf({ mode: 'proxy' }).key, 'relay');
  assert.equal(routeOf({ mode: 'proxy', privateRelay: true }).key, 'private');
  assert.equal(routeOf({ mode: 'proxy', privateRelay: true, converted: true }).key, 'convert');
  assert.equal(routeOf({ mode: '' }).key, '');
  assert.equal(routeOf({ mode: 'direct' }).via, false);
  assert.equal(routeOf({ mode: 'proxy' }).via, true);
});

test('every detail comes with what it means', () => {
  const rows = describeStream({ ...FILM, converted: true }, { mode: 'proxy', privateRelay: false });
  assert.deepEqual(rows.map((r) => r.key), ['route', 'resolution', 'video', 'audio', 'container', 'bitrate', 'size', 'duration']);
  for (const r of rows) assert.ok(r.term && r.value && r.why.length > 20, `${r.key} is explained`);
  const by = Object.fromEntries(rows.map((r) => [r.key, r]));
  assert.equal(by.route.value, 'Relay, sound converted');
  assert.deepEqual(rows.filter((r) => r.open).map((r) => r.key), ['route'], 'during a cast only the first line is open');
  assert.equal(by.resolution.value, '1920 × 800');
  assert.match(by.resolution.why, /1080p/);
  assert.match(by.resolution.why, /black bars/);
  assert.equal(by.audio.value, 'AAC 5.1 → Dolby Digital 5.1');
  assert.equal(by.bitrate.value, '1.5 Mbps');
  assert.equal(by.size.value, '426 MB');
  assert.equal(by.duration.value, '36:55');
});

test('sound the TV may refuse is flagged, with the way out', () => {
  const sound = (info) => describeStream(info).find((r) => r.key === 'audio');
  const missing = sound({ ...FILM, ffmpeg: false });
  assert.equal(missing.flag, 'warn');
  assert.equal(missing.open, true);
  assert.match(missing.why, /brew install ffmpeg/);
  assert.match(missing.why, /install\.sh/);
  const ready = sound(FILM);
  assert.equal(ready.flag, 'note');
  assert.equal(ready.open, true, 'before a cast, the conversion is the news');
  assert.match(ready.why, /will convert/);
  assert.equal(sound({ ...FILM, channels: 2, convert: '' }).flag, '');
  assert.equal(describeStream(FILM).some((r) => r.key === 'route'), false, 'no route before a cast');
});

test('with nothing known there is only the route, or nothing', () => {
  assert.deepEqual(describeStream(null), []);
  const rows = describeStream(null, { mode: 'direct' });
  assert.deepEqual(rows.map((r) => [r.key, r.value]), [['route', 'Direct']]);
  const adaptive = describeStream(cleanInfo({ kind: 'hls', container: 'hls', live: true, heights: [1080, 720] }));
  assert.equal(adaptive.find((r) => r.key === 'resolution').value, 'up to 1080p');
  assert.match(adaptive.find((r) => r.key === 'resolution').why, /1080p, 720p/);
  assert.equal(adaptive.find((r) => r.key === 'container').value, 'HLS, live');
});

// The bug this guards: a TV that was loading from a slow site still said
// PLAYING, and the remote's clock ran ahead of the film.
test('the clock runs only while the last report says playing', () => {
  const at = 1_000_000;
  const report = (state, extra = {}) => ({ state, currentTime: 100, at, ...extra });
  assert.equal(positionAt(report('PLAYING'), 600, at + 3000), 103);
  assert.equal(positionAt(report('BUFFERING'), 600, at + 3000), 100);
  assert.equal(positionAt(report('PAUSED'), 600, at + 3000), 100);
  assert.equal(positionAt(report('PLAYING', { stalled: true }), 600, at + 3000), 100, 'stalled: the TV is loading');
  assert.equal(positionAt(report('PLAYING'), 600, at + 60_000, 8000), 108, 'reports stopped coming: the clock waits');
  assert.equal(positionAt(report('PLAYING'), 600, at + 60_000), 160, 'a helper without regular reports is trusted for longer');
  assert.equal(positionAt(report('PLAYING'), 101, at + 3000), 101, 'never past the end');
  assert.equal(positionAt(report('PLAYING'), 0, at - 5000), 100, 'a clock set back does not rewind');
  assert.ok(Number.isNaN(positionAt({ state: 'PLAYING' }, 600, at)));
  assert.ok(Number.isNaN(positionAt(null, 600, at)));
});

test('the stats texts are what they were', () => {
  const relayed = { mode: 'proxy', mbps: 7.42, bytes: 412e6, stalls: 2, stallMs: 3400, segments: 120, prefetchHits: 114, retries: 1, errors: 0, ttfbMs: 84.4, startMs: 1900 };
  assert.deepEqual(describeMetrics(relayed), {
    speed: '7.4 Mbps',
    stalls: '2 (3.4 s)',
    start: '1.9 s',
    totals: 'Relayed 412 MB · read-ahead 95% · 1 retry, 0 errors · site answers in 84 ms',
  });
  assert.deepEqual(describeMetrics({ mode: 'direct', mbps: 0, bytes: 0, stalls: 0, stallMs: 0, segments: 0, prefetchHits: 0, retries: 0, errors: 0, ttfbMs: 0 }), {
    speed: '–',
    stalls: '0',
    start: '–',
    totals: 'Direct: the TV fetches the video itself, so there is no relay traffic to measure.',
  });
});

test('a URL is stored under a hash, never as itself', async () => {
  const key = await urlKey('https://a.example/secret/token/video.mp4');
  assert.match(key, /^[0-9a-f]{24}$/);
  assert.equal(key, await urlKey('https://a.example/secret/token/video.mp4'));
  assert.notEqual(key, await urlKey('https://a.example/secret/token/video.mp4?x'));
});

test('at most two probes run at a time, and a failed one does not block the rest', async () => {
  const slot = queue(2);
  let running = 0;
  let peak = 0;
  const job = (fail) => async () => {
    peak = Math.max(peak, ++running);
    await new Promise((resolve) => setTimeout(resolve, 5));
    running--;
    if (fail) throw new Error('refused');
    return 'info';
  };
  const results = await Promise.all([slot(job()), slot(job(true)), slot(job()), slot(job()), slot(job(true)), slot(job())]);
  assert.equal(peak, 2);
  assert.deepEqual(results, ['info', null, 'info', 'info', null, 'info']);
});
