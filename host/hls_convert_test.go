package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// tsSound is a transport stream with one frame of sound in it: sound is
// what begins the frame (ADTS for AAC), behind an adaptation field or not.
func tsSound(sound []byte, adaptation bool) []byte {
	b := tsBytes(40)
	p := b[20*188 : 21*188]
	at := 4
	if adaptation {
		p[3] = 0x30
		p[4] = 7
		at = 4 + 1 + 7
	}
	pes := append([]byte{0, 0, 1, 0xc0, 0, 0, 0x80, 0x80, 5, 0x21, 0, 1, 0, 1}, sound...)
	copy(p[at:], pes)
	return b
}

// adts begins an AAC frame: LC, 48 kHz, the given channel configuration.
func adts(cfg byte) []byte { return []byte{0xff, 0xf1, 0x4c | cfg>>2, cfg << 6, 0, 0x1f, 0xfc} }

func TestTSChannels(t *testing.T) {
	for name, c := range map[string]struct {
		body []byte
		want int
	}{
		"5.1":                        {tsSound(adts(6), false), 6},
		"stereo":                     {tsSound(adts(2), false), 2},
		"7.1":                        {tsSound(adts(7), false), 8},
		"behind an adaptation field": {tsSound(adts(6), true), 6},
		"behind a picture's head":    {append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), tsSound(adts(6), false)...), 6},
		"a layout of its own":        {tsSound(adts(0), false), 0},
		"MP3":                        {tsSound([]byte{0xff, 0xfb, 0x90, 0xc4, 0, 0, 0}, false), 0},
		"no sound":                   {tsBytes(40), 0},
		"cut short":                  {tsSound(adts(6), false)[:19*188], 0},
		"not a transport stream":     {bytes.Repeat([]byte("G@\x00\x10"), 2000), 0},
		"nothing":                    {nil, 0},
	} {
		if got := tsAAC(bytes.NewReader(c.body), tsLook); got != c.want {
			t.Errorf("%s: %d channels, want %d", name, got, c.want)
		}
	}
	if got := tsAAC(bytes.NewReader(tsSound(adts(6), false)), 10*188); got != 0 {
		t.Errorf("looked past its limit: %d", got)
	}
}

func TestBestVariant(t *testing.T) {
	base, _ := url.Parse("https://cdn.example/v/master.m3u8")
	const two = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360\nlow.m3u8\n" +
		"#EXT-X-STREAM-INF:RESOLUTION=1920x1080,BANDWIDTH=5000000,CODECS=\"avc1.640028,mp4a.40.2\"\n/hi/index.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=5000000\nsame.m3u8\n#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=9000000,URI=\"iframes.m3u8\"\n"
	if got := bestVariant([]byte(two), base); got != "https://cdn.example/hi/index.m3u8" {
		t.Errorf("best = %q", got)
	}
	// Sound of its own: only the master says which goes with which.
	apart := "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"en\",URI=\"en.m3u8\"\n" + two
	if got := bestVariant([]byte(apart), base); got != "" {
		t.Errorf("with a sound rendition: %q", got)
	}
	subs := "#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"s\",NAME=\"en\",URI=\"en.m3u8\"\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"en\"\n" + two
	if got := bestVariant([]byte(subs), base); got != "https://cdn.example/hi/index.m3u8" {
		t.Errorf("with subtitles: %q", got)
	}
	if got := bestVariant([]byte("#EXTM3U\n#EXTINF:4,\ns1.ts\n"), base); got != "" {
		t.Errorf("a media playlist: %q", got)
	}
}

// A stream as one site serves it: playlists named .txt, segments named
// .woff2, 5.1 AAC sound that no playlist mentions.
func TestConvertHLS(t *testing.T) {
	argsFile := standIn(t, growing)
	var mu sync.Mutex
	hits := map[string]int{}
	asked := func(path string) int {
		mu.Lock()
		defer mu.Unlock()
		return hits[path]
	}
	mux := http.NewServeMux()
	serve := func(path, ct string, body []byte) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[path]++
			mu.Unlock()
			w.Header().Set("Content-Type", ct)
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
		})
	}
	media := func(seg string) []byte {
		return []byte("#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\n" + seg + "\n#EXTINF:10,\n/plain\n#EXTINF:10,\nlast.ts\n#EXT-X-ENDLIST\n")
	}
	serve("/master.txt", ctHLS, []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS=\"avc1.64001e,mp4a.40.2\"\nlow.txt\n"+
		"#EXT-X-STREAM-INF:BANDWIDTH=3000000,RESOLUTION=1280x720,CODECS=\"avc1.64001f,mp4a.40.2\"\nhigh.txt\n"))
	serve("/low.txt", ctHLS, media("seg-1.woff2"))
	serve("/high.txt", ctHLS, media("seg-1.woff2"))
	serve("/seg-1.woff2", "video/MP2T", tsSound(adts(6), false))
	serve("/stereo.m3u8", ctHLS, media("stereo-1.ts"))
	serve("/stereo-1.ts", "video/mp2t", tsSound(adts(2), false))
	serve("/live.m3u8", ctHLS, bytes.TrimSuffix(media("seg-1.woff2"), []byte("#EXT-X-ENDLIST\n")))
	site := httptest.NewServer(mux)
	defer site.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	h := newHost(func(any) {})
	defer h.shutdown()
	dev := netip.MustParseAddr("127.0.0.1")
	plan := func(path string) (*mediaPlan, *upstream, *url.URL, *mediaReq) {
		t.Helper()
		u, _ := url.Parse(site.URL + path)
		m := &mediaReq{URL: u.String()}
		up := newUpstream(loopbackPolicy(), u, m)
		p, err := h.plan(ctx, dev, up, u, m, false)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return p, up, u, m
	}
	if p, _, _, _ := plan("/stereo.m3u8"); p.stream.Channels != 2 || p.stream.Convert != "" {
		t.Fatalf("a stereo stream: %+v", p.stream)
	}
	// Nothing is read out of a live stream, which is not converted.
	if p, _, _, _ := plan("/live.m3u8"); !p.live || p.stream.Channels != 0 || p.stream.Convert != "" {
		t.Fatalf("a live stream: %+v", p.stream)
	}
	p, up, u, m := plan("/master.txt")
	if p.mode != "proxy" || p.stream.AudioCodec != "aac" || p.stream.Channels != 6 || p.stream.Convert != "audio" || p.stream.Height != 720 {
		t.Fatalf("plan = %s %+v", p.mode, p.stream)
	}
	before := asked("/seg-1.woff2")
	if again, _, _, _ := plan("/master.txt"); again.stream.Channels != 6 || asked("/seg-1.woff2") != before {
		t.Fatal("the first segment was read again for what is already known")
	}

	// What the TV gets for a segment with such a name: one it can go by.
	get := func(raw string) string {
		t.Helper()
		resp, err := http.Get(raw)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", raw, resp.StatusCode)
		}
		return string(b)
	}
	lines := func(list string) (uris []string) {
		for _, l := range strings.Split(list, "\n") {
			if strings.HasPrefix(l, "http://") {
				uris = append(uris, l)
			}
		}
		return uris
	}
	variants := lines(get(p.contentID))
	if len(variants) != 2 {
		t.Fatalf("variants: %q", variants)
	}
	segs := lines(get(variants[0]))
	if len(segs) != 3 || !strings.HasSuffix(segs[0], "/media.ts") || !strings.HasSuffix(segs[1], "/media") || !strings.HasSuffix(segs[2], "/media.ts") {
		t.Fatalf("segment names: %q", segs)
	}

	conv := h.withConversion(ctx, dev, up, u, m, p)
	if conv.conv == nil || conv.contentType != ctHLS || !conv.described().Converted {
		t.Fatalf("not converted: %s", conv.convErr)
	}
	// ffmpeg is told what it reads, and reads the better variant.
	args, _ := os.ReadFile(argsFile)
	for _, want := range []string{"-protocol_whitelist\nhttp,tcp,crypto\n", "-f\nhls\n", "-i\n" + conv.source + "\n", "-c:a\nac3\n"} {
		if !strings.Contains(string(args), want) {
			t.Fatalf("ffmpeg arguments lack %q:\n%s", want, args)
		}
	}
	if conv.source == p.contentID || !strings.Contains(conv.source, "/m/") {
		t.Fatalf("source = %s", conv.source)
	}
	before = asked("/high.txt")
	if list := get(conv.source); len(lines(list)) != 3 || asked("/high.txt") != before+1 {
		t.Fatalf("source is not the better variant: %q", list)
	}
}
