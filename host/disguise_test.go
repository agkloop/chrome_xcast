package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// tsBytes is n transport-stream packets: 188 bytes each, beginning 0x47.
func tsBytes(n int) []byte {
	b := bytes.Repeat([]byte{0xff}, n*188)
	for i := 0; i < n; i++ {
		copy(b[i*188:], []byte{0x47, 0x41, 0x00, 0x10 | byte(i&15)})
	}
	return b
}

func TestSniffMedia(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01")
	for name, c := range map[string]struct {
		body []byte
		want string
	}{
		"transport stream":        {tsBytes(5), "video/mp2t"},
		"behind a picture's head": {append(append([]byte{}, png...), tsBytes(5)...), "video/mp2t"},
		"fragment":                {[]byte("\x00\x00\x00\x18stypmsdh\x00\x00\x00\x00msdhmsix"), "video/mp4"},
		"file":                    {[]byte("\x00\x00\x00\x20ftypisom\x00\x00\x02\x00isomiso2"), "video/mp4"},
		"two packets only":        {tsBytes(2), ""},
		"a page":                  {[]byte("<!doctype html><html><body>" + string(tsBytes(5))), ""},
		"a text full of G":        {bytes.Repeat([]byte("G"), 1000), ""},
		"a picture":               {append(append([]byte{}, png...), bytes.Repeat([]byte{0}, 900)...), ""},
		"packets too far in":      {append(bytes.Repeat([]byte{0}, 400), tsBytes(4)...), ""},
		"nothing":                 {nil, ""},
	} {
		if got := sniffMedia(c.body[:min(len(c.body), sniffLen)]); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// A site that names its playlists .txt and its segments as pages, pictures
// and text, each with the Content-Type of that name.
func TestDisguisedSegments(t *testing.T) {
	seg := tsBytes(40)
	mux := http.NewServeMux()
	serve := func(path, ct string, body []byte) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Access-Control-Allow-Origin", "*")
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
		})
	}
	serve("/master.txt", "text/plain", []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nindex.txt\n"))
	serve("/index.txt", "text/plain", []byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\ns1.html\n#EXTINF:4,\ns2.txt\n#EXTINF:4,\ns3.png\n"+
		"#EXTINF:4,\npage.html\n#EXTINF:4,\ns5.ts\n#EXT-X-ENDLIST\n"))
	serve("/s1.html", "text/html", seg)
	serve("/s2.txt", "text/plain", seg)
	serve("/s3.png", "image/png", append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), seg...))
	serve("/page.html", "text/html", []byte("<!doctype html><html><body>account</body></html>"))
	serve("/s5.ts", "video/mp2t", seg)
	serve("/plain.m3u8", ctHLS, []byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\ns5.ts\n#EXT-X-ENDLIST\n"))
	site := httptest.NewServer(mux)
	defer site.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// The TV's own player would give up on it: not cast directly, although
	// the site would let the TV read it.
	h := newHost(func(any) {})
	defer h.shutdown()
	dev := netip.MustParseAddr("127.0.0.1")
	plan := func(path, mode string) *mediaPlan {
		t.Helper()
		u, _ := url.Parse(site.URL + path)
		m := &mediaReq{URL: u.String(), Mode: mode}
		p, err := h.route(ctx, dev, newUpstream(loopbackPolicy(), u, m), u, m, false)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return p
	}
	if p := plan("/plain.m3u8", ""); p.mode != "direct" {
		t.Fatalf("an ordinary stream: %s", p.mode)
	}
	if p := plan("/master.txt", "direct"); p.mode != "direct" {
		t.Fatalf("Direct asked for: %s", p.mode)
	}
	p := plan("/master.txt", "")
	if p.mode != "proxy" || p.kind != "hls" {
		t.Fatalf("a disguised stream: %s %s", p.mode, p.kind)
	}

	ask := func(method, raw string) (int, string, []byte) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, raw, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Content-Type"), b
	}
	uris := func(raw string) []string {
		t.Helper()
		code, ct, b := ask(http.MethodGet, raw)
		if code != 200 || !strings.Contains(ct, "mpegurl") {
			t.Fatalf("playlist: %d %s", code, ct)
		}
		return regexp.MustCompile(`(?m)^http://\S+$`).FindAllString(string(b), -1)
	}
	p.sess.m = newCastMetrics("proxy")
	variants := uris(p.contentID)
	if len(variants) != 1 {
		t.Fatalf("variants: %q", variants)
	}
	segs := uris(variants[0])
	if len(segs) != 5 {
		t.Fatalf("segments: %q", segs)
	}
	// Asked before it is read, as a player does that has no name to go by.
	for i, want := range []string{"video/mp2t", "video/mp2t", "video/mp2t", "", "video/mp2t"} {
		code, ct, _ := ask(http.MethodHead, segs[i])
		if want == "" {
			if code != http.StatusBadGateway {
				t.Errorf("HEAD of a page: %d %s", code, ct)
			}
			continue
		}
		if code != 200 || ct != want {
			t.Errorf("HEAD segment %d: %d %q", i+1, code, ct)
		}
	}
	// Read: the first from the site, the next ones out of the read-ahead store.
	for i, want := range []string{"video/mp2t", "video/mp2t", "video/mp2t", "", "video/mp2t"} {
		code, ct, b := ask(http.MethodGet, segs[i])
		if want == "" {
			if code != http.StatusBadGateway || bytes.Contains(b, []byte("account")) {
				t.Errorf("a page was relayed: %d %s %q", code, ct, b)
			}
			continue
		}
		if code != 200 || ct != want || !bytes.HasSuffix(b, seg) {
			t.Errorf("segment %d: %d %q, %d bytes", i+1, code, ct, len(b))
		}
		if i == 0 {
			waitFor(t, "read-ahead", func() bool {
				p.sess.pf.mu.Lock()
				defer p.sess.pf.mu.Unlock()
				done := 0
				for _, it := range p.sess.pf.items {
					if it.done {
						done++
					}
				}
				return done == 4
			})
		}
	}
	if p.sess.m.prefetchHits.Load() == 0 {
		t.Error("nothing came out of the read-ahead store")
	}
}
