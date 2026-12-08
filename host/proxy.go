package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/xml"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Security model of the LAN proxy:
//   - listens only on the interface that routes to the TV, random port
//   - accepts TCP only from the TV's IP (dropped before any HTTP parsing)
//   - every upstream URL travels as an AES-256-GCM token under a per-session
//     random key: the proxy fetches only what the helper itself handed out
//     (no open proxy), and nobody sniffing the LAN can read which site, video
//     or access token is behind a request
//   - upstream dials are policy-checked (no pivot into your LAN)
//   - GET/HEAD only, nothing is logged but hostnames
//   - only media comes back: pages and data (HTML, JSON, scripts, plain XML)
//     and the bodies of upstream errors are never handed out, so a grant that
//     covers more than the video cannot be used to read the site
//   - what the player reads as a manifest (an HLS playlist, a DASH manifest)
//     is handed out rewritten, every address in it a token, or not at all
//   - a file from this computer is served only by the command line (xcast
//     <file>), never for the extension: one file per session, the one the user
//     named, under a token like any other
//   - a session dies when its cast ends, when the TV connection is lost for
//     good, or after sessionIdle without a request (a paused TV asks for
//     nothing, so this has to outlast a long pause)
const (
	maxManifestURIs = 20000    // URIs rewritten per playlist
	maxRewritten    = 32 << 20 // bytes of rewritten manifest
	maxConns        = 32       // simultaneous connections from the TV
	sessionIdle     = 12 * time.Hour
	maxSessions     = 4
	upstreamIdle    = 20 * time.Second // stalled upstream body read
)

var b64 = base64.RawURLEncoding

type proxy struct {
	srv   *http.Server
	base  string
	local netip.Addr

	mu       sync.RWMutex
	sessions map[string]*session

	stopJanitor chan struct{}
	closeOnce   sync.Once
}

type session struct {
	id       string
	aead     cipher.AEAD
	nonceKey []byte
	up       *upstream
	device   netip.Addr
	lastUse  atomic.Int64
	pf       *prefetcher
	m        *castMetrics // nil-safe; set by the host once the cast is planned
	private  bool         // Private relay: a manifest that would send the TV to the site itself is refused
	file     string       // command line only: the one local file this session serves, instead of an upstream
	fileType string
	ctx      context.Context // cancelled at revocation: stops background fetches
	cancel   context.CancelFunc

	// Sound conversion (convert.go). local is this computer's own address on
	// the TV's network: ffmpeg, started by this helper, reads the source from
	// there through the session's single-URL (or local file) tokens, and gets
	// nothing else. conv is what the TV plays instead.
	local  netip.Addr
	convMu sync.Mutex
	conv   *converter

	seedMu sync.Mutex
	seeds  map[string]seed // manifests the probe read, each handed out once
}

func (s *session) seed(list []seed) {
	s.seedMu.Lock()
	defer s.seedMu.Unlock()
	s.seeds = make(map[string]seed, len(list))
	for _, sd := range list {
		s.seeds[sd.url] = sd
	}
}

// takeSeed hands out a manifest the probe read: once, and only while fresh.
func (s *session) takeSeed(target string) *seed {
	s.seedMu.Lock()
	defer s.seedMu.Unlock()
	sd, ok := s.seeds[target]
	if !ok {
		return nil
	}
	delete(s.seeds, target)
	if time.Since(sd.at) > seedTTL {
		return nil
	}
	return &sd
}

// converter returns what is converting this session's stream right now.
func (s *session) converter() *converter {
	s.convMu.Lock()
	defer s.convMu.Unlock()
	return s.conv
}

// setConverter replaces it and stops the one before.
func (s *session) setConverter(c *converter) {
	s.convMu.Lock()
	old := s.conv
	s.conv = c
	s.convMu.Unlock()
	if old != nil && old != c {
		old.stop()
	}
}

func (s *session) close() {
	s.cancel()
	s.setConverter(nil)
	s.pf.clear()
	if s.up != nil {
		s.up.client.CloseIdleConnections()
	}
}

func (s *session) touch() { s.lastUse.Store(time.Now().UnixNano()) }

func localAddrFor(dev netip.Addr) (netip.Addr, error) {
	c, err := net.Dial("udp4", netip.AddrPortFrom(dev, 8009).String()) // routing lookup only, sends nothing
	if err != nil {
		return netip.Addr{}, err
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap(), nil
}

func startProxy(dev netip.Addr) (*proxy, error) {
	local, err := localAddrFor(dev)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp4", netip.AddrPortFrom(local, 0).String())
	if err != nil {
		return nil, err
	}
	p := &proxy{local: local, base: "http://" + ln.Addr().String(), sessions: map[string]*session{}}
	p.srv = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    8 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	go func() { _ = p.srv.Serve(&gateListener{Listener: ln, p: p}) }()
	p.stopJanitor = make(chan struct{})
	go p.janitor()
	return p, nil
}

func (p *proxy) janitor() {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-p.stopJanitor:
			return
		case <-t.C:
			p.mu.RLock()
			var stale []*session
			for _, s := range p.sessions {
				if time.Since(time.Unix(0, s.lastUse.Load())) > sessionIdle {
					stale = append(stale, s)
				}
			}
			p.mu.RUnlock()
			for _, s := range stale {
				p.drop(s)
			}
		}
	}
}

func (p *proxy) Close() {
	p.closeOnce.Do(func() {
		if p.stopJanitor != nil {
			close(p.stopJanitor)
		}
	})
	p.keepOnly(nil)
	_ = p.srv.Close()
}

// keepOnly revokes every session except keep (nil revokes all).
func (p *proxy) keepOnly(keep *session) {
	p.mu.Lock()
	var dead []*session
	for id, s := range p.sessions {
		if s != keep {
			delete(p.sessions, id)
			dead = append(dead, s)
		}
	}
	p.mu.Unlock()
	for _, s := range dead {
		s.close()
	}
}

func (p *proxy) drop(s *session) {
	p.mu.Lock()
	_, ok := p.sessions[s.id]
	delete(p.sessions, s.id)
	p.mu.Unlock()
	if ok {
		s.close()
	}
}

func (p *proxy) lookup(id string) *session {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.sessions[id]
}

func (p *proxy) serves(ip netip.Addr) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, s := range p.sessions {
		if s.device == ip || (s.local.IsValid() && s.local == ip) {
			return true
		}
	}
	return false
}

// gateListener drops connections from anyone but the TV (and, while a stream
// is being converted, this computer itself) before HTTP parsing.
type gateListener struct {
	net.Listener
	p    *proxy
	open atomic.Int32
}

// countedConn releases its slot exactly once.
type countedConn struct {
	net.Conn
	l    *gateListener
	once sync.Once
}

func (c *countedConn) Close() error {
	c.once.Do(func() { c.l.open.Add(-1) })
	return c.Conn.Close()
}

func (l *gateListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if a, ok := c.RemoteAddr().(*net.TCPAddr); ok {
			if l.p.serves(a.AddrPort().Addr().Unmap()) && l.open.Load() < maxConns {
				l.open.Add(1)
				return &countedConn{Conn: c, l: l}, nil
			}
		}
		c.Close()
	}
}

func (p *proxy) newSession(up *upstream, dev netip.Addr) (*session, error) {
	secret := make([]byte, 16+32+32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(secret[16:48])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	s := &session{id: b64.EncodeToString(secret[:16]), aead: aead, nonceKey: secret[48:], up: up, device: dev, pf: newPrefetcher()}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.touch()
	// The session that is playing right now stays valid until the new cast has
	// actually started (see host.castMedia); only a runaway count evicts.
	p.mu.Lock()
	var evict *session
	if len(p.sessions) >= maxSessions {
		for _, o := range p.sessions {
			if evict == nil || o.lastUse.Load() < evict.lastUse.Load() {
				evict = o
			}
		}
		delete(p.sessions, evict.id)
	}
	p.sessions[s.id] = s
	p.mu.Unlock()
	if evict != nil {
		evict.close()
	}
	return s, nil
}

// seal turns an upstream URL into an opaque, authenticated token. The nonce is
// derived from the plaintext (synthetic IV), so a URL always maps to the same
// token, which keeps live playlists stable across refreshes, while distinct
// URLs never share a nonce. kind is bound as associated data: a single-file
// grant cannot be replayed as a directory grant.
func (s *session) seal(kind byte, target string) string {
	m := hmac.New(sha256.New, s.nonceKey)
	m.Write([]byte{kind})
	m.Write([]byte(target))
	nonce := m.Sum(nil)[:s.aead.NonceSize()]
	return b64.EncodeToString(s.aead.Seal(nonce, nonce, []byte(target), []byte{kind}))
}

func (s *session) open(kind byte, token string) (string, bool) {
	raw, err := b64.DecodeString(token)
	if err != nil || len(raw) < s.aead.NonceSize() {
		return "", false
	}
	n := s.aead.NonceSize()
	pt, err := s.aead.Open(nil, raw[:n], raw[n:], []byte{kind})
	return string(pt), err == nil
}

// fileURL grants exactly one upstream URL.
func (p *proxy) fileURL(s *session, target string) string {
	return p.base + "/" + s.id + "/u/" + s.seal('u', target) + "/" + hintName(target)
}

// dirURL grants the directory u lives in, for the relative references of a
// DASH manifest. Nothing of the upstream URL stays readable: the base ends
// with the token. With the user's cookies in play a grant on the top
// directory, which is the whole site, is refused.
func (p *proxy) dirURL(s *session, u *url.URL) (string, bool) {
	esc := u.EscapedPath()
	if esc == "" {
		esc = "/"
	}
	dir := esc[:strings.LastIndexByte(esc, '/')+1]
	if dir == "/" && s.up != nil && s.up.cookie != "" && strings.EqualFold(u.Hostname(), s.up.cookieHost) {
		return "", false
	}
	return p.base + "/" + s.id + "/p/" + s.seal('p', u.Scheme+"://"+u.Host+dir) + "/", true
}

// listURL grants one upstream URL that the player will read as a manifest: an
// HLS playlist or a DASH manifest. The answer to such a token is rewritten or
// refused, whatever the site says it is (see forward).
func (p *proxy) listURL(s *session, target string) string {
	return p.base + "/" + s.id + "/m/" + s.seal('m', target) + "/" + hintName(target)
}

// entryURL is what the TV is told to play: always a single-URL token, DASH
// included (its relative references resolve through the base that rewriteMPD
// puts into the manifest). manifest says the TV is told this is HLS or DASH.
func (p *proxy) entryURL(s *session, u *url.URL, manifest bool) string {
	if manifest {
		return p.listURL(s, u.String())
	}
	return p.fileURL(s, u.String())
}

// localURL grants the session's one local file. Its name and folder stay
// unreadable on the LAN, like an upstream URL.
func (p *proxy) localURL(s *session) string {
	return p.base + "/" + s.id + "/f/" + s.seal('f', s.file) + "/" + hintName(s.file)
}

// allowFeed lets this computer itself read the session's source: ffmpeg does,
// while it converts the sound.
func (p *proxy) allowFeed(s *session) {
	p.mu.Lock()
	s.local = p.local
	p.mu.Unlock()
}

// convURL is what the TV plays while the sound is converted: the playlist in
// the converter's folder. Its segments are named next to it; the token stands
// for that one folder.
func (p *proxy) convURL(s *session, c *converter) string {
	return p.base + "/" + s.id + "/c/" + s.seal('c', c.name) + "/" + convPlaylist
}

func splitPath(r *http.Request) []string {
	return strings.SplitN(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/", 4)
}

func (s *session) resolve(r *http.Request) (string, bool) {
	parts := splitPath(r)
	if len(parts) != 4 || subtle.ConstantTimeCompare([]byte(parts[0]), []byte(s.id)) != 1 {
		return "", false
	}
	kind := parts[1]
	if kind != "u" && kind != "m" && kind != "p" && kind != "f" {
		return "", false
	}
	target, ok := s.open(kind[0], parts[2])
	if !ok {
		return "", false
	}
	if kind == "f" {
		return target, s.file != "" && target == s.file
	}
	if kind == "u" || kind == "m" {
		return target, true
	}
	rest := parts[3]
	if dec, err := url.PathUnescape(rest); err != nil || strings.Contains(dec, "..") {
		return "", false // never let a relative path climb out of the granted directory
	}
	if r.URL.RawQuery != "" {
		rest += "?" + r.URL.RawQuery
	}
	// Belt and braces: the final URL must still be on the granted scheme, host,
	// port and directory after normalisation.
	grant, err1 := url.Parse(target)
	full, err2 := url.Parse(target + rest)
	if err1 != nil || err2 != nil || full.Scheme != grant.Scheme || full.Host != grant.Host || full.User != nil ||
		!strings.HasPrefix(dirOf(full.Path), dirOf(grant.Path)) {
		return "", false
	}
	return target + rest, true
}

// dirOf returns the cleaned path with a trailing slash, for prefix checks.
func dirOf(p string) string {
	c := path.Clean("/" + p)
	if c != "/" {
		c += "/"
	}
	return c
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var s *session
	parts := splitPath(r)
	if len(parts) == 4 {
		s = p.lookup(parts[0])
	}
	ra, err := netip.ParseAddrPort(r.RemoteAddr)
	// The Host check defeats DNS rebinding from anything that browses on the TV.
	if s == nil || err != nil || "http://"+r.Host != p.base {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// The TV, or this helper's own converter, which may only read the source.
	from := ra.Addr().Unmap()
	tv := from == s.device
	p.mu.RLock()
	local := s.local
	p.mu.RUnlock()
	if feed := local.IsValid() && from == local && (parts[1] == "u" || parts[1] == "m" || parts[1] == "f"); !tv && !feed {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if time.Since(time.Unix(0, s.lastUse.Load())) > sessionIdle {
		p.drop(s)
		http.Error(w, "session expired", http.StatusGone)
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Accept-Ranges")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	switch r.Method {
	case http.MethodOptions:
		h.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Range, Content-Type")
		h.Set("Access-Control-Max-Age", "600")
		if r.Header.Get("Access-Control-Request-Private-Network") == "true" {
			h.Set("Access-Control-Allow-Private-Network", "true") // Private/Local Network Access preflight
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet, http.MethodHead:
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if parts[1] == "c" {
		c := s.converter()
		if name, ok := s.open('c', parts[2]); !ok || c == nil || name != c.name || !tv {
			http.NotFound(w, r)
			return
		}
		s.touch()
		c.serve(w, r, parts[3])
		return
	}
	target, ok := s.resolve(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.touch()
	if s.file != "" {
		if target == s.file {
			p.serveFile(w, r, s)
		} else {
			http.NotFound(w, r) // a file session has no upstream to fetch from
		}
		return
	}
	p.forward(w, r, s, target, parts[1] == "m")
}

// serveFile answers the TV from the session's local file, with Range support
// (the TV seeks with it). The type was decided from the name when the cast was
// planned; nothing is sniffed.
func (p *proxy) serveFile(w http.ResponseWriter, r *http.Request, s *session) {
	f, err := os.Open(s.file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	if s.m != nil {
		s.m.requests.Add(1)
	}
	w.Header().Set("Content-Type", s.fileType)
	http.ServeContent(w, r, "", st.ModTime(), f)
}

// forward answers the TV from upstream. manifest says the token is one the
// player reads as a playlist or manifest (listURL).
func (p *proxy) forward(w http.ResponseWriter, r *http.Request, s *session, target string, manifest bool) {
	hdr := http.Header{}
	for _, k := range [...]string{"Range", "If-Range", "Accept"} {
		// A manifest is always asked for whole: a part of one cannot be rewritten.
		if v := r.Header.Get(k); v != "" && (k == "Accept" || !manifest) {
			hdr.Set(k, v)
		}
	}
	// A manifest never comes out of the read-ahead store either, which holds
	// bytes as the site sent them.
	plain := r.Method == http.MethodGet && hdr.Get("Range") == "" && !manifest
	if manifest && r.Method == http.MethodGet {
		// What the probe read a moment ago, through the same rewriter.
		if sd := s.takeSeed(target); sd != nil {
			if s.m != nil {
				s.m.requests.Add(1)
			}
			serveRewritten(w, bytes.NewReader(sd.body), p.rewriter(s, target, sd.final, !sd.dash))
			return
		}
	}
	if plain {
		if it := s.pf.take(r.Context(), target); it != nil {
			s.pf.kick(s, target)
			copyHeaders(w.Header(), it.hdr)
			w.WriteHeader(http.StatusOK)
			if s.m != nil {
				s.m.requests.Add(1)
				s.m.segments.Add(1)
				s.m.prefetchHits.Add(1)
			}
			_, _ = countingWriter{w, s.m}.Write(it.body)
			return
		}
	}

	// Cancelled when the TV goes away or when the upstream body stalls.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var resp *http.Response
	var err error
	if s.m != nil {
		s.m.requests.Add(1)
	}
	for attempt := 0; ; attempt++ {
		asked := time.Now()
		resp, err = s.up.get(ctx, r.Method, target, hdr, true)
		if err == nil {
			s.m.noteTTFB(time.Since(asked))
		}
		if attempt == 1 && s.m != nil {
			s.m.retries.Add(1)
		}
		transient := err != nil || resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504
		if !transient || attempt == 1 || ctx.Err() != nil {
			break
		}
		if resp != nil {
			resp.Body.Close()
		}
		select { // one retry: nothing has been written to the TV yet
		case <-time.After(300 * time.Millisecond):
		case <-ctx.Done():
		}
	}
	if s.m != nil && (err != nil || resp.StatusCode >= 400) {
		s.m.errors.Add(1)
	}
	if err != nil {
		debugf("upstream: %v", err)
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	watched := &idleReader{r: resp.Body, t: time.AfterFunc(upstreamIdle, cancel), d: upstreamIdle}
	watched.t.Stop()
	defer watched.t.Stop()

	body := bufio.NewReaderSize(watched, 4096)
	if resp.StatusCode >= 400 {
		// The status is all the TV needs. An error page can carry as much of
		// the user's account as any other page.
		w.WriteHeader(resp.StatusCode)
		return
	}
	var head []byte
	if r.Method == http.MethodGet {
		head, _ = body.Peek(sniffLen)
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	final := resp.Request.URL
	hls, dash := sniffManifest(mt, head, final)
	if r.Method == http.MethodGet && (manifest || hls || dash) {
		// Rewritten, or not handed out: as the site sent it, a manifest would
		// send the TV to the addresses in it. Only a whole one can be rewritten,
		// so an answer that claims to be something else (203, a part) is refused
		// rather than passed along.
		if resp.StatusCode != http.StatusOK {
			if s.m != nil {
				s.m.errors.Add(1)
			}
			http.Error(w, "manifest not relayable", http.StatusBadGateway)
			return
		}
		// A manifest token whose answer says nothing: decided by the whole body.
		serveRewritten(w, body, func(b []byte) ([]byte, string) {
			return p.rewriter(s, target, final, hls || (!dash && startsHLS(b)))(b)
		})
		return
	}
	// What the bytes are, when the site calls them something else: see
	// sniffMedia. A player that asks before it reads (HEAD) gets the same
	// answer, from the start of the body.
	is := ""
	if !saysMedia(mt) && !manifest {
		is = sniffMedia(head)
		if is == "" && r.Method == http.MethodHead && resp.StatusCode == http.StatusOK {
			is = sniffMedia(s.up.start(ctx, target))
		}
	}
	if is == "" && isDocument(mt, head) {
		if s.m != nil {
			s.m.errors.Add(1)
		}
		http.Error(w, "not media", http.StatusBadGateway)
		return
	}

	copyHeaders(w.Header(), resp.Header)
	if is != "" {
		w.Header().Set("Content-Type", is)
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	if plain && resp.StatusCode == http.StatusOK {
		s.pf.kick(s, target)
		if s.m != nil {
			s.m.segments.Add(1)
		}
	}
	relayBody(countingWriter{w, s.m}, body, cancel)
}

var passHeaders = [...]string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "Etag", "Cache-Control", "Expires"}

func copyHeaders(dst, src http.Header) {
	for _, k := range passHeaders {
		if v := src.Get(k); v != "" {
			dst.Set(k, v)
		}
	}
}

// idleReader arms a watchdog only while blocked reading from upstream, so a
// paused TV (which simply stops draining the socket) is never cut off.
type idleReader struct {
	r io.Reader
	t *time.Timer
	d time.Duration
}

func (i *idleReader) Read(p []byte) (int, error) {
	i.t.Reset(i.d)
	n, err := i.r.Read(p)
	i.t.Stop()
	return n, err
}

// rewriter is how a manifest fetched from final for target is made safe to
// hand to the TV: as an HLS playlist, or else as a DASH manifest.
func (p *proxy) rewriter(s *session, target string, final *url.URL, hls bool) func([]byte) ([]byte, string) {
	file := func(u *url.URL) string { return p.fileURL(s, u.String()) }
	if hls {
		return func(b []byte) ([]byte, string) {
			out, segments := rewriteHLS(b, final, s.private, file, func(u *url.URL) string { return p.listURL(s, u.String()) })
			s.pf.learn(target, segments)
			return out, "application/vnd.apple.mpegurl"
		}
	}
	return func(b []byte) ([]byte, string) {
		return rewriteMPD(b, final, s.private, file, func(u *url.URL) (string, bool) { return p.dirURL(s, u) }), ctDASH
	}
}

// startsHLS reports a body that begins the way an HLS playlist has to.
func startsHLS(b []byte) bool {
	return bytes.HasPrefix(bytes.TrimLeft(b, "\ufeff \t\r\n\v\f"), []byte("#EXTM3U"))
}

// sniffManifest reports an answer that says, or looks like, an HLS playlist
// or a DASH manifest. head is the start of the body, final the URL it came from.
func sniffManifest(mt string, head []byte, final *url.URL) (hls, dash bool) {
	hls = strings.Contains(mt, "mpegurl") || startsHLS(head)
	dash = strings.Contains(mt, "dash+xml") || strings.HasSuffix(strings.ToLower(final.Path), ".mpd") || bytes.Contains(head, []byte("<MPD"))
	return hls, dash
}

func serveRewritten(w http.ResponseWriter, body io.Reader, fn func([]byte) (out []byte, contentType string)) {
	b, err := io.ReadAll(io.LimitReader(body, maxManifest+1))
	if err != nil || len(b) > maxManifest {
		http.Error(w, "manifest unreadable", http.StatusBadGateway)
		return
	}
	out, ct := fn(b)
	if out == nil {
		http.Error(w, "manifest not relayable", http.StatusBadGateway)
		return
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

// One attribute of an HLS tag: NAME="value" or NAME=value.
var hlsAttr = regexp.MustCompile(`([A-Za-z0-9_-]+)=("[^"]*"|[^",]*)`)

// eachLine calls fn with every line of b, without its line break and without
// copying: a manifest of nothing but line breaks costs no memory.
func eachLine(b []byte, fn func(line []byte) bool) {
	for pos := 0; pos <= len(b); {
		line := b[pos:]
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line = line[:i]
		}
		pos += len(line) + 1
		if !fn(line) {
			return
		}
	}
}

// refURL resolves a reference found in a manifest to the http(s) URL it means,
// or nil. bad reports a reference Go cannot parse, which says nothing about
// what a player makes of it (see netRef).
func refURL(base *url.URL, ref string) (u *url.URL, bad bool) {
	r, err := url.Parse(ref)
	if err != nil {
		return nil, true
	}
	u = base.ResolveReference(r)
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, false
	}
	u.Fragment = ""
	return u, false
}

// netRef reports a reference that a browser's URL parser, which the TV's
// player uses and which forgives more than Go's, can take to another host: it
// drops tabs and line breaks, reads "\" as "/", and needs no "//" after
// "https:". A reference like that which was not turned into a token would
// send the TV to the site itself.
func netRef(ref string) bool {
	ref = strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, ref)
	ref = strings.TrimLeftFunc(ref, func(r rune) bool { return r <= ' ' })
	slash := func(c byte) bool { return c == '/' || c == '\\' }
	if len(ref) >= 2 && slash(ref[0]) && slash(ref[1]) {
		return true
	}
	low := strings.ToLower(ref[:min(len(ref), 6)])
	return strings.HasPrefix(low, "http:") || strings.HasPrefix(low, "https:")
}

// rewriteHLS points every URI in a playlist (segments, variants, keys, init
// maps, renditions) back through the proxy: file grants one URL, list one that
// the player will read as a playlist again (the variants and renditions of a
// master playlist). Non-http URIs (data:, skd:) stay. For media playlists it
// also returns the upstream segment URLs in order.
//
// A URI that Go cannot parse stays as it is. With strict (Private relay) the
// playlist is refused instead (nil) when a player could still follow that URI
// to another host, and attributes that are not called URI but hold an address
// (X-ASSET-LIST) are rewritten too.
func rewriteHLS(src []byte, base *url.URL, strict bool, file, list func(*url.URL) string) (out []byte, segments []string) {
	master := bytes.Contains(src, []byte("#EXT-X-STREAM-INF"))
	var b bytes.Buffer
	b.Grow(len(src))
	// Each URI grows into a ~150-byte token: a playlist of millions of tiny
	// lines must not be able to exhaust memory.
	uris, size := 0, 0
	failed := false
	grant := func(u *url.URL, asList bool) string {
		t := ""
		if asList {
			t = list(u)
		} else {
			t = file(u)
		}
		uris++
		size += len(t)
		failed = failed || uris > maxManifestURIs || size > maxRewritten
		return t
	}
	tag := func(t string) string {
		lists := strings.HasPrefix(t, "#EXT-X-MEDIA:") || strings.HasPrefix(t, "#EXT-X-I-FRAME-STREAM-INF:")
		var o strings.Builder
		last := 0
		for _, m := range hlsAttr.FindAllStringSubmatchIndex(t, -1) {
			name, val := t[m[2]:m[3]], t[m[4]:m[5]]
			uri := strings.HasSuffix(name, "URI")
			switch {
			case strings.HasPrefix(val, `"`):
				val = val[1 : len(val)-1]
			case val == "" && m[1] < len(t) && t[m[1]] == '"':
				// A quote that is never closed. A forgiving parser may read on
				// to the end of the line.
				if rest := t[m[1]+1:]; strict && (uri || netRef(rest)) {
					failed = true
				}
				continue
			}
			if !uri && !(strict && netRef(val)) {
				continue
			}
			u, bad := refURL(base, strings.TrimSpace(val))
			switch {
			case u != nil:
				o.WriteString(t[last:m[4]])
				o.WriteString(`"` + grant(u, lists && name == "URI") + `"`)
				last = m[5]
			case bad && strict && netRef(val):
				failed = true
			}
		}
		if last == 0 {
			return t
		}
		o.WriteString(t[last:])
		return o.String()
	}
	segExt := ".ts"
	if bytes.Contains(src, []byte("#EXT-X-MAP")) {
		segExt = ".m4s"
	}
	first := true
	eachLine(src, func(line []byte) bool {
		if !first {
			b.WriteByte('\n')
		}
		first = false
		line = bytes.TrimRight(line, "\r")
		switch {
		case len(line) == 0:
		case line[0] == '#':
			if bytes.IndexByte(line, '=') < 0 {
				b.Write(line)
			} else {
				b.WriteString(tag(string(line)))
			}
		default:
			ref := strings.TrimSpace(string(line))
			u, bad := refURL(base, ref)
			switch {
			case ref == "":
				b.Write(line)
			case u != nil:
				if !master {
					segments = append(segments, u.String())
				}
				g := grant(u, master)
				// A segment named as something else (seg-1.woff2) left the TV
				// with no name to go by. It gets the name of what an HLS
				// segment is: nothing else is listed here.
				if !master && strings.HasSuffix(g, "/media") && notMediaExt[strings.ToLower(path.Ext(u.Path))] {
					g += segExt
				}
				b.WriteString(g)
			case bad && strict && netRef(ref):
				failed = true
			default:
				b.Write(line)
			}
		}
		return !failed
	})
	if failed {
		return nil, nil
	}
	return b.Bytes(), segments
}

// sniffLen is how much of a body is looked at to tell what it is.
const sniffLen = 1024

// saysMedia reports a Content-Type that already names sound or picture.
func saysMedia(mt string) bool {
	return strings.HasPrefix(mt, "video/") || strings.HasPrefix(mt, "audio/")
}

// sniffMedia names what a body is from how it begins: an MPEG transport
// stream or an MP4 fragment, the two things HLS segments are made of. Some
// sites serve those as "seg-1.txt" or "seg-1.html" with a Content-Type to
// match, sometimes behind a few bytes of something else, so that nothing
// but their own page plays them. A TV's player goes by the name and the
// type: it gets no name it could go by from the relay, so it asks for the
// type, and gives up on "text/plain". "" means the bytes do not say.
func sniffMedia(head []byte) string {
	if isDocument("", head) {
		return "" // a page, whatever follows
	}
	if tsStart(head) >= 0 {
		return "video/mp2t"
	}
	if len(head) >= 8 {
		switch string(head[4:8]) {
		case "ftyp", "styp", "moof", "sidx":
			return "video/mp4"
		}
	}
	return ""
}

// tsStart is where a transport stream begins in head, or -1. It is 188-byte
// packets: three in a row, the first within the range a player looks through.
func tsStart(head []byte) int {
	for i := 0; i+2*188+3 < len(head) && i < 2*188; i++ {
		if tsPacket(head[i:]) && tsPacket(head[i+188:]) && tsPacket(head[i+2*188:]) {
			return i
		}
	}
	return -1
}

// tsPacket reports the first four bytes of a transport-stream packet: the
// sync byte, no error flag, and a payload or an adaptation field (text that
// happens to have a G every 188 bytes says neither).
func tsPacket(b []byte) bool {
	return b[0] == 0x47 && b[1]&0x80 == 0 && b[3]&0x30 != 0
}

// isDocument reports a response that is a page or data rather than media.
// Manifests are recognised before this is asked.
func isDocument(mt string, head []byte) bool {
	switch mt {
	case "text/html", "application/xhtml+xml", "application/json", "text/xml", "application/xml",
		"text/javascript", "application/javascript", "application/x-javascript", "text/ecmascript", "application/ecmascript":
		return true
	}
	if strings.HasSuffix(mt, "+json") {
		return true
	}
	h := bytes.ToLower(bytes.TrimLeft(head, "\ufeff \t\r\n"))
	return bytes.HasPrefix(h, []byte("<!doctype html")) || bytes.HasPrefix(h, []byte("<html"))
}

// Attributes of a DASH manifest that hold a URL. The first four are segment
// templates ($Number$ and friends) on SegmentTemplate, plain URLs on SegmentURL.
var mpdURLAttr = map[string]bool{"media": true, "initialization": true, "index": true, "bitstreamSwitching": true, "sourceURL": true}

// rewriteMPD makes every URL in a DASH manifest go through the proxy, so the
// TV never talks to the site:
//   - the manifest gets a BaseURL (a directory grant on its own directory) for
//     its relative references, which can no longer resolve against the entry
//     URL: that is a single-file token. A BaseURL of its own at the top level
//     is resolved and granted instead; BaseURLs further down stay relative to it
//   - absolute BaseURLs, segment URLs and clock (UTCTiming) URLs become grants.
//     A template is granted up to its first placeholder; what follows stays
//     readable on the LAN, because the player fills it in
//   - Location and PatchLocation are dropped: the player then reloads the
//     manifest from the URL it already has, which is the relay
//
// base is the manifest's own (final) URL. It returns nil for a manifest it
// cannot make safe: malformed XML, a document that is not an MPD, or a
// directory grant that is refused. With strict (Private relay) also for
//   - a remote element (xlink:href), which would be fetched and spliced in
//     unseen
//   - an address that Go and the TV's player read differently (see netRef), in
//     an attribute, a BaseURL or a Representation id that a template can put
//     at the start of one
//
// and licence server addresses (Laurl) are dropped: the TV would post to them.
func rewriteMPD(src []byte, base *url.URL, strict bool, file func(*url.URL) string, dir func(*url.URL) (string, bool)) []byte {
	var out bytes.Buffer
	grants := 0
	failed := false
	grant := func(u *url.URL, asDir bool) string {
		if grants++; grants > maxManifestURIs {
			failed = true
			return ""
		}
		if !asDir {
			return file(u)
		}
		g, ok := dir(u)
		failed = failed || !ok
		return g
	}
	// absolute resolves ref if it names a host (http, https or "//host/..").
	// What it leaves alone stays in the manifest as it is, relative to the
	// base, which is the relay.
	absolute := func(ref string) *url.URL {
		ref = strings.TrimSpace(ref)
		r, err := url.Parse(ref)
		if err != nil || (r.Scheme == "" && r.Host == "") {
			failed = failed || (strict && netRef(ref))
			return nil
		}
		return resolveHTTP(base, ref)
	}
	// A base that ends in a slash is a directory. One that names a media file
	// is that file (on-demand profile). Anything else only ever serves to
	// resolve references, which by RFC 3986 drops its last segment: that is
	// the directory grant again.
	baseGrant := func(u *url.URL) string {
		asDir := !mediaExt[strings.ToLower(path.Ext(u.Path))]
		return grant(u, asDir)
	}

	dec := xml.NewDecoder(bytes.NewReader(src))
	// Bytes are copied through as they are; only ASCII is ever looked at. A
	// declared encoding that is not valid UTF-8 still fails below.
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	var (
		pos      int64    // where the current token starts in src
		open     []string // element names, to check nesting: RawToken does not
		dropping int      // depth of the Location being dropped, 0 if none
		based    bool     // the top level has a BaseURL
		baseText []byte   // text of the BaseURL being read
		inBase   bool
	)
	for !failed {
		tok, err := dec.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil
		}
		raw := src[pos:dec.InputOffset()]
		pos = dec.InputOffset()
		switch t := tok.(type) {
		case xml.StartElement:
			if inBase {
				return nil
			}
			open = append(open, t.Name.Space+":"+t.Name.Local)
			depth, name := len(open), t.Name.Local
			if depth == 1 && name != "MPD" {
				return nil
			}
			if dropping > 0 {
				continue
			}
			if name == "Location" || name == "PatchLocation" || (strict && strings.EqualFold(name, "Laurl")) {
				dropping = depth
				continue
			}
			if depth == 2 && !based && name != "ProgramInformation" {
				based = true
				if name != "BaseURL" {
					out.WriteString("<BaseURL>")
					_ = xml.EscapeText(&out, []byte(grant(base, true)))
					out.WriteString("</BaseURL>")
				}
			}
			changed := false
			for i, a := range t.Attr {
				switch {
				case a.Name.Local == "href" && a.Name.Space != "":
					// Relative ones too: what comes back through the relay is
					// spliced in just the same.
					if strict && strings.TrimSpace(a.Value) != "urn:mpeg:dash:resolve-to-zero:2013" {
						return nil
					}
				case name == "Representation" && a.Name.Local == "id":
					// $RepresentationID$ at the start of a template.
					failed = failed || (strict && netRef(a.Value))
				case mpdURLAttr[a.Name.Local] || (name == "UTCTiming" && a.Name.Local == "value"):
					v := strings.TrimSpace(a.Value)
					rest := ""
					if d := strings.IndexByte(v, '$'); d >= 0 {
						cut := strings.LastIndexByte(v[:d], '/') + 1
						v, rest = v[:cut], v[cut:]
					}
					if u := absolute(v); u != nil {
						t.Attr[i].Value = grant(u, rest != "") + rest
						changed = true
					} else if strict && netRef(a.Value) {
						failed = true // "\\host\$Number$": nothing before the placeholder to grant
					}
				}
			}
			if changed {
				raw = startTag(t, bytes.HasSuffix(raw, []byte("/>")))
			}
			inBase, baseText = name == "BaseURL", nil
		case xml.EndElement:
			n := len(open)
			if n == 0 || open[n-1] != t.Name.Space+":"+t.Name.Local {
				return nil
			}
			open = open[:n-1]
			if dropping > 0 {
				if n == dropping {
					dropping = 0
				}
				continue
			}
			if inBase {
				inBase = false
				ref := string(baseText)
				// Further down, a relative base resolves against the one above it.
				if u := absolute(ref); u != nil {
					ref = baseGrant(u)
				} else if n == 2 && strings.TrimSpace(ref) != "" {
					if u := resolveHTTP(base, strings.TrimSpace(ref)); u != nil {
						ref = baseGrant(u)
					}
				}
				_ = xml.EscapeText(&out, []byte(ref))
			}
		case xml.CharData:
			if inBase {
				baseText = append(baseText, t...)
				continue
			}
		}
		if dropping == 0 {
			out.Write(raw)
		}
		if out.Len() > maxRewritten {
			return nil
		}
	}
	if failed || len(open) != 0 || !based {
		return nil // based: an MPD with nothing in it has nothing to play either
	}
	return out.Bytes()
}

// startTag writes a start tag out again after its attributes were changed.
func startTag(t xml.StartElement, selfClosing bool) []byte {
	var b bytes.Buffer
	qname := func(n xml.Name) string {
		if n.Space != "" {
			return n.Space + ":" + n.Local
		}
		return n.Local
	}
	b.WriteString("<" + qname(t.Name))
	for _, a := range t.Attr {
		b.WriteString(" " + qname(a.Name) + `="`)
		_ = xml.EscapeText(&b, []byte(a.Value))
		b.WriteString(`"`)
	}
	if selfClosing {
		b.WriteString("/>")
	} else {
		b.WriteString(">")
	}
	return b.Bytes()
}

// hintName gives the TV a file extension to go by and nothing else: the real
// file name could identify the video to someone watching the LAN.
func hintName(target string) string {
	ext := ""
	if u, err := url.Parse(target); err == nil {
		ext = strings.ToLower(path.Ext(u.Path))
	}
	switch ext {
	case ".m3u8", ".mpd", ".mp4", ".m4s", ".m4v", ".m4a", ".ts", ".aac", ".mp3", ".webm", ".vtt", ".key":
		return "media" + ext
	}
	return "media"
}
