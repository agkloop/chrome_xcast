package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// What a player reads as a manifest reaches the TV rewritten or not at all,
// whatever the site does to have it passed along as it is.
func TestManifestNeverRelayedRaw(t *testing.T) {
	const tracker = "tracker.example"
	const leak = "#EXTM3U\n#EXTINF:4,\nhttp://" + tracker + "/pixel.ts\n#EXT-X-ENDLIST\n"
	var mu sync.Mutex
	ranges := map[string][]string{} // path -> Range header of each request
	hits := func(path string) []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), ranges[path]...)
	}
	mux := http.NewServeMux()
	serve := func(path, ct string, status int, body string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			ranges[path] = append(ranges[path], r.Header.Get("Range"))
			mu.Unlock()
			w.Header().Set("Content-Type", ct)
			if status != 0 {
				w.WriteHeader(status)
				io.WriteString(w, body)
				return
			}
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(body)) // honours Range
		})
	}
	serve("/master.m3u8", ctHLS, 0, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\na.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2\nb.m3u8\n"+
		"#EXT-X-STREAM-INF:BANDWIDTH=3\nc\n#EXT-X-STREAM-INF:BANDWIDTH=4\nd.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=5\ne\n")
	// A media playlist that lists another variant as one of its segments, to
	// have it read ahead and kept as the site sent it.
	serve("/a.m3u8", ctHLS, 0, "#EXTM3U\n#EXTINF:4,\ns1.ts\n#EXTINF:4,\nb.m3u8\n#EXTINF:4,\nhttp://"+tracker+"/pixel.ts\n#EXT-X-ENDLIST\n")
	serve("/s1.ts", "video/mp2t", 0, "SEGMENT")
	serve("/b.m3u8", "video/mp2t", 0, leak)
	serve("/c", "video/mp2t", 0, strings.Repeat("\n", 600)+leak)      // nothing to sniff in the first 512 bytes
	serve("/d.m3u8", ctHLS, http.StatusNonAuthoritativeInfo, leak)    // 203: "not the original"
	serve("/e", "video/mp2t", 0, "neither a playlist nor a manifest") // a manifest token that is not one
	serve("/dash", "video/mp4", 0, "<!--"+strings.Repeat("x", 600)+"--><MPD><BaseURL>http://"+tracker+"/v/</BaseURL><Period/></MPD>")
	serve("/clip.mp4", "video/mp4", 0, "0123456789")
	site := httptest.NewServer(mux)
	defer site.Close()

	dev := netip.MustParseAddr("127.0.0.1")
	p, err := startProxy(dev)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	at := func(path string) *url.URL { u, _ := url.Parse(site.URL + path); return u }
	s, _ := p.newSession(newUpstream(loopbackPolicy(), at("/master.m3u8"), &mediaReq{}), dev)
	s.private = true
	get := func(raw, rng string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, raw, nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	uris := func(playlist string) (out []string) {
		for _, l := range strings.Split(playlist, "\n") {
			if l != "" && !strings.HasPrefix(l, "#") {
				out = append(out, l)
			}
		}
		return out
	}
	safe := func(what string, code int, body string) {
		t.Helper()
		if code != http.StatusOK || strings.Contains(body, tracker) || !strings.Contains(body, p.base) {
			t.Errorf("%s: %d %q", what, code, body)
		}
	}
	refused := func(what string, code int, body string) {
		t.Helper()
		if code != http.StatusBadGateway || strings.Contains(body, tracker) {
			t.Errorf("%s: %d %q, want a refusal", what, code, body)
		}
	}

	code, master := get(p.entryURL(s, at("/master.m3u8"), true), "")
	v := uris(master)
	if code != 200 || len(v) != 5 {
		t.Fatalf("master: %d %q", code, master)
	}
	for _, variant := range v {
		if !strings.HasPrefix(variant, p.base+"/"+s.id+"/m/") {
			t.Fatalf("a variant is not a manifest token: %q", variant)
		}
	}

	// A Range the TV sends for a playlist never reaches the site, which could
	// answer with a part (206) that nothing rewrites.
	code, a := get(v[0], "bytes=0-")
	safe("variant asked for with Range", code, a)
	if got := hits("/a.m3u8"); len(got) != 1 || got[0] != "" {
		t.Errorf("Range forwarded for a playlist: %q", got)
	}
	segs := uris(a)
	if len(segs) != 3 || !strings.HasPrefix(segs[0], p.base+"/"+s.id+"/u/") {
		t.Fatalf("segments: %q", a)
	}
	// The same playlist behind a single-file token, as a segment of some other
	// playlist would get one: a part of it is refused.
	code, body := get(p.fileURL(s, site.URL+"/a.m3u8"), "bytes=0-")
	refused("part of a playlist", code, body)

	// Reading ahead does not keep a playlist, and a manifest token is never
	// answered from what was read ahead.
	if code, body := get(segs[0], ""); code != 200 || body != "SEGMENT" {
		t.Fatalf("segment: %d %q", code, body)
	}
	waitFor(t, "the read-ahead of b.m3u8", func() bool { return len(hits("/b.m3u8")) == 1 })
	waitFor(t, "the read-ahead to finish", func() bool {
		s.pf.mu.Lock()
		defer s.pf.mu.Unlock()
		return s.pf.inflight == 0
	})
	s.pf.mu.Lock()
	if it := s.pf.items[site.URL+"/b.m3u8"]; it != nil && it.ok {
		t.Error("a playlist was kept by the read-ahead as the site sent it")
	}
	s.pf.mu.Unlock()
	code, body = get(v[1], "")
	safe("variant that was also listed as a segment", code, body)
	code, body = get(segs[1], "")
	safe("playlist asked for as a segment", code, body)

	code, body = get(v[2], "")
	safe("playlist hidden behind 600 line breaks and a video type", code, body)
	code, body = get(v[3], "")
	refused("playlist answered with 203", code, body)
	code, body = get(v[4], "")
	refused("manifest token for something else", code, body)

	code, body = get(p.entryURL(s, at("/dash"), true), "")
	safe("DASH manifest with nothing to sniff", code, body)

	// A file is still a file: ranges pass.
	if code, body := get(p.entryURL(s, at("/clip.mp4"), false), "bytes=2-4"); code != http.StatusPartialContent || body != "234" {
		t.Errorf("range of a file: %d %q", code, body)
	}
}

func TestNetRef(t *testing.T) {
	for ref, want := range map[string]bool{
		"https://a.example/x": true, "HTTP://a.example/x": true, "https:a.example": true, "//a.example/x": true,
		`\\a.example\x`: true, `/\a.example/x`: true, "///a.example/x": true, "ht\ttps://a.example": true,
		" \n//a.example": true, "/\t/a.example": true, "\x01https://a.example/": true,
		"seg.ts": false, "/v/seg.ts": false, "../seg.ts": false, "100%.ts": false, "": false,
		"data:text/plain;base64,AAA//BBB": false, "skd://key": false, "a/b//c": false, "2020-01-01T00:00:00Z": false,
	} {
		if got := netRef(ref); got != want {
			t.Errorf("netRef(%q) = %v, want %v", ref, got, want)
		}
	}
}

// Private relay: a playlist is refused rather than left with an address that
// the TV could follow to the site.
func TestRewriteHLSStrict(t *testing.T) {
	const tracker = "tracker.example"
	base, _ := url.Parse("https://cdn.example/v/index.m3u8")
	n := 0
	file := func(*url.URL) string { n++; return "http://relay/u/" + string(rune('a'+n%26)) }
	list := func(*url.URL) string { n++; return "http://relay/m/" + string(rune('a'+n%26)) }
	for _, c := range []struct {
		name, in       string
		strict, refuse bool
		leaks          bool // the address is still there (allowed outside Private relay)
	}{
		{"unparsable absolute", "#EXTM3U\nhttps://" + tracker + "/%zz\n", true, true, false},
		{"unparsable absolute, auto", "#EXTM3U\nhttps://" + tracker + "/%zz\n", false, false, true},
		{"unparsable relative", "#EXTM3U\n100%.ts\n", true, false, false},
		{"tab in the scheme", "#EXTM3U\n#EXT-X-MAP:URI=\"ht\ttps://" + tracker + "/i.mp4\"\n", true, true, false},
		{"unquoted URI", "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=https://" + tracker + "/k,IV=0x1\n", true, false, false},
		{"unquoted URI, auto", "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=https://" + tracker + "/k\n", false, false, false},
		{"quote never closed", "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"https://" + tracker + "/k\n", true, true, false},
		{"address in another attribute", "#EXTM3U\n#EXT-X-DATERANGE:ID=\"a\",X-ASSET-LIST=\"https://" + tracker + "/l\"\n", true, false, false},
		{"address in another attribute, auto", "#EXTM3U\n#EXT-X-DATERANGE:ID=\"a\",X-ASSET-LIST=\"https://" + tracker + "/l\"\n", false, false, true},
		{"another attribute, quote never closed", "#EXTM3U\n#EXT-X-DATERANGE:ID=\"a\",X-ASSET-LIST=\"//" + tracker + "/l\n", true, true, false},
		{"backslashes", "#EXTM3U\n\\\\" + tracker + "\\x.ts\n", true, false, false},
		{"scheme-relative", "#EXTM3U\n  //" + tracker + "/x.ts\n", true, false, false},
	} {
		out, _ := rewriteHLS([]byte(c.in), base, c.strict, file, list)
		switch {
		case c.refuse != (out == nil):
			t.Errorf("%s: refused = %v, want %v\n%s", c.name, out == nil, c.refuse, out)
		case out != nil && strings.Contains(string(out), tracker) != c.leaks:
			t.Errorf("%s: address still there = %v, want %v\n%s", c.name, !c.leaks, c.leaks, out)
		}
	}
	// What is not an address stays, also with strict.
	keep := "#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"data:text/plain;base64,AAA//BBB\",KEYFORMAT=\"x\"\n#EXT-X-SESSION-KEY:URI=\"skd://k\"\n#EXTINF:4,a \"title\n"
	if out, _ := rewriteHLS([]byte(keep), base, true, file, list); string(out) != keep {
		t.Errorf("changed or refused:\n%q", out)
	}

	// In a master playlist, what the player reads as a playlist again gets a
	// manifest token; keys and segments get a file token.
	master := "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"en\",URI=\"audio.m3u8\"\n#EXT-X-SESSION-KEY:METHOD=AES-128,URI=\"key.bin\"\n" +
		"#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=1,URI=\"iframes.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=1,AUDIO=\"a\"\nvideo.m3u8\n"
	out, segments := rewriteHLS([]byte(master), base, true, file, list)
	lines := strings.Split(string(out), "\n")
	if len(lines) != 7 || segments != nil {
		t.Fatalf("master: %q %q", out, segments)
	}
	for i, kind := range map[int]string{1: "/m/", 2: "/u/", 3: "/m/", 5: "/m/"} {
		if !strings.Contains(lines[i], "http://relay"+kind) {
			t.Errorf("master line %d: want a %s token: %q", i, kind, lines[i])
		}
	}
	out, segments = rewriteHLS([]byte("#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4,\ns1.ts\n\r\n  \n#EXTINF:4,\ns2.ts"), base, true, file, list)
	if strings.Contains(string(out), "/m/") || strings.Count(string(out), "/u/") != 3 || len(segments) != 2 || segments[1] != "https://cdn.example/v/s2.ts" {
		t.Errorf("media playlist: %q %q", out, segments)
	}

	// A playlist of nothing but line breaks costs what it weighs (it used to
	// cost sixteen times that, as a slice of lines).
	blank := bytes.Repeat([]byte("\n"), 1<<20)
	if avg := testing.AllocsPerRun(3, func() { rewriteHLS(blank, base, true, file, list) }); avg > 10 {
		t.Errorf("%v allocations for a playlist of empty lines", avg)
	}
	if out, _ := rewriteHLS(blank, base, true, file, list); !bytes.Equal(out, blank) {
		t.Error("empty lines changed")
	}
}

func TestRewriteMPDStrict(t *testing.T) {
	const tracker = "tracker.example"
	base, _ := url.Parse("https://cdn.example/v/manifest.mpd")
	file := func(*url.URL) string { return "http://relay/u/t" }
	dir := func(*url.URL) (string, bool) { return "http://relay/p/t/", true }
	tmpl := func(attrs string) string {
		return `<MPD><Period><AdaptationSet><SegmentTemplate ` + attrs + `/><Representation id="v1"/></AdaptationSet></Period></MPD>`
	}
	for _, c := range []struct {
		name, in                  string
		strictRefuses, autoRefuse bool
		strictLeaks               bool
	}{
		{"backslash BaseURL", `<MPD><Period><BaseURL>\\` + tracker + `\v\</BaseURL></Period></MPD>`, true, false, false},
		{"three slashes", `<MPD><Period><BaseURL>///` + tracker + `/v/</BaseURL></Period></MPD>`, true, false, false},
		{"backslash template", tmpl(`media="\\` + tracker + `\$Number$.m4s"`), true, false, false},
		{"unparsable template", tmpl(`media="https://` + tracker + `/%zz/$Number$.m4s"`), true, false, false},
		{"scheme then placeholder", tmpl(`media="https:$RepresentationID$/$Number$.m4s"`), true, false, false},
		{"unparsable but relative", tmpl(`media="100%/$Number$.m4s"`), false, false, false},
		{"host in a Representation id", `<MPD><Period><AdaptationSet><SegmentTemplate media="$RepresentationID$/$Number$.m4s"/><Representation id="//` + tracker + `"/></AdaptationSet></Period></MPD>`, true, false, false},
		{"relative remote element", `<MPD xmlns:xlink="http://www.w3.org/1999/xlink"><Period xlink:href="ads.xml"/></MPD>`, true, false, false},
		{"remote element that resolves to nothing", `<MPD xmlns:xlink="http://www.w3.org/1999/xlink"><Period xlink:href="urn:mpeg:dash:resolve-to-zero:2013"/></MPD>`, false, false, false},
		{"licence server", `<MPD xmlns:dashif="https://dashif.org/"><Period><AdaptationSet><ContentProtection><dashif:Laurl>https://` + tracker + `/licence</dashif:Laurl></ContentProtection></AdaptationSet></Period></MPD>`, false, false, false},
		{"licence server, PlayReady", `<MPD xmlns:ms="urn:microsoft"><Period><AdaptationSet><ContentProtection><ms:laurl licenseUrl="https://` + tracker + `/licence"/></ContentProtection></AdaptationSet></Period></MPD>`, false, false, false},
		{"a clock that is a time, not an address", `<MPD><Period/><UTCTiming schemeIdUri="urn:mpeg:dash:utc:direct:2014" value="2020-01-01T00:00:00Z"/></MPD>`, false, false, false},
		{"not an MPD", `<html><body><a href="https://` + tracker + `/">x</a></body></html>`, true, true, false},
	} {
		strict := rewriteMPD([]byte(c.in), base, true, file, dir)
		auto := rewriteMPD([]byte(c.in), base, false, file, dir)
		if (strict == nil) != c.strictRefuses || (auto == nil) != c.autoRefuse {
			t.Errorf("%s: refused: Private relay %v (want %v), otherwise %v (want %v)\n%s", c.name, strict == nil, c.strictRefuses, auto == nil, c.autoRefuse, strict)
		}
		if strict != nil && strings.Contains(string(strict), tracker) != c.strictLeaks {
			t.Errorf("%s: Private relay leaves the address in:\n%s", c.name, strict)
		}
	}
}

// The index of segment order is bounded by what it holds, also for a site
// that serves thousands of playlists of one long-named segment each.
func TestPrefetchIndexBounded(t *testing.T) {
	pf := newPrefetcher()
	long := strings.Repeat("x", 2000)
	for i := 0; i < 3*pfMaxKnown/2000; i++ {
		seg := "https://cdn.example/" + long + "/" + itoa(i)
		pf.learn("list-"+itoa(i), []string{seg})
		if pf.known > pfMaxKnown || len(pf.list) > pfMaxNext {
			t.Fatalf("after %d playlists: %d bytes of addresses in %d entries", i+1, pf.known, len(pf.list))
		}
		// Full means starting over, not turning the newest playlist away:
		// that is the one the TV is about to ask from.
		if pf.list[seg] == "" {
			t.Fatalf("playlist %d was not learnt", i+1)
		}
	}
	// One playlist that is too much by itself is learnt as far as it fits.
	var big []string
	for i := 0; i < 2*pfMaxKnown/2000; i++ {
		big = append(big, "https://cdn.example/"+long+"/big/"+itoa(i))
	}
	pf.learn("big", big)
	if pf.known > pfMaxKnown || pf.list[big[0]] != "big" || pf.next[big[0]] != big[1] {
		t.Fatalf("one large playlist: %d bytes of addresses, first segment known: %v", pf.known, pf.list[big[0]] != "")
	}
	sum := 0
	for seg := range pf.list {
		sum += len(seg)
	}
	if sum != pf.known || sum == 0 {
		t.Fatalf("index holds %d bytes of addresses, counted %d", sum, pf.known)
	}
	// An address too long to be worth remembering is skipped; its neighbours are not.
	pf = newPrefetcher()
	huge := "https://cdn.example/" + strings.Repeat("z", pfMaxURL)
	pf.learn("l", []string{"a", "b", huge, "c", "d"})
	if _, ok := pf.list[huge]; ok || pf.next["b"] != "" || pf.next["a"] != "b" || pf.next["c"] != "d" || pf.known != 4 {
		t.Fatalf("list %v next %v known %d", pf.list, pf.next, pf.known)
	}
	// Learning a playlist again (a live one, every few seconds) counts nothing twice.
	pf.learn("l", []string{"a", "b", huge, "c", "d"})
	if pf.known != 4 {
		t.Fatalf("known = %d after learning the same playlist twice", pf.known)
	}
}

func itoa(i int) string {
	b := []byte{}
	for ; i > 0 || len(b) == 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

func TestPutChunk(t *testing.T) {
	bp := chunkPool.Get().(*[]byte)
	*bp = (*bp)[:10] // as an interrupted response leaves one
	putChunk(bp)
	if len(*bp) != aheadChunk {
		t.Fatalf("a chunk went back to the pool %d bytes long", len(*bp))
	}
}

// With IPv6, this computer and the devices around it can have public
// addresses. They are local all the same.
func TestNearbyAddresses(t *testing.T) {
	old := ifaceAddrs
	defer func() { ifaceAddrs = old; here.forget() }()
	ifaceAddrs = func() ([]net.Addr, error) {
		var out []net.Addr
		for _, c := range []string{"127.0.0.1/8", "192.168.1.5/24", "203.0.114.5/24", "2a01:4f8:1:2::5/64", "fe80::1/64", "2a01:4f9::1/16"} {
			ip, n, err := net.ParseCIDR(c)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, &net.IPNet{IP: ip, Mask: n.Mask})
		}
		return out, nil
	}
	here.forget()
	p := &policy{allowed: map[netip.Addr]bool{}}
	for ip, want := range map[string]bool{
		"2a01:4f8:1:2::5":  false, // this computer
		"2a01:4f8:1:2::99": false, // its neighbour on the same network
		"2a01:4f8:1:3::1":  true,  // the network next door is the internet
		"203.0.114.5":      false, // this computer, with a public IPv4 address
		"203.0.114.9":      true,
		"2a01:4f9::2":      true, // a tunnel's /16 is not a home network
		"2a01:4fa::2":      true,
		"8.8.8.8":          true,
		"192.168.1.5":      false,
	} {
		if got := p.permit(netip.MustParseAddr(ip)); got != want {
			t.Errorf("permit(%s) = %v, want %v", ip, got, want)
		}
	}
	// Like any local stream: flagged, and allowed once the user says so.
	ctx := t.Context()
	nas := netip.MustParseAddr("2a01:4f8:1:2::99")
	if p := newPolicy(ctx, nas.String(), false); !p.local || p.permit(nas) {
		t.Error("a stream on this network must be flagged and blocked until the user confirms")
	}
	if p := newPolicy(ctx, nas.String(), true); !p.permit(nas) || p.permit(netip.MustParseAddr("2a01:4f8:1:2::5")) {
		t.Error("confirmed: exactly that address must be allowed")
	}
	if p := newPolicy(ctx, "127.0.0.1", true); p.local || p.permit(netip.MustParseAddr("127.0.0.1")) {
		t.Error("loopback is this computer too, and never allowed")
	}
}

func TestStateLine(t *testing.T) {
	for _, s := range []string{"", "IDLE", "\x1b[2J\x1b]0;owned\x07", "playing", "PLAYING\n"} {
		if got := stateLine(s, 5, 10); got != "" {
			t.Errorf("stateLine(%q) = %q, want nothing printed", s, got)
		}
	}
	if got := stateLine("PLAYING", 65, 3723); got != "Playing  1:05 / 1:02:03" {
		t.Errorf("stateLine = %q", got)
	}
	if got := stateLine("BUFFERING", 5, 0); got != "Buffering  0:05" {
		t.Errorf("stateLine = %q", got)
	}
}
