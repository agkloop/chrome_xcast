package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

const (
	ctHLS       = "application/x-mpegURL"
	ctDASH      = "application/dash+xml"
	maxManifest = 8 << 20
	defaultUA   = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"
	// Origin the Default Media Receiver fetches from; used to predict CORS.
	receiverOrigin = "https://www.gstatic.com"
)

var allowedTypes = map[string]bool{
	ctHLS: true, ctDASH: true, "video/mp4": true, "video/webm": true, "audio/mp4": true, "audio/mpeg": true,
}

type mediaReq struct {
	URL         string  `json:"url"`
	ContentType string  `json:"contentType,omitempty"`
	Referer     string  `json:"referer,omitempty"`
	Cookie      string  `json:"cookie,omitempty"`
	UserAgent   string  `json:"userAgent,omitempty"`
	CurrentTime float64 `json:"currentTime,omitempty"`
	Title       string  `json:"title,omitempty"`
	Mode        string  `json:"mode,omitempty"`
	AllowLocal  bool    `json:"allowLocal,omitempty"`

	// file is a video on this computer, served to the TV through the relay.
	// Only the command line sets it: it has no JSON name, and the native
	// messaging decoder refuses fields it does not know.
	file string
}

func (m *mediaReq) validate() (*url.URL, error) {
	if len(m.URL) > 8192 || len(m.Referer) > 8192 || len(m.Cookie) > 8192 || len(m.UserAgent) > 512 || len(m.Title) > 512 {
		return nil, bad("field too long")
	}
	if strings.ContainsAny(m.Cookie+m.UserAgent+m.Referer, "\r\n\x00") {
		return nil, bad("invalid header value")
	}
	u, err := url.Parse(m.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.Contains(u.Host, "%") {
		return nil, bad("stream must be a plain http(s) URL")
	}
	if r, err := url.Parse(m.Referer); m.Referer != "" && (err != nil || (r.Scheme != "http" && r.Scheme != "https")) {
		m.Referer = "" // about:srcdoc frames etc.; just don't send one
	}
	if m.ContentType != "" && !allowedTypes[m.ContentType] {
		return nil, bad("unsupported content type")
	}
	switch m.Mode {
	case "", "auto", "direct", "proxy":
	default:
		return nil, bad("mode must be auto, direct or proxy")
	}
	if math.IsNaN(m.CurrentTime) || m.CurrentTime < 0 || m.CurrentTime > 1e7 {
		m.CurrentTime = 0
	}
	return u, nil
}

func guessType(u *url.URL, ct string) string {
	if ct != "" {
		return ct
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".m3u8":
		return ctHLS
	case ".mpd":
		return ctDASH
	case ".mp4", ".m4v", ".mov":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mp3":
		return "audio/mpeg"
	case ".m4a", ".aac":
		return "audio/mp4"
	}
	return ""
}

func kindOf(ct string) string {
	switch ct {
	case ctHLS:
		return "hls"
	case ctDASH:
		return "dash"
	}
	return "file"
}

func typeFromHeader(h string) string {
	mt, _, _ := mime.ParseMediaType(h)
	switch {
	case strings.Contains(mt, "mpegurl"):
		return ctHLS
	case strings.Contains(mt, "dash+xml"):
		return ctDASH
	case allowedTypes[mt]:
		return mt
	}
	return "video/mp4"
}

// mediaExt marks a request as media by its path. The user's cookies go only
// to such paths: a playlist, or someone on the LAN holding a directory grant,
// can make the relay ask for any path on the cookie host, and an account page
// must not be fetched with the user's login.
var mediaExt = map[string]bool{
	".m3u8": true, ".mpd": true, ".mp4": true, ".m4s": true, ".m4v": true, ".m4a": true, ".mov": true, ".ts": true,
	".aac": true, ".mp3": true, ".webm": true, ".vtt": true, ".key": true,
}

// credsKey carries get's creds flag to the redirect hook.
type credsKey struct{}

// upstream fetches from the origin the way the user's browser would.
type upstream struct {
	client     *http.Client
	referer    string
	origin     string
	ua         string
	cookie     string
	cookieHost string
}

func newUpstream(pol *policy, u *url.URL, m *mediaReq) *upstream {
	up := &upstream{client: pol.client(), referer: m.Referer, ua: m.UserAgent, cookie: m.Cookie, cookieHost: strings.ToLower(u.Hostname())}
	if up.ua == "" {
		up.ua = defaultUA
	}
	if r, err := url.Parse(m.Referer); err == nil && r.Host != "" {
		up.origin = r.Scheme + "://" + r.Host
	}
	// net/http carries an explicit Referer and Origin along on redirects
	// unchanged, and invents a Referer from the previous (possibly signed) URL
	// when there was none. Both are set again for every new destination.
	check := up.client.CheckRedirect
	up.client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := check(req, via); err != nil {
			return err
		}
		creds, _ := req.Context().Value(credsKey{}).(bool)
		up.setOrigin(req, creds)
		if !up.sendCookie(req.URL) {
			req.Header.Del("Cookie")
		}
		return nil
	}
	return up
}

// setOrigin applies the browser's default rule (strict-origin-when-cross-
// origin) for one destination: other hosts learn which site you are on, never
// which page. Without creds (the receiver-like probe) no Referer is sent and
// the caller's own Origin stays.
func (up *upstream) setOrigin(req *http.Request, creds bool) {
	req.Header.Del("Referer")
	if !creds {
		return
	}
	req.Header.Del("Origin")
	dest := req.URL.Scheme + "://" + req.URL.Host
	switch {
	case up.origin == "":
	case up.origin == dest:
		req.Header.Set("Referer", up.referer)
	case !(strings.HasPrefix(up.origin, "https:") && req.URL.Scheme == "http"):
		req.Header.Set("Referer", up.origin+"/")
	}
	if up.origin != "" && up.origin != dest {
		req.Header.Set("Origin", up.origin)
	}
}

// sendCookie: only to the exact host the cookies were read for, only over
// TLS, and only for a path that is clearly media.
func (up *upstream) sendCookie(u *url.URL) bool {
	return up.cookie != "" && u.Scheme == "https" && strings.EqualFold(u.Hostname(), up.cookieHost) && mediaExt[strings.ToLower(path.Ext(u.Path))]
}

// get never returns an error containing the full URL: signed URLs are secrets.
func (up *upstream) get(ctx context.Context, method, raw string, hdr http.Header, creds bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.WithValue(ctx, credsKey{}, creds), method, raw, nil)
	if err != nil {
		return nil, &codedErr{"UPSTREAM", "invalid upstream URL"}
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", up.ua)
	up.setOrigin(req, creds)
	if creds && up.sendCookie(req.URL) {
		req.Header.Set("Cookie", up.cookie)
	}
	resp, err := up.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, &codedErr{"UPSTREAM", fmt.Sprintf("cannot fetch from %s: %v", req.URL.Hostname(), err)}
	}
	return resp, nil
}

// start reads how a URL's body begins, or nothing if it cannot be had.
func (up *upstream) start(ctx context.Context, raw string) []byte {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := up.get(ctx, http.MethodGet, raw, http.Header{"Range": {fmt.Sprintf("bytes=0-%d", sniffLen-1)}}, true)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil
	}
	head := make([]byte, sniffLen)
	n, _ := io.ReadFull(resp.Body, head)
	return head[:n]
}

func statusErr(resp *http.Response) error {
	host := resp.Request.URL.Hostname()
	switch c := resp.StatusCode; {
	case c < 400:
		return nil
	case c == 401 || c == 403:
		return &codedErr{"UPSTREAM_AUTH", fmt.Sprintf("%s refused access (%d)", host, c)}
	case c == 404 || c == 410:
		return &codedErr{"UPSTREAM", fmt.Sprintf("%s: stream not found, link may have expired (%d)", host, c)}
	default:
		return &codedErr{"UPSTREAM", fmt.Sprintf("%s answered %d", host, c)}
	}
}

type mediaInfo struct {
	kind, contentType string
	live, fmp4        bool
	corsOK            bool // a receiver could fetch this without our proxy
	disguised         bool // HLS whose segments are named as something else (see disguisedHLS)
	seeds             []seed
	det               streamInfo // what the manifest says about itself, for the popup
}

// seed is a manifest the browser-like probe has already read. The relay
// answers the TV's first request for it from here, through the same rewriter,
// instead of asking the site a second time: one round trip less for the
// master playlist and one for the variant, before the first picture.
type seed struct {
	url   string   // as asked
	final *url.URL // after redirects: the base for its references
	body  []byte
	at    time.Time
	dash  bool
}

const (
	seedTTL = 30 * time.Second // the TV asks within seconds; later, the site is asked again
	seedMax = 2 << 20
)

// keep remembers a manifest for the relay, unless it is one that has to be
// fresh, too large to be worth holding, or not a plain answer.
func (info *mediaInfo) keep(raw string, resp *http.Response, body []byte, dash, creds bool) {
	if creds && resp.StatusCode == http.StatusOK && len(body) <= seedMax {
		info.seeds = append(info.seeds, seed{url: raw, final: resp.Request.URL, body: body, at: time.Now(), dash: dash})
	}
}

// inspect fetches only what it needs (manifest text, or a 1-byte range for
// files) to learn the real type, HLS segment format, liveness and whether
// the TV could fetch it directly. creds=false mimics the receiver.
func (up *upstream) inspect(ctx context.Context, raw, ct string, creds bool, depth int) (*mediaInfo, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, &codedErr{"UPSTREAM", "invalid upstream URL"}
	}
	info := &mediaInfo{contentType: guessType(u, ct)}
	hdr := http.Header{}
	if !creds {
		hdr.Set("Origin", receiverOrigin)
	}
	if info.contentType != "" && kindOf(info.contentType) == "file" {
		hdr.Set("Range", "bytes=0-0")
	}
	resp, err := up.get(ctx, http.MethodGet, raw, hdr, creds)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := statusErr(resp); err != nil {
		return nil, err
	}
	acao := resp.Header.Get("Access-Control-Allow-Origin")
	info.corsOK = acao == "*" || acao == receiverOrigin

	br := bufio.NewReaderSize(io.LimitReader(resp.Body, maxManifest+1), 4096)
	head, _ := br.Peek(512)
	switch {
	case bytes.HasPrefix(bytes.TrimLeft(head, "\ufeff \t\r\n"), []byte("#EXTM3U")):
		info.contentType = ctHLS
	case bytes.Contains(head, []byte("<MPD")):
		info.contentType = ctDASH
	case info.contentType == "" || kindOf(info.contentType) != "file":
		info.contentType = typeFromHeader(resp.Header.Get("Content-Type"))
	}
	info.kind = kindOf(info.contentType)

	switch info.kind {
	case "file":
		info.corsOK = true // progressive media needs no CORS on the receiver
	case "dash":
		// Read to the end: the relay answers the TV from it, and over HTTP/1.1
		// the connection goes back to the pool instead of being thrown away.
		// Not a live manifest, which has to be fresh.
		if creds {
			if body, err := io.ReadAll(br); err == nil {
				dashDetails(body, &info.det)
				if !bytes.Contains(body, []byte("dynamic")) {
					info.keep(raw, resp, body, true, creds)
				}
			}
		}
	case "hls":
		body, err := io.ReadAll(br)
		if err != nil || len(body) > maxManifest {
			return nil, &codedErr{"UPSTREAM", "playlist unreadable or too large"}
		}
		variant, fmp4, live := scanHLS(body, resp.Request.URL)
		info.fmp4, info.live = fmp4, live
		info.disguised = variant == nil && disguisedHLS(body, resp.Request.URL)
		hlsDetails(body, &info.det)
		if variant != nil || !live { // a live media playlist has to be fresh
			info.keep(raw, resp, body, false, creds)
		}
		if variant != nil && depth == 0 {
			vi, err := up.inspect(ctx, variant.String(), ctHLS, creds, 1)
			switch {
			case err != nil && creds:
				return nil, err
			case err != nil:
				info.corsOK = false
			default:
				info.fmp4, info.live, info.disguised = vi.fmp4, vi.live, vi.disguised
				info.det.Duration = vi.det.Duration
				info.corsOK = info.corsOK && vi.corsOK
				info.seeds = append(info.seeds, vi.seeds...)
			}
		}
	}
	return info, nil
}

// scanHLS returns the first variant of a master playlist, or the segment
// format and liveness of a media playlist.
func scanHLS(body []byte, base *url.URL) (variant *url.URL, fmp4, live bool) {
	master, ended, wantVariant := false, false, false
	eachLine(body, func(raw []byte) bool {
		line := string(bytes.TrimSpace(raw))
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF"):
			master, wantVariant = true, true
		case strings.HasPrefix(line, "#EXT-X-MAP"):
			fmp4 = true
		case strings.HasPrefix(line, "#EXT-X-ENDLIST"):
			ended = true
		case line != "" && !strings.HasPrefix(line, "#"):
			if wantVariant && variant == nil {
				variant = resolveHTTP(base, line)
			}
			wantVariant = false
		}
		return true
	})
	return variant, fmp4, !master && !ended
}

// Names a segment of sound and picture never has by itself.
var notMediaExt = map[string]bool{
	".txt": true, ".html": true, ".htm": true, ".js": true, ".css": true, ".json": true, ".xml": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".ico": true, ".svg": true, ".bmp": true,
	".woff": true, ".woff2": true, ".ttf": true, ".pdf": true,
}

// disguisedHLS reports a media playlist whose first segment is named as a
// page, a picture or a script. Such a site serves it with a Content-Type to
// match, which a TV's player gives up on: only the relay, which says what
// the bytes are (sniffMedia), gets it played. Casting directly would fail
// first and cost the viewer that wait.
func disguisedHLS(body []byte, base *url.URL) (disguised bool) {
	eachLine(body, func(raw []byte) bool {
		line := string(bytes.TrimSpace(raw))
		if line == "" || strings.HasPrefix(line, "#") {
			return true
		}
		if u := resolveHTTP(base, line); u != nil {
			disguised = notMediaExt[strings.ToLower(path.Ext(u.Path))]
		}
		return false
	})
	return disguised
}

func resolveHTTP(base *url.URL, ref string) *url.URL {
	u, _ := refURL(base, ref)
	return u
}

type mediaPlan struct {
	mode, contentID string
	mediaInfo
	sess *session // nil in direct mode

	stream  *streamInfo // resolution, codecs, channels: what is known
	conv    *converter  // non-nil while the sound is converted
	source  string      // relay address of the unconverted stream, which ffmpeg reads
	convErr string      // why converting did not work, if it was tried
}

func (p *mediaPlan) loadMedia(title string) map[string]any {
	media := map[string]any{
		"contentId":   p.contentID,
		"contentUrl":  p.contentID,
		"contentType": p.contentType,
		"streamType":  "BUFFERED",
		"metadata":    map[string]any{"metadataType": 0, "title": title},
	}
	if p.live {
		media["streamType"] = "LIVE"
	}
	if p.fmp4 {
		media["hlsSegmentFormat"] = "fmp4"
		media["hlsVideoSegmentFormat"] = "fmp4"
	}
	return media
}
