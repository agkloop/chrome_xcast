package main

import (
	"context"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The manifests the probe read are what the TV gets first: the site is not
// asked for them twice.
func TestSeededStart(t *testing.T) {
	var hits [5]atomic.Int32
	mux := http.NewServeMux()
	for i, c := range []struct{ path, ct, body string }{
		{"/master.m3u8", ctHLS, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow.m3u8\n"},
		{"/low.m3u8", ctHLS, "#EXTM3U\n#EXTINF:4,\nhttp://tracker.example/s1.ts\n#EXT-X-ENDLIST\n"},
		{"/live.m3u8", ctHLS, "#EXTM3U\n#EXTINF:4,\ns9.ts\n"},
		{"/vod.mpd", ctDASH, `<MPD type="static"><Period><BaseURL>http://tracker.example/v/</BaseURL></Period></MPD>`},
		{"/live.mpd", ctDASH, `<MPD type="dynamic"><Period/></MPD>`},
	} {
		mux.HandleFunc(c.path, func(w http.ResponseWriter, r *http.Request) {
			hits[i].Add(1)
			w.Header().Set("Content-Type", c.ct)
			io.WriteString(w, c.body)
		})
	}
	site := httptest.NewServer(mux)
	defer site.Close()
	dev := netip.MustParseAddr("127.0.0.1")
	p, err := startProxy(dev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx := context.Background()
	get := func(raw string) (int, string) {
		t.Helper()
		resp, err := http.Get(raw)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	start := func(path string) (*session, *url.URL, *mediaInfo) {
		t.Helper()
		u, _ := url.Parse(site.URL + path)
		up := newUpstream(loopbackPolicy(), u, &mediaReq{})
		info, err := up.inspect(ctx, u.String(), "", true, 0)
		if err != nil {
			t.Fatal(err)
		}
		s, _ := p.newSession(up, dev)
		s.private = true
		s.seed(info.seeds)
		return s, u, info
	}

	s, u, info := start("/master.m3u8")
	if len(info.seeds) != 2 || hits[0].Load() != 1 || hits[1].Load() != 1 {
		t.Fatalf("probe: %d manifests kept, hits %d %d", len(info.seeds), hits[0].Load(), hits[1].Load())
	}
	// Never for a file token: only a manifest token is certain to be rewritten.
	if code, _ := get(p.fileURL(s, u.String())); code != 200 || hits[0].Load() != 2 {
		t.Fatalf("file token for the master: %d, hits %d", code, hits[0].Load())
	}
	entry := p.entryURL(s, u, true)
	code, master := get(entry)
	if code != 200 || hits[0].Load() != 2 || !strings.Contains(master, p.base+"/"+s.id+"/m/") {
		t.Fatalf("master from the probe: %d %q hits %d", code, master, hits[0].Load())
	}
	variant := strings.Split(strings.TrimSpace(master), "\n")[2]
	code, media := get(variant)
	if code != 200 || hits[1].Load() != 1 || strings.Contains(media, "tracker.example") || !strings.Contains(media, p.base) {
		t.Fatalf("variant from the probe, rewritten: %d %q hits %d", code, media, hits[1].Load())
	}
	if s.pf.list["http://tracker.example/s1.ts"] == "" {
		t.Error("the variant's segments were not learnt for reading ahead")
	}
	// Once: after that the site is asked, as before.
	if code, again := get(entry); code != 200 || again != master || hits[0].Load() != 3 {
		t.Fatalf("second request for the master: %d hits %d", code, hits[0].Load())
	}

	// Not when the TV takes its time.
	s, u, _ = start("/master.m3u8")
	n := hits[0].Load()
	s.seedMu.Lock()
	for k, sd := range s.seeds {
		sd.at = time.Now().Add(-seedTTL - time.Second)
		s.seeds[k] = sd
	}
	s.seedMu.Unlock()
	if code, _ := get(p.entryURL(s, u, true)); code != 200 || hits[0].Load() != n+1 {
		t.Fatalf("stale copy served: %d hits %d (was %d)", code, hits[0].Load(), n)
	}

	// What has to be fresh is not kept.
	if _, _, info := start("/live.m3u8"); len(info.seeds) != 0 || !info.live {
		t.Errorf("a live media playlist was kept: %+v", info)
	}
	if _, _, info := start("/live.mpd"); len(info.seeds) != 0 || info.kind != "dash" {
		t.Errorf("a live DASH manifest was kept: %+v", info)
	}
	s, u, info = start("/vod.mpd")
	if len(info.seeds) != 1 || !info.seeds[0].dash {
		t.Fatalf("DASH manifest not kept: %+v", info)
	}
	if code, body := get(p.entryURL(s, u, true)); code != 200 || hits[3].Load() != 1 || strings.Contains(body, "tracker.example") || !strings.Contains(body, "<BaseURL>"+p.base) {
		t.Fatalf("DASH from the probe, rewritten: %d %q hits %d", code, body, hits[3].Load())
	}
	// The whole way: what a relayed cast is planned with answers the TV.
	h := newHost(func(any) {})
	defer h.shutdown()
	u, _ = url.Parse(site.URL + "/master.m3u8")
	m := &mediaReq{URL: u.String(), Mode: "proxy"}
	n = hits[0].Load()
	plan, err := h.plan(ctx, dev, newUpstream(loopbackPolicy(), u, m), u, m, true)
	if err != nil || plan.mode != "proxy" {
		t.Fatalf("plan: %+v, %v", plan, err)
	}
	if code, body := get(plan.contentID); code != 200 || !strings.Contains(body, "/m/") || hits[0].Load() != n+1 {
		t.Fatalf("planned cast: %d %q, the master was fetched %d times", code, body, hits[0].Load()-n)
	}

	// The probe that mimics the TV keeps nothing: only what was read with the
	// session's own credentials is handed out through it.
	u, _ = url.Parse(site.URL + "/master.m3u8")
	if info, err := newUpstream(loopbackPolicy(), u, &mediaReq{}).inspect(ctx, u.String(), "", false, 0); err != nil || len(info.seeds) != 0 {
		t.Errorf("credential-less probe kept %d manifests, %v", len(info.seeds), err)
	}
}

// New connections to a host resume its TLS session, and HTTP/2 connections
// are checked for being alive.
func TestUpstreamTransport(t *testing.T) {
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	defer site.Close()
	c := loopbackPolicy().client()
	tr := c.Transport.(*http.Transport)
	pool := x509.NewCertPool()
	pool.AddCert(site.Certificate())
	tr.TLSClientConfig.RootCAs = pool
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout <= 0 || tr.HTTP2.PingTimeout <= 0 || tr.HTTP2.SendPingTimeout+tr.HTTP2.PingTimeout >= tr.ResponseHeaderTimeout {
		t.Errorf("a dead HTTP/2 connection is not noticed before a request times out: %+v", tr.HTTP2)
	}
	resumed := func() bool {
		t.Helper()
		resp, err := c.Get(site.URL)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body) // the session ticket comes after the handshake
		resp.Body.Close()
		c.CloseIdleConnections()
		return resp.TLS.DidResume
	}
	if resumed() {
		t.Fatal("first connection cannot have resumed")
	}
	if !resumed() {
		t.Error("second connection did a full handshake")
	}
}
