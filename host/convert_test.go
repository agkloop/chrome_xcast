package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// box builds one MP4 box.
func box(typ string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	b := binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))
	return append(append(b, typ...), body...)
}

func u16(v int) []byte   { return binary.BigEndian.AppendUint16(nil, uint16(v)) }
func u32(v int) []byte   { return binary.BigEndian.AppendUint32(nil, uint32(v)) }
func zeros(n int) []byte { return make([]byte, n) }

// track builds a trak whose sample tables take up tables bytes, as a film's do.
func track(handler string, entry []byte, tables int) []byte {
	return box("trak", box("tkhd", zeros(84)),
		box("mdia", box("mdhd", zeros(4), zeros(8), u32(1000), u32(60000), zeros(4)),
			box("hdlr", zeros(8), []byte(handler), zeros(13)),
			box("minf", box("stbl", box("stsd", zeros(4), u32(1), entry), box("stco", zeros(tables))))))
}

func videoEntry(format string, w, h int) []byte {
	return box(format, zeros(6), u16(1), zeros(16), u16(w), u16(h), zeros(50), box("avcC", zeros(8)))
}

// aacEntry: an mp4a entry that says entryChannels itself, and cfg in the
// decoder configuration (which is what counts for AAC).
func aacEntry(entryChannels, cfg int, longLengths bool) []byte {
	asc := []byte{0x10 | byte(3>>1), byte(3&1)<<7 | byte(cfg)<<3} // AAC-LC, 48 kHz
	n := func(v int) []byte {
		if longLengths {
			return []byte{0x80, 0x80, 0x80, byte(v)}
		}
		return []byte{byte(v)}
	}
	dsi := append(append([]byte{0x05}, n(len(asc))...), asc...)
	dc := append(append([]byte{0x04}, n(13+len(dsi))...), append(append([]byte{0x40, 0x15}, zeros(11)...), dsi...)...)
	es := append(append([]byte{0x03}, n(3+len(dc))...), append([]byte{0, 1, 0}, dc...)...)
	return box("mp4a", zeros(6), u16(1), zeros(8), u16(entryChannels), u16(16), zeros(4), u32(48000<<16),
		box("esds", zeros(4), es))
}

// film is an MP4 with H.264 picture and the given audio entry; its tables
// are large, and moovLast puts the index behind the media as a camera does.
func film(audio []byte, moovLast bool) []byte {
	moov := box("moov", box("mvhd", zeros(4), zeros(8), u32(1000), u32(60000), zeros(80)),
		track("vide", videoEntry("avc1", 1920, 800), 300<<10), track("soun", audio, 100<<10))
	ftyp := box("ftyp", []byte("isom"), zeros(4), []byte("isomiso2"))
	if moovLast {
		return bytes.Join([][]byte{ftyp, box("mdat", zeros(1<<20)), moov}, nil)
	}
	return bytes.Join([][]byte{ftyp, moov, box("mdat", zeros(1<<20))}, nil)
}

// ranged serves b the way a site does, counting requests and bytes.
func ranged(b []byte, fetches, sent *int) mp4Source {
	return func(off int64, n int) ([]byte, error) {
		*fetches++
		if off >= int64(len(b)) {
			return nil, io.EOF
		}
		out := b[off:min(off+int64(n), int64(len(b)))]
		*sent += len(out)
		return out, nil
	}
}

func TestMP4Details(t *testing.T) {
	for _, c := range []struct {
		name     string
		file     []byte
		audio    string
		channels int
		fetches  int
	}{
		{"5.1 AAC that calls itself stereo", film(aacEntry(2, 6, false), false), "aac", 6, 2},
		{"index behind the media", film(aacEntry(2, 6, true), true), "aac", 6, 3},
		{"stereo", film(aacEntry(2, 2, false), false), "aac", 2, 2},
		{"7.1", film(aacEntry(2, 7, false), false), "aac", 8, 2},
		{"Dolby Digital 5.1", film(box("ac-3", zeros(6), u16(1), zeros(8), u16(2), u16(16), zeros(4), u32(48000<<16),
			box("dac3", []byte{0x10, 0x3d, 0xc0})), false), "ac3", 6, 2},
		{"MP3 in an mp4a entry", film(bytes.Replace(aacEntry(2, 2, false), []byte{0x40, 0x15}, []byte{0x6b, 0x15}, 1), false), "mp3", 2, 2},
	} {
		fetches, sent := 0, 0
		si, err := mp4Details(ranged(c.file, &fetches, &sent))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if si.VideoCodec != "h264" || si.Width != 1920 || si.Height != 800 || si.AudioCodec != c.audio || si.Channels != c.channels || si.Duration != 60 {
			t.Errorf("%s: %+v", c.name, si)
		}
		if (c.audio == "aac" && c.channels > 2) != si.needsAudioConvert() {
			t.Errorf("%s: needs converting = %v", c.name, si.needsAudioConvert())
		}
		// The megabytes of tables and media are never asked for.
		if fetches > c.fetches || sent > mp4First+2*mp4Block {
			t.Errorf("%s: %d requests, %d bytes", c.name, fetches, sent)
		}
	}
	for name, b := range map[string][]byte{
		"a web page":     []byte("<!doctype html><html><body>" + strings.Repeat("x", 4000)),
		"empty":          nil,
		"cut in the box": film(aacEntry(2, 6, false), false)[:300],
		"no tracks":      bytes.Join([][]byte{box("ftyp", zeros(8)), box("moov", box("mvhd", zeros(100)))}, nil),
		"endless boxes":  bytes.Repeat(box("free"), 10000),
	} {
		fetches, sent := 0, 0
		if si, err := mp4Details(ranged(b, &fetches, &sent)); err == nil {
			t.Errorf("%s read as a video: %+v", name, si)
		}
		if fetches > mp4Fetches {
			t.Errorf("%s: %d requests", name, fetches)
		}
	}
}

func FuzzMP4Details(f *testing.F) {
	f.Add(film(aacEntry(2, 6, false), false)[:4096])
	f.Add(film(aacEntry(2, 6, true), true)[:200])
	f.Add(aacEntry(2, 7, true))
	f.Fuzz(func(t *testing.T, b []byte) {
		fetches, sent := 0, 0
		si, err := mp4Details(ranged(b, &fetches, &sent))
		if fetches > mp4Fetches {
			t.Fatalf("%d requests", fetches)
		}
		if err == nil && (si.Channels < 0 || si.Channels > 64 || si.Width < 0 || si.Height < 0 || si.Duration < 0 || si.Duration > 1e7) {
			t.Fatalf("out of bounds: %+v", si)
		}
		esdsInfo(b)
	})
}

func TestManifestDetails(t *testing.T) {
	var si streamInfo
	hlsDetails([]byte("#EXTM3U\n"+
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"Surround\",CHANNELS=\"6\",URI=\"a.m3u8\"\n"+
		"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS=\"avc1.4d401e,mp4a.40.2\"\nlow.m3u8\n"+
		"#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080,CODECS=\"avc1.640028,mp4a.40.2\"\nhigh.m3u8\n"+
		"#EXT-X-STREAM-INF:BANDWIDTH=2500000,RESOLUTION=1280x720\nmid.m3u8\n"+
		"#EXT-X-STREAM-INF:BANDWIDTH=2600000,RESOLUTION=1280x720\nmid2.m3u8\n"+
		"#EXT-X-STREAM-INF:BANDWIDTH=1,RESOLUTION=99999999x99999999\nbad.m3u8\n"), &si)
	if si.Height != 1080 || si.Width != 1920 || si.Bitrate != 5000000 || si.VideoCodec != "h264" || si.AudioCodec != "aac" || si.Channels != 6 ||
		len(si.Heights) != 3 || si.Heights[0] != 1080 || si.Heights[2] != 360 || si.Duration != 0 {
		t.Fatalf("master playlist: %+v", si)
	}
	si = streamInfo{}
	hlsDetails([]byte("#EXTM3U\n#EXTINF:4.5,\na.ts\n#EXTINF:5.5,\nb.ts\n#EXT-X-ENDLIST\n"), &si)
	if si.Duration != 10 {
		t.Fatalf("media playlist: %+v", si)
	}
	si = streamInfo{}
	hlsDetails([]byte("#EXTM3U\n#EXTINF:4.5,\na.ts\n"), &si) // still running: no length
	if si.Duration != 0 {
		t.Fatalf("live playlist has a length: %+v", si)
	}
	si = streamInfo{}
	for i := 0; i < 40; i++ {
		si.addQuality(16*i, 100+i, 1)
	}
	if len(si.Heights) != maxHeights || si.Heights[0] != 139 {
		t.Fatalf("qualities not bounded: %v", si.Heights)
	}

	si = streamInfo{}
	dashDetails([]byte(`<MPD type="static" mediaPresentationDuration="PT1H2M3.5S"><Period>
		<AdaptationSet mimeType="video/mp4" codecs="hvc1.1.6.L120"><Representation width="3840" height="2160" bandwidth="9000000"/>
		<Representation width="1280" height="720" bandwidth="2000000"/></AdaptationSet>
		<AdaptationSet mimeType="audio/mp4"><Representation codecs="ec-3" bandwidth="640000">
		<AudioChannelConfiguration schemeIdUri="urn:x" value="6"/></Representation></AdaptationSet></Period></MPD>`), &si)
	if si.Height != 2160 || si.VideoCodec != "hevc" || si.AudioCodec != "eac3" || si.Channels != 6 || si.Duration != 3723.5 || len(si.Heights) != 2 {
		t.Fatalf("DASH: %+v", si)
	}
	dashDetails([]byte(`<MPD><Period><AdaptationSet><Representation height="`), &si) // cut off: nothing breaks
	if name, _ := codecName("javascript:alert(1)"); name != "" {
		t.Fatalf("an unknown codec is passed on as %q", name)
	}
}

// A TV that says PLAYING while its position stands still is reported as
// buffering, and as playing again once it moves.
func TestStalledPlayback(t *testing.T) {
	var events []map[string]any
	h := newHost(func(v any) {
		b, _ := json.Marshal(v)
		var m map[string]any
		json.Unmarshal(b, &m)
		events = append(events, m)
	})
	job := &castJob{m: &mediaReq{}, plan: &mediaPlan{mode: "proxy"}, loaded: time.Now()}
	h.mu.Lock()
	h.app, h.job = &receiverApp{}, job
	h.mu.Unlock()
	now := time.Now()
	for i, c := range []struct {
		state   string
		pos     float64
		after   time.Duration
		stalled bool
	}{
		{"BUFFERING", 0, 0, false},
		{"PLAYING", 0, 0, false},
		{"PLAYING", 2, 2 * time.Second, false},
		{"PLAYING", 2.1, 2 * time.Second, true},        // 0.1 s of film in 2 s
		{"PLAYING", 2.1, 300 * time.Millisecond, true}, // too soon to say otherwise
		{"PLAYING", 4, 2 * time.Second, false},
		{"PLAYING", 300, 2 * time.Second, false}, // a seek forward
		{"PLAYING", 10, 2 * time.Second, false},  // and back
		{"PAUSED", 10, 2 * time.Second, false},
		{"PAUSED", 10, 5 * time.Second, false},
		{"PLAYING", 10, 5 * time.Second, false}, // just resumed
		{"PLAYING", 10, 2 * time.Second, true},
	} {
		now = now.Add(c.after)
		if got := job.note(c.state, c.pos, now); got != c.stalled {
			t.Fatalf("step %d (%s at %v): stalled = %v", i, c.state, c.pos, got)
		}
	}
	// As the popup sees it.
	job.state, job.pos, job.posAt = "PLAYING", 50, time.Now().Add(-2*time.Second)
	h.onCastEvent("MEDIA_STATUS", []byte(`{"status":[{"mediaSessionId":7,"playerState":"PLAYING","currentTime":50.05}]}`))
	if ev := events[len(events)-1]; ev["state"] != "BUFFERING" || ev["stalled"] != true || ev["currentTime"] != 50.05 {
		t.Fatalf("event = %v", ev)
	}
	job.posAt = time.Now().Add(-2 * time.Second)
	h.onCastEvent("MEDIA_STATUS", []byte(`{"status":[{"mediaSessionId":7,"playerState":"PLAYING","currentTime":52}]}`))
	if ev := events[len(events)-1]; ev["state"] != "PLAYING" || ev["stalled"] != nil {
		t.Fatalf("event = %v", ev)
	}
}

// standIn puts a shell script where ffmpeg would be. It writes what ffmpeg
// would (one segment, a playlist that is still growing) and stays alive.
func standIn(t *testing.T, script string) (argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args")
	bin := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+argsFile+"'\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	old := ffmpegPath
	ffmpegPath = func() string { return bin }
	t.Cleanup(func() { ffmpegPath = old })
	return argsFile
}

// Its picture begins two seconds before the position asked for, as a real
// one does when that position is not a key frame.
const growing = `for a; do case $a in *index.m3u8) out=$a;; esac; done
dir=$(dirname "$out")
printf '#software: x\n#tb 0: 1/1000\n#media_type 0: video\n0,      -2080,      -2000,       40,      100, 0x0\n'
printf 'SEGMENT' > "$dir/s00000.ts"
printf '#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:12.5,\ns00000.ts\n' > "$out"
exec sleep 30
`

func TestConvertedStream(t *testing.T) {
	argsFile := standIn(t, growing)
	file := filepath.Join(t.TempDir(), "Holiday.mp4")
	if err := os.WriteFile(file, film(aacEntry(2, 6, false), false), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHost(func(any) {})
	defer h.shutdown()
	dev := netip.MustParseAddr("127.0.0.1")
	plan, err := h.planFile(dev, file)
	if err != nil || plan.stream == nil || plan.stream.Convert != "audio" || !plan.stream.FFmpeg {
		t.Fatalf("plan = %+v, %v", plan.stream, err)
	}
	source := plan.contentID
	m := &mediaReq{file: file, CurrentTime: 20}
	if got := h.withConversion(context.Background(), dev, nil, nil, &mediaReq{file: file, Mode: "direct"}, plan); got.conv != nil {
		t.Fatal("converted although the user chose Direct")
	}
	plan = h.withConversion(context.Background(), dev, nil, nil, m, plan)
	c := plan.conv
	if c == nil || plan.contentType != ctHLS || plan.kind != "hls" || plan.live || c.start != 18 || c.total != 60 || !plan.described().Converted {
		t.Fatalf("not converted: %+v (%s)", plan, plan.convErr)
	}
	if strings.Contains(plan.contentID, "Holiday") || strings.Contains(plan.contentID, c.dir) || !strings.Contains(plan.contentID, "/c/") {
		t.Fatalf("address for the TV: %s", plan.contentID)
	}
	// ffmpeg was told to read the relay, from where the viewer was, and to
	// open nothing but HTTP.
	args, _ := os.ReadFile(argsFile)
	for _, want := range []string{"-i\n" + source + "\n", "-noaccurate_seek\n-ss\n20.000\n", "-f\nframecrc\npipe:1\n", "-protocol_whitelist\nhttp,tcp\n", "-c:v\ncopy\n", "-c:a\nac3\n", c.dir} {
		if !strings.Contains(string(args), want) {
			t.Fatalf("ffmpeg arguments lack %q:\n%s", want, args)
		}
	}
	get := func(raw string) (int, string, http.Header) {
		t.Helper()
		resp, err := http.Get(raw)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}
	code, list, hdr := get(plan.contentID)
	if code != 200 || hdr.Get("Content-Type") != ctHLS || !strings.Contains(list, "s00000.ts") {
		t.Fatalf("playlist: %d %q", code, list)
	}
	// Still growing: the TV is told to begin at the beginning, and it is not
	// declared finished.
	if !strings.Contains(list, "#EXT-X-START:TIME-OFFSET=0") || strings.Contains(list, "ENDLIST") {
		t.Fatalf("playlist for a growing stream: %q", list)
	}
	dir := plan.contentID[:strings.LastIndexByte(plan.contentID, '/')+1]
	if code, body, hdr := get(dir + "s00000.ts"); code != 200 || body != "SEGMENT" || hdr.Get("Content-Type") != "video/mp2t" {
		t.Fatalf("segment: %d %q", code, body)
	}
	os.WriteFile(filepath.Join(c.dir, "secret.txt"), []byte("SECRET"), 0o600)
	os.WriteFile(filepath.Join(filepath.Dir(c.dir), "lock2"), []byte("SECRET"), 0o600)
	for _, name := range []string{"secret.txt", "lock", "..%2Flock2", "%2e%2e/lock2", "s00000.ts/../secret.txt", "s0000.ts", ""} {
		if code, body, _ := get(dir + name); code == 200 || strings.Contains(body, "SECRET") {
			t.Fatalf("%q served from the converter's folder: %d %q", name, code, body)
		}
	}
	// A token for another folder name opens nothing.
	forged := h.prox.base + "/" + plan.sess.id + "/c/" + plan.sess.seal('c', "elsewhere") + "/" + convPlaylist
	if code, _, _ := get(forged); code != 404 {
		t.Fatalf("forged folder token: %d", code)
	}
	if got := c.seconds(); got != 12.5 {
		t.Fatalf("converted so far = %v", got)
	}

	// The end of the session ends ffmpeg and removes what it wrote.
	h.prox.drop(plan.sess)
	if !c.finished() {
		t.Fatal("ffmpeg still runs after its session was revoked")
	}
	if _, err := os.Stat(c.dir); !os.IsNotExist(err) {
		t.Fatalf("converted files left behind: %v", err)
	}
	if code, _, _ := get(plan.contentID); code == 200 {
		t.Fatal("playlist served after the session was revoked")
	}
	// If ffmpeg stops before the end, the stream is closed where it stands.
	done := &converter{done: make(chan struct{})}
	close(done.done)
	if out := string(done.playlist([]byte("#EXTM3U\n#EXTINF:4,\ns00000.ts\n"))); !strings.HasSuffix(out, "#EXT-X-ENDLIST\n") {
		t.Fatalf("playlist of a stopped converter: %q", out)
	}
}

func TestKeyFrameStart(t *testing.T) {
	const real = "#software: Lavf\n#tb 0: 1/96000\n#media_type 0: video\n#codec_id 0: h264\n0,    -482940,    -474932,     4004,    46896, 0x61bb814d\n"
	if got := keyFrameStart(real, 600); got < 595.052 || got > 595.054 {
		t.Fatalf("start = %v", got)
	}
	for name, out := range map[string]string{
		"nothing yet":        "",
		"no first picture":   "#tb 0: 1/96000\n",
		"no time base":       "0, -482940, -474932, 4004, 46896, 0x0\n",
		"after the position": "#tb 0: 1/1000\n0, 0, 500, 40, 1, 0x0\n",
		"minutes before":     "#tb 0: 1/1000\n0, -90000, -90000, 40, 1, 0x0\n",
		"before the film":    "#tb 0: 1/1\n0, -50, -50, 1, 1, 0x0\n",
		"a zero time base":   "#tb 0: 1/0\n0, -5, -5, 1, 1, 0x0\n",
		"not a number":       "#tb 0: 1/1000\n0, x, y, 40, 1, 0x0\n",
	} {
		if got := keyFrameStart(out, 40); got != 40 {
			t.Errorf("%s: start = %v", name, got)
		}
	}
	// From the beginning there is nothing to correct, and nothing is asked.
	for _, a := range convArgs("http://x/v", "/d", 0, &streamInfo{VideoCodec: "h264"}) {
		if a == "-noaccurate_seek" || a == "framecrc" || a == "-ss" {
			t.Fatalf("from the beginning: %q", a)
		}
	}
	for _, a := range convArgs("http://x/v", "/d", 30, &streamInfo{AudioCodec: "aac"}) {
		if a == "framecrc" {
			t.Fatal("sound only: asks for a picture")
		}
	}
}

func TestConverterFails(t *testing.T) {
	standIn(t, "echo 'first line' >&2\necho '[http @ 0x1] http://10.0.0.1:4000/abc/u/TOKEN/v.mp4: Invalid data found' >&2\nexit 1\n")
	_, err := startConverter(context.Background(), "http://10.0.0.1:4000/abc/u/TOKEN/v.mp4", 0, nil)
	if err == nil || !strings.Contains(err.Error(), "Invalid data found") || strings.Contains(err.Error(), "TOKEN") {
		t.Fatalf("err = %v", err)
	}
	root, _ := convRoot()
	if left, _ := os.ReadDir(root); len(left) != 1 { // its lock file
		t.Fatalf("left behind: %v", left)
	}
	// Folders of helpers that are gone are swept; one that is in use is not.
	base := filepath.Dir(root)
	stale := filepath.Join(base, "stale")
	os.MkdirAll(filepath.Join(stale, "x"), 0o700)
	os.WriteFile(filepath.Join(stale, "lock"), nil, 0o600)
	sweepConv(base)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("abandoned folder not removed")
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatal("the folder in use was removed")
	}

	ffmpegPath = func() string { return "" }
	if _, err := startConverter(context.Background(), "http://10.0.0.1/x", 0, nil); err == nil {
		t.Fatal("converted without ffmpeg")
	}
}

// Who may read what from a session that converts: the TV everything, this
// computer only the source, anyone else nothing.
func TestConverterAccess(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a.mp4")
	os.WriteFile(file, []byte("FILM"), 0o600)
	tv, self, other := netip.MustParseAddr("10.0.0.2"), netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.3")
	p := &proxy{base: "http://10.0.0.1:4000", local: self, sessions: map[string]*session{}}
	s, err := p.newSession(nil, tv)
	if err != nil {
		t.Fatal(err)
	}
	s.file, s.fileType = file, "video/mp4"
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, convPlaylist), []byte("#EXTM3U\n"), 0o600)
	c := &converter{dir: dir, name: "n1", done: make(chan struct{})}
	s.conv = c
	ask := func(from netip.Addr, raw string) int {
		r := httptest.NewRequest(http.MethodGet, raw, nil)
		r.RemoteAddr = netip.AddrPortFrom(from, 5555).String()
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		return w.Code
	}
	src, conv := p.localURL(s), p.convURL(s, c)
	if p.serves(self) || ask(self, src) != 403 {
		t.Fatal("this computer may read a session that does not convert")
	}
	p.allowFeed(s)
	mpd, _ := url.Parse("https://site.example/v/a.mpd")
	dashDir, _ := p.dirURL(s, mpd)
	for _, c := range []struct {
		who  string
		from netip.Addr
		url  string
		code int
	}{
		{"the TV, the converted stream", tv, conv, 200},
		{"the TV, the source", tv, src, 200},
		{"ffmpeg, the source", self, src, 200},
		{"ffmpeg, the converted stream", self, conv, 403},
		{"someone else, the source", other, src, 403},
		{"someone else, the converted stream", other, conv, 403},
		{"someone else, a playlist", other, p.listURL(s, "https://site.example/v/a.m3u8"), 403},
		{"ffmpeg, a DASH directory", self, dashDir + "seg-1.m4s", 403},
	} {
		if got := ask(c.from, c.url); got != c.code {
			t.Errorf("%s: %d, want %d", c.who, got, c.code)
		}
	}
	if !p.serves(self) || p.serves(other) {
		t.Fatal("who gets a connection at all")
	}
}

// A converted stream is counted from where converting began; the popup and
// the TV each get their own clock, and a seek outside what is converted
// starts ffmpeg again from there.
func TestConvertedSeek(t *testing.T) {
	standIn(t, growing)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	events := make(chan map[string]any, 64)
	h := newHost(func(v any) {
		b, _ := json.Marshal(v)
		var m map[string]any
		json.Unmarshal(b, &m)
		select {
		case events <- m:
		default:
		}
	})
	defer h.shutdown()
	next := func(typ, state string) map[string]any {
		t.Helper()
		for {
			select {
			case ev := <-events:
				if ev["type"] == typ && (state == "" || ev["state"] == state) {
					return ev
				}
			case <-ctx.Done():
				t.Fatalf("no %s %s event", typ, state)
			}
		}
	}
	file := filepath.Join(t.TempDir(), "a.mp4")
	os.WriteFile(file, film(aacEntry(2, 6, false), false), 0o600)
	dev := netip.MustParseAddr("127.0.0.1")
	plan, err := h.planFile(dev, file)
	if err != nil {
		t.Fatal(err)
	}
	plan.stream.Duration = 2000
	m := &mediaReq{file: file, CurrentTime: 100, Title: "T"}
	if plan = h.withConversion(ctx, dev, nil, nil, m, plan); plan.conv == nil {
		t.Fatal(plan.convErr)
	}
	first := plan.conv

	devKey, devCert := newDeviceKey(t)
	addr, sent, _ := fakeReceiver(t, devKey, devCert)
	cc, err := dialCast(ctx, addr, func(string) error { return nil }, h.onCastEvent, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	app, err := cc.launch(ctx, defaultReceiver)
	if err != nil {
		t.Fatal(err)
	}
	job := &castJob{m: m, devIP: dev, plan: plan, loaded: time.Now()}
	h.mu.Lock()
	h.cc, h.app, h.msid, h.job = cc, app, 7, job
	h.mu.Unlock()

	// Converting began at the key frame at 1:38, not at 1:40 as asked. The TV
	// says 5 s; the viewer is at 1:43 of 33:20.
	h.onCastEvent("MEDIA_STATUS", []byte(`{"status":[{"mediaSessionId":7,"playerState":"PAUSED","currentTime":5,"media":{"duration":-1}}]}`))
	if ev := next("media", "PAUSED"); ev["currentTime"] != float64(103) || ev["duration"] != float64(2000) {
		t.Fatalf("event = %v", ev)
	}
	// Inside what is converted (12.5 s so far): an ordinary seek, in the TV's clock.
	if err := h.control(ctx, "seek", 108); err != nil {
		t.Fatal(err)
	}
	if got := <-sent; got["type"] != "SEEK" || got["currentTime"] != float64(10) {
		t.Fatalf("sent to the TV: %v", got)
	}
	// Beyond it: converted again from there, loaded from its beginning.
	if err := h.control(ctx, "seek", 900); err != nil {
		t.Fatal(err)
	}
	if ev := next("media", "BUFFERING"); ev["currentTime"] != float64(900) || ev["duration"] != float64(2000) {
		t.Fatalf("event while converting again: %v", ev)
	}
	got := <-sent
	media, _ := got["media"].(map[string]any)
	settled := func() *converter { // the TV answered: the new stream is the job's
		t.Helper()
		for ctx.Err() == nil {
			h.mu.Lock()
			c, busy := job.plan.conv, job.switching
			h.mu.Unlock()
			if !busy {
				return c
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("still switching")
		return nil
	}
	second := settled()
	if got["type"] != "LOAD" || got["currentTime"] != float64(0) || second == first || second.start != 898 || media["contentId"] != job.plan.contentID ||
		media["contentId"] == plan.contentID || media["streamType"] != "BUFFERED" {
		t.Fatalf("load after the seek: %v (converter from %v)", got, second.start)
	}
	if !first.finished() {
		t.Fatal("the first ffmpeg still runs")
	}
	if _, err := os.Stat(first.dir); !os.IsNotExist(err) {
		t.Fatal("the first conversion's files are still there")
	}
	// Back before where this one began: again.
	if err := h.control(ctx, "seek", 50); err != nil {
		t.Fatal(err)
	}
	if got = <-sent; got["type"] != "LOAD" {
		t.Fatalf("sent to the TV: %v", got)
	}
	third := settled()
	if third.start != 48 {
		t.Fatalf("converting from %v", third.start)
	}
	// Stop ends it all.
	if err := h.control(ctx, "stop", 0); err != nil {
		t.Fatal(err)
	}
	if !third.finished() {
		t.Fatal("ffmpeg still runs after Stop")
	}
}

// The TV gives up right after a direct cast: one more try through the relay,
// without the popup hearing of the error. If that fails too, the error comes
// with the reason the stream's details point at.
func TestRetryThroughRelay(t *testing.T) {
	old := ffmpegPath
	ffmpegPath = func() string { return "" }
	defer func() { ffmpegPath = old }()
	body := film(aacEntry(2, 6, false), false)
	var hits atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	}))
	defer site.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var mu sync.Mutex
	var seen []map[string]any
	events := make(chan map[string]any, 64)
	h := newHost(func(v any) {
		b, _ := json.Marshal(v)
		var m map[string]any
		json.Unmarshal(b, &m)
		mu.Lock()
		seen = append(seen, m)
		mu.Unlock()
		select {
		case events <- m:
		default:
		}
	})
	defer h.shutdown()
	u, _ := url.Parse(site.URL + "/film.mp4")
	m := &mediaReq{URL: u.String(), CurrentTime: 30, Title: "T"}
	up := newUpstream(loopbackPolicy(), u, m)
	dev := netip.MustParseAddr("127.0.0.1")
	plan, err := h.plan(ctx, dev, up, u, m, false)
	if err != nil || plan.mode != "direct" || plan.stream.Channels != 6 || plan.stream.Convert != "audio" || plan.stream.FFmpeg || plan.stream.Size != int64(len(body)) {
		t.Fatalf("plan = %+v %+v, %v", plan, plan.stream, err)
	}
	asked := hits.Load()
	if again, _ := h.plan(ctx, dev, up, u, m, false); again.stream.Channels != 6 || hits.Load()-asked > 2 {
		t.Fatalf("details asked for again: %d requests", hits.Load()-asked) // the two probes, not the details
	}

	devKey, devCert := newDeviceKey(t)
	addr, sent, _ := fakeReceiver(t, devKey, devCert)
	cc, err := dialCast(ctx, addr, func(string) error { return nil }, h.onCastEvent, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	app, err := cc.launch(ctx, defaultReceiver)
	if err != nil {
		t.Fatal(err)
	}
	job := &castJob{m: m, u: u, up: up, devIP: dev, plan: plan, loaded: time.Now()}
	h.mu.Lock()
	h.cc, h.app, h.msid, h.job, h.metrics = cc, app, 7, job, newCastMetrics("direct")
	h.mu.Unlock()

	failed := []byte(`{"status":[{"mediaSessionId":7,"playerState":"IDLE","idleReason":"ERROR","currentTime":0}]}`)
	h.onCastEvent("MEDIA_STATUS", failed)
	got := <-sent
	media, _ := got["media"].(map[string]any)
	id, _ := media["contentId"].(string)
	if got["type"] != "LOAD" || got["currentTime"] != float64(30) || !strings.HasPrefix(id, h.prox.base+"/") || strings.Contains(id, "film") {
		t.Fatalf("second load: %v", got)
	}
	for {
		ev := <-events
		if ev["type"] == "stream" {
			st, _ := ev["stream"].(map[string]any)
			if ev["mode"] != "proxy" || st["channels"] != float64(6) {
				t.Fatalf("stream event = %v", ev)
			}
			break
		}
	}
	mu.Lock()
	for _, ev := range seen {
		if ev["type"] == "media" && ev["state"] == "IDLE" {
			t.Fatalf("the popup was told of the error although a second try followed: %v", ev)
		}
	}
	mu.Unlock()
	if !h.metrics.relayed() || !h.awake.held() {
		t.Fatal("after the retry the cast is not treated as relayed")
	}
	// Once only: the same error now ends the cast, with its reason.
	h.onCastEvent("MEDIA_STATUS", failed)
	for {
		ev := <-events
		if ev["type"] == "media" && ev["state"] == "IDLE" {
			hint, _ := ev["hint"].(string)
			if ev["idleReason"] != "ERROR" || !strings.Contains(hint, "5.1") || !strings.Contains(hint, "brew install ffmpeg") {
				t.Fatalf("final event = %v", ev)
			}
			break
		}
	}
	select {
	case got := <-sent:
		t.Fatalf("a third load: %v", got)
	case <-time.After(200 * time.Millisecond):
	}

	// Not for a cast the user forced to Direct, and not long after the start.
	for name, j := range map[string]*castJob{
		"forced direct": {m: &mediaReq{Mode: "direct"}, plan: &mediaPlan{mode: "direct"}, loaded: time.Now()},
		"already relay": {m: &mediaReq{}, plan: &mediaPlan{mode: "proxy"}, loaded: time.Now()},
		"minutes in":    {m: &mediaReq{}, plan: &mediaPlan{mode: "direct"}, loaded: time.Now().Add(-time.Minute)},
		"a local file":  {m: &mediaReq{file: "/x.mp4"}, plan: &mediaPlan{mode: "direct"}, loaded: time.Now()},
	} {
		if j.canRetry() {
			t.Errorf("%s: retried", name)
		}
	}
}

func TestProbeRequest(t *testing.T) {
	h := newHost(func(any) {})
	defer h.shutdown()
	ctx := context.Background()
	for name, m := range map[string]*mediaReq{
		"nothing":       nil,
		"not http":      {URL: "file:///etc/passwd"},
		"this computer": {URL: "http://127.0.0.1:1/a.mp4", AllowLocal: true},
		"the LAN":       {URL: "http://192.168.1.1/a.mp4"},
	} {
		if res, err := h.dispatch(ctx, request{Type: "probe", Media: m}); err == nil {
			t.Errorf("%s: probed, %v", name, res)
		}
	}
	// A probe never carries the user's cookies.
	var cookie atomic.Value
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie.Store(r.Header.Get("Cookie"))
		w.Header().Set("Content-Type", ctHLS)
		io.WriteString(w, "#EXTM3U\n#EXTINF:4,\na.ts\n#EXT-X-ENDLIST\n")
	}))
	defer site.Close()
	m := &mediaReq{URL: site.URL + "/a.m3u8", Cookie: "session=1"}
	_, _ = h.probe(ctx, m) // refused at the dial (loopback), after the cookie was dropped
	if m.Cookie != "" {
		t.Fatal("probe kept the cookie")
	}
}
