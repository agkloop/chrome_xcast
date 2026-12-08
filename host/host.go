package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type deviceRef struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	Host string `json:"host"`
	Port int    `json:"port,omitempty"`
}

// pinKey names the device in the identity pin store.
func (d *deviceRef) pinKey() string {
	if d.ID != "" {
		return d.ID
	}
	return "ip:" + d.Host
}

func (d *deviceRef) validate() (string, netip.Addr, error) {
	if len(d.ID) > 128 || len(d.Name) > 256 {
		return "", netip.Addr{}, bad("field too long")
	}
	ip, err := netip.ParseAddr(d.Host)
	if err != nil || !isLAN(ip) {
		return "", netip.Addr{}, bad("device must be a LAN IPv4 address")
	}
	port := d.Port
	if port == 0 {
		port = 8009
	}
	if port < 1 || port > 65535 {
		return "", netip.Addr{}, bad("invalid device port")
	}
	return netip.AddrPortFrom(ip, uint16(port)).String(), ip, nil
}

type host struct {
	emit func(any)
	pins *pinStore

	castMu sync.Mutex // one cast or reconnect at a time

	mu     sync.Mutex
	cc     *castConn
	ccKey  string // pin key of the device behind cc
	app    *receiverApp
	msid   int64
	prox   *proxy
	closed bool

	metrics     *castMetrics
	metricsOnce sync.Once

	job        *castJob // the cast that is playing, for a second try and for seeking
	statusOnce sync.Once
	details    detailCache

	awake *waker // keeps the computer up while the TV reads from it
}

// castJob is what is needed to load the playing stream again in another way:
// through the relay when the TV could not fetch it itself, or converted from
// another position after a seek.
type castJob struct {
	m      *mediaReq
	u      *url.URL
	up     *upstream
	devIP  netip.Addr
	plan   *mediaPlan
	loaded time.Time
	// retried: the one automatic second try through the relay is used up.
	retried bool
	// switching: the stream is being loaded again; what the TV says about the
	// one it is leaving is not passed on.
	switching bool

	// The TV's last report, to notice a picture that stands still.
	state   string
	pos     float64
	posAt   time.Time
	stalled bool
}

// earlyError is how soon after loading an error counts as "the TV could not
// get the stream", which a second try through the relay may fix.
const earlyError = 20 * time.Second

func (j *castJob) canRetry() bool {
	return !j.retried && j.plan.mode == "direct" && (j.m.Mode == "" || j.m.Mode == "auto") &&
		j.m.file == "" && time.Since(j.loaded) < earlyError
}

// note takes one report from the TV and says whether playback stands still:
// the TV says PLAYING, but its position has not moved since the report
// before. A slow site shows up like this on TVs that never say BUFFERING.
func (j *castJob) note(state string, pos float64, now time.Time) bool {
	if state != "PLAYING" || j.state != "PLAYING" {
		j.state, j.pos, j.posAt, j.stalled = state, pos, now, false
		return false
	}
	dt := now.Sub(j.posAt).Seconds()
	if dt < 1.5 {
		return j.stalled // too soon to tell
	}
	moved := pos - j.pos
	j.stalled = moved > -0.5 && moved < dt/4
	j.pos, j.posAt = pos, now
	return j.stalled
}

// hint explains an error the TV gave without a reason, where the stream's
// details point at one. Fixed sentences: nothing of the site's is in them.
func (j *castJob) hint() string {
	si := j.plan.stream
	if si == nil {
		return ""
	}
	switch {
	case si.needsAudioConvert() && j.plan.conv == nil:
		what := "The TV cannot play this video's sound: it is " + channelLayout(si.Channels) + " sound in AAC, which its player refuses. "
		switch {
		case ffmpegPath() == "":
			return what + "Install ffmpeg (brew install ffmpeg), then run ./install.sh again: XCast will convert the sound to Dolby Digital while casting."
		case j.m.Mode == "direct":
			return what + "Switch from Direct to Auto: XCast then converts the sound to Dolby Digital while casting."
		case j.plan.convErr != "":
			return what + "Converting it did not work: " + j.plan.convErr
		}
		return what
	case si.VideoCodec == "hevc" || si.VideoCodec == "av1" || si.VideoCodec == "vp9":
		return "The TV could not play this video. Its picture is " + strings.ToUpper(si.VideoCodec) + ", which not every TV can decode."
	}
	return ""
}

func channelLayout(n int) string {
	switch n {
	case 6:
		return "5.1"
	case 8:
		return "7.1"
	}
	return strconv.Itoa(n) + "-channel"
}

func newHost(emit func(any)) *host {
	return &host{emit: emit, pins: defaultPinStore(), awake: newWaker()}
}

const loadTimeout = 20 * time.Second

// Back-off between attempts to get a lost control connection back.
var rejoinWaits = []time.Duration{time.Second, 3 * time.Second, 8 * time.Second}

// handlerSlots bounds concurrent requests; the extension never needs more
// (a search, a warm-up, a cast, and a few streams asked about at once).
var handlerSlots = make(chan struct{}, 12)

func (h *host) handle(req request) {
	select {
	case handlerSlots <- struct{}{}:
		defer func() { <-handlerSlots }()
	default:
		h.emit(map[string]any{"id": req.ID, "ok": false, "code": "BUSY", "error": "too many requests at once"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	res, err := h.dispatch(ctx, req)
	if err != nil {
		code := "ERROR"
		var ce *codedErr
		if errors.As(err, &ce) {
			code = ce.code
		}
		h.emit(map[string]any{"id": req.ID, "ok": false, "code": code, "error": err.Error()})
		return
	}
	if res == nil {
		res = map[string]any{}
	}
	res["id"], res["ok"] = req.ID, true
	h.emit(res)
}

// protoVersion goes up whenever the extension starts to rely on something a
// helper built before would not do. The two are installed separately (reload
// the extension, run install.sh), so one can be left behind.
//
//	2: probe; stream details in the cast reply and "stream" events; stalled
//	   and hint in media events; sound conversion.
const protoVersion = 2

func (h *host) dispatch(ctx context.Context, req request) (map[string]any, error) {
	switch req.Type {
	case "hello":
		return map[string]any{"proto": protoVersion}, nil
	case "discover":
		win := time.Duration(req.TimeoutMs) * time.Millisecond
		if win < 300*time.Millisecond || win > 5*time.Second {
			win = 1500 * time.Millisecond
		}
		devs, err := discover(ctx, win, func(d Device) {
			d.Known = h.pins.known(d.ID)
			h.emit(map[string]any{"type": "device", "device": d})
		})
		if err != nil {
			return nil, &codedErr{"DISCOVERY", "TV search failed: " + err.Error()}
		}
		for i := range devs {
			devs[i].Known = h.pins.known(devs[i].ID)
		}
		// TVs used before come first, so a flood of fake announcements cannot
		// push the real one off the list.
		sort.SliceStable(devs, func(i, j int) bool { return devs[i].Known && !devs[j].Known })
		if len(devs) > maxDevices {
			devs = devs[:maxDevices]
		}
		return map[string]any{"devices": devs}, nil
	case "warm":
		h.warm(ctx, req.Device)
		return nil, nil
	case "cast":
		return h.castMedia(ctx, req.Device, req.Media)
	case "probe":
		return h.probe(ctx, req.Media)
	case "control":
		if req.Action == "tracks" {
			return nil, h.setTracks(ctx, req.TrackIDs)
		}
		return nil, h.control(ctx, req.Action, req.Value)
	case "forget":
		// Only after the user confirmed they replaced or factory-reset the TV.
		if req.Device == nil {
			return nil, bad("device is required")
		}
		if _, _, err := req.Device.validate(); err != nil {
			return nil, err
		}
		if err := h.pins.forget(req.Device.pinKey()); err != nil {
			return nil, &codedErr{"DEVICE_AUTH", "cannot update stored TV identities: " + err.Error()}
		}
		return nil, nil
	}
	return nil, bad("unknown request type")
}

// warm opens the control connection to the TV picked in the popup, so that
// Cast does not have to wait for the TLS handshake and the device check. It is
// best effort and stays out of the way:
//   - only a TV that was cast to before: merely opening the popup must not pin
//     a new device's identity
//   - never while a cast or reconnect runs, and never while something plays:
//     the connection that exists (or is being won back) controls that stream.
//     An idle one, left from warming another TV, is replaced
//   - nothing is launched (that would wake the TV), and errors stay here: the
//     cast reports them if they persist
func (h *host) warm(ctx context.Context, d *deviceRef) {
	if d == nil {
		return
	}
	if addr, _, err := d.validate(); err == nil {
		h.warmAddr(ctx, addr, d.pinKey())
	}
}

func (h *host) warmAddr(ctx context.Context, addr, pinKey string) {
	if !h.pins.known(pinKey) || !h.castMu.TryLock() {
		return
	}
	defer h.castMu.Unlock()
	h.mu.Lock()
	skip := h.app != nil || (h.cc != nil && h.cc.addr == addr && h.cc.alive())
	h.mu.Unlock()
	if skip {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _ = h.connect(ctx, addr, pinKey)
}

// castMedia overlaps the slow parts: starting the receiver app on the TV
// (seconds) runs in parallel with probing the stream and preparing the proxy.
func (h *host) castMedia(ctx context.Context, d *deviceRef, m *mediaReq) (map[string]any, error) {
	if d == nil || m == nil {
		return nil, bad("device and media are required")
	}
	addr, devIP, err := d.validate()
	if err != nil {
		return nil, err
	}
	var u *url.URL
	if m.file == "" {
		if u, err = m.validate(); err != nil {
			return nil, err
		}
	}

	h.castMu.Lock()
	defer h.castMu.Unlock()
	castStarted := time.Now()
	h.mu.Lock()
	before := h.cc
	h.mu.Unlock()

	var (
		wg               sync.WaitGroup
		cc               *castConn
		app              *receiverApp
		up               *upstream
		plan             *mediaPlan
		castErr, planErr error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		if cc, castErr = h.connect(ctx, addr, d.pinKey()); castErr == nil {
			app, castErr = cc.launch(ctx, defaultReceiver)
		}
	}()
	go func() {
		defer wg.Done()
		if m.file != "" {
			plan, planErr = h.planFile(devIP, m.file)
		} else {
			pol := newPolicy(ctx, u.Hostname(), m.AllowLocal)
			if pol.local && !m.AllowLocal {
				planErr = &codedErr{"LOCAL_STREAM", "this video is served from your local network"}
				return
			}
			up = newUpstream(pol, u, m) // one connection pool per cast, shared by probes, fallback and proxy
			plan, planErr = h.plan(ctx, devIP, up, u, m, m.Mode == "proxy" || (m.Cookie != "" && m.Mode != "direct"))
		}
		if planErr == nil {
			plan = h.withConversion(ctx, devIP, up, u, m, plan)
		}
	}()
	wg.Wait()
	discard := func() {
		if plan != nil && plan.sess != nil {
			h.proxyDo(func(p *proxy) { p.drop(plan.sess) })
		} else if up != nil {
			up.client.CloseIdleConnections()
		}
		// If this attempt replaced the connection to the TV that was playing,
		// nobody controls that stream any more: its relay session must not
		// stay valid (with its cookies) for hours.
		h.mu.Lock()
		switched := before != nil && h.cc != before
		if switched {
			h.app = nil
		}
		h.mu.Unlock()
		if switched {
			h.proxyDo(func(p *proxy) { p.keepOnly(nil) })
			h.awake.release()
		}
	}
	if planErr != nil {
		discard()
		return nil, planErr
	}
	if castErr != nil {
		discard()
		return nil, castErr
	}

	at := m.CurrentTime
	if plan.live || plan.conv != nil {
		at = 0 // a converted stream begins where the viewer was
	}
	// Attached before the TV is told to load, i.e. before the relay session
	// sees its first request: nothing is missed and nothing races.
	cm := newCastMetrics("")
	cm.started = castStarted // "started in" counts from the click
	load := func() (int64, error) {
		cm.setMode(plan.mode)
		if plan.sess != nil {
			plan.sess.m = cm
		}
		lctx, cancel := context.WithTimeout(ctx, loadTimeout)
		defer cancel()
		return cc.load(lctx, app, plan.loadMedia(m.Title), at, plan.conv != nil)
	}
	msid, err := load()
	retried := false
	if err != nil && plan.mode == "direct" && m.Mode != "direct" && ctx.Err() == nil {
		// The TV could not fetch it itself (hotlink or CORS check on segments): retry via proxy.
		retried = true
		if plan, err = h.plan(ctx, devIP, up, u, m, true); err == nil {
			msid, err = load()
		}
	}
	if err != nil {
		discard() // whatever was playing before keeps its own session
		return nil, err
	}
	// Only now that the new stream plays is the previous session retired.
	h.proxyDo(func(p *proxy) { p.keepOnly(plan.sess) })
	if plan.sess == nil {
		up.client.CloseIdleConnections()
	}
	if plan.mode == "proxy" {
		h.awake.hold()
	} else {
		h.awake.release()
	}
	h.mu.Lock()
	h.app, h.msid, h.metrics = app, msid, cm
	h.job = &castJob{m: m, u: u, up: up, devIP: devIP, plan: plan, loaded: time.Now(), retried: retried}
	h.mu.Unlock()
	h.metricsOnce.Do(func() { go h.publishMetrics() })
	h.statusOnce.Do(func() { go h.watchStatus() })
	return map[string]any{"mode": plan.mode, "contentType": plan.contentType, "live": plan.live, "stream": plan.described()}, nil
}

// described is the stream's details as the popup gets them.
func (p *mediaPlan) described() *streamInfo {
	si := p.stream
	if si == nil {
		si = &streamInfo{Kind: p.kind, Container: containers[p.contentType], Live: p.live, FFmpeg: ffmpegPath() != ""}
	}
	out := *si
	out.Converted = p.conv != nil
	return &out
}

// probe answers the popup's question about a stream it lists: which quality,
// which codecs, how long. It asks the site the way a cast would (same checks
// on where the address leads, the page as Referer) but without the user's
// cookies, and reads a playlist or the first kilobytes of a file.
func (h *host) probe(ctx context.Context, m *mediaReq) (map[string]any, error) {
	if m == nil {
		return nil, bad("media is required")
	}
	u, err := m.validate()
	if err != nil {
		return nil, err
	}
	// Asked when the popup opens, before the user chose anything: no cookies,
	// and never an address on the local network, whatever the page lists.
	m.Cookie, m.AllowLocal = "", false
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	raw := u.String()
	if si := h.details.get(raw); si != nil {
		si.FFmpeg = ffmpegPath() != ""
		return map[string]any{"info": si}, nil
	}
	pol := newPolicy(ctx, u.Hostname(), m.AllowLocal)
	if pol.local && !m.AllowLocal {
		return nil, &codedErr{"LOCAL_STREAM", "this video is served from your local network"}
	}
	up := newUpstream(pol, u, m)
	defer up.client.CloseIdleConnections()
	info, err := up.inspect(ctx, raw, m.ContentType, true, 0)
	if err != nil {
		return nil, err
	}
	return map[string]any{"info": h.describe(ctx, up, raw, info, true)}, nil
}

// withConversion swaps the plan for one that converts the sound, when the
// stream needs it and ffmpeg is there. If that does not work the cast goes on
// as it was planned: the TV then says what it thinks, and the popup why.
func (h *host) withConversion(ctx context.Context, devIP netip.Addr, up *upstream, u *url.URL, m *mediaReq, plan *mediaPlan) *mediaPlan {
	if !plan.stream.needsAudioConvert() || ffmpegPath() == "" || m.Mode == "direct" {
		return plan
	}
	relay := plan
	if relay.sess == nil { // the TV would have fetched it itself: ffmpeg needs the relay
		var err error
		if relay, err = h.plan(ctx, devIP, up, u, m, true); err != nil {
			plan.convErr = "the relay could not fetch the video"
			return plan
		}
	}
	if err := h.convert(ctx, relay, m.CurrentTime); err != nil {
		debugf("convert: %v", err)
		if relay != plan {
			h.proxyDo(func(p *proxy) { p.drop(relay.sess) })
		}
		plan.convErr = err.Error()
		return plan
	}
	return relay
}

// convert starts ffmpeg for a relayed plan at position at and points the plan
// at the converted stream.
func (h *host) convert(ctx context.Context, plan *mediaPlan, at float64) error {
	h.mu.Lock()
	p := h.prox
	h.mu.Unlock()
	if p == nil || plan.sess == nil {
		return &codedErr{"CONVERT", "no relay"}
	}
	if plan.source == "" {
		plan.source = plan.contentID
		if plan.kind == "hls" && plan.feed != "" {
			plan.source = p.listURL(plan.sess, plan.feed)
		}
	}
	if plan.stream != nil && plan.stream.Duration > 0 && at > plan.stream.Duration-1 {
		at = 0
	}
	p.allowFeed(plan.sess)
	c, err := startConverter(ctx, plan.source, at, plan.stream)
	if err != nil {
		return err
	}
	plan.sess.setConverter(c)
	plan.conv, plan.contentID, plan.contentType, plan.kind = c, p.convURL(plan.sess, c), ctHLS, "hls"
	plan.live, plan.fmp4 = false, c.fmp4
	return nil
}

// retryRelay loads the stream once more, this time through the relay, after
// the TV gave up on fetching it by itself. failed is the TV's report, passed
// on only if this does not help either.
func (h *host) retryRelay(job *castJob, failed map[string]any) {
	h.castMu.Lock()
	defer h.castMu.Unlock()
	h.mu.Lock()
	cc, app, cm := h.cc, h.app, h.metrics
	current := h.job == job && !h.closed && cc != nil && app != nil
	if !current {
		job.switching = false
	}
	h.mu.Unlock()
	if !current {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	plan, err := h.plan(ctx, job.devIP, job.up, job.u, job.m, true)
	var msid int64
	if err == nil {
		plan = h.withConversion(ctx, job.devIP, job.up, job.u, job.m, plan)
		at := job.m.CurrentTime
		if plan.live || plan.conv != nil {
			at = 0
		}
		plan.sess.m = cm
		lctx, lcancel := context.WithTimeout(ctx, loadTimeout)
		msid, err = cc.load(lctx, app, plan.loadMedia(job.m.Title), at, plan.conv != nil)
		lcancel()
		if err != nil {
			h.proxyDo(func(p *proxy) { p.drop(plan.sess) })
		}
	}
	h.mu.Lock()
	current = h.job == job
	job.switching = false
	if err == nil && current {
		h.msid, job.plan, job.loaded = msid, plan, time.Now()
		job.state = ""
	}
	hint := job.hint()
	h.mu.Unlock()
	if !current {
		return
	}
	if err != nil {
		if hint != "" {
			failed["hint"] = hint
		}
		h.emit(failed)
		return
	}
	cm.setMode("proxy")
	h.proxyDo(func(p *proxy) { p.keepOnly(plan.sess) })
	h.awake.hold()
	h.emit(map[string]any{"type": "stream", "mode": plan.mode, "stream": plan.described()})
}

// watchStatus asks the TV where playback is, every two seconds while it
// plays. A TV reports by itself only when something changes, and some never
// say that they are waiting for data: asking is how the popup's clock stays
// true and how a picture that stands still is noticed (castJob.note).
func (h *host) watchStatus() {
	t := time.NewTicker(statusEvery)
	defer t.Stop()
	for range t.C {
		h.mu.Lock()
		cc, app, job, closed := h.cc, h.app, h.job, h.closed
		ask := job != nil && !job.switching && (job.state == "PLAYING" || job.state == "BUFFERING")
		h.mu.Unlock()
		if closed {
			return
		}
		if !ask || cc == nil || app == nil || !cc.alive() {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), statusEvery)
		_, _ = cc.mediaCmd(ctx, app, map[string]any{"type": "GET_STATUS"}) // the answer arrives in onCastEvent
		cancel()
	}
}

var statusEvery = 2 * time.Second

// publishMetrics sends the popup one snapshot a second while something plays.
func (h *host) publishMetrics() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for range t.C {
		h.mu.Lock()
		m, playing, closed := h.metrics, h.app != nil, h.closed
		h.mu.Unlock()
		if closed {
			return
		}
		if m != nil && playing {
			h.emit(m.snapshot())
		}
	}
}

func (h *host) proxyDo(fn func(*proxy)) {
	h.mu.Lock()
	p := h.prox
	h.mu.Unlock()
	if p != nil {
		fn(p)
	}
}

// plan decides between letting the TV fetch the stream itself and relaying it.
// The credential-less probe (what the TV would see) and the browser-like probe
// run concurrently so needing the proxy costs no extra round trips.
func (h *host) plan(ctx context.Context, devIP netip.Addr, up *upstream, u *url.URL, m *mediaReq, forceProxy bool) (*mediaPlan, error) {
	plan, err := h.route(ctx, devIP, up, u, m, forceProxy)
	if err != nil {
		return nil, err
	}
	// Asked the way the stream will be fetched: with the user's cookies only
	// when the relay does it.
	plan.stream = h.describe(ctx, up, u.String(), &plan.mediaInfo, plan.mode == "proxy")
	return plan, nil
}

func (h *host) route(ctx context.Context, devIP netip.Addr, up *upstream, u *url.URL, m *mediaReq, forceProxy bool) (*mediaPlan, error) {
	raw := u.String()
	type probe struct {
		info *mediaInfo
		err  error
	}
	asBrowser := make(chan probe, 1)
	if m.Mode != "direct" {
		go func() {
			info, err := up.inspect(ctx, raw, m.ContentType, true, 0)
			asBrowser <- probe{info, err}
		}()
	}
	if !forceProxy {
		info, err := up.inspect(ctx, raw, m.ContentType, false, 0)
		// Not a stream the TV's own player would give up on: that one goes
		// through the relay at once, unless Direct was asked for.
		if err == nil && info.corsOK && !info.disguised {
			return &mediaPlan{mode: "direct", contentID: raw, mediaInfo: *info}, nil
		}
		if m.Mode == "direct" {
			if info == nil {
				info = &mediaInfo{contentType: guessType(u, m.ContentType)}
				if info.contentType == "" {
					info.contentType = "video/mp4"
				}
			}
			return &mediaPlan{mode: "direct", contentID: raw, mediaInfo: *info}, nil
		}
	}
	r := <-asBrowser
	if r.err != nil {
		return nil, r.err
	}
	p, err := h.ensureProxy(devIP)
	if err != nil {
		return nil, err
	}
	s, err := p.newSession(up, devIP)
	if err != nil {
		return nil, err
	}
	s.private = m.Mode == "proxy"
	s.seed(r.info.seeds)
	if r.info.kind == "dash" {
		// Said here, where the popup can show it. The rewriter refuses the same
		// thing later, for a manifest reached through a redirect.
		if _, ok := p.dirURL(s, u); !ok {
			p.drop(s)
			return nil, &codedErr{"UPSTREAM", u.Hostname() + " serves this DASH stream from its top directory. Relaying that with your cookies would open the whole site to the TV's network, so XCast does not."}
		}
	}
	return &mediaPlan{mode: "proxy", contentID: p.entryURL(s, u, r.info.kind != "file"), mediaInfo: *r.info, sess: s}, nil
}

// planFile prepares a video file from this computer: always through the
// relay, which is the only way the TV can reach it. Nothing is transcoded, so
// only containers a Cast receiver plays are accepted.
func (h *host) planFile(devIP netip.Addr, file string) (*mediaPlan, error) {
	ct, err := localFileType(file)
	if err != nil {
		return nil, err
	}
	p, err := h.ensureProxy(devIP)
	if err != nil {
		return nil, err
	}
	s, err := p.newSession(nil, devIP)
	if err != nil {
		return nil, err
	}
	s.file, s.fileType = file, ct
	si := localDetails(file)
	if si == nil {
		si = &streamInfo{Kind: "file", Container: containers[ct]}
	}
	si.FFmpeg = ffmpegPath() != ""
	if si.needsAudioConvert() {
		si.Convert = "audio"
	}
	return &mediaPlan{mode: "proxy", contentID: p.localURL(s), mediaInfo: mediaInfo{kind: "file", contentType: ct}, sess: s, stream: si}, nil
}

// localFileType says what the TV will be told a local file is, going by its
// name, or why it cannot be cast.
func localFileType(file string) (string, error) {
	ct := guessType(&url.URL{Path: file}, "")
	if ct == "" || kindOf(ct) != "file" {
		return "", &codedErr{"UNSUPPORTED", "the TV plays .mp4, .m4v, .mov, .webm, .mp3, .m4a and .aac files. Others have to be converted first, for example: ffmpeg -i in.mkv -c copy out.mp4"}
	}
	if st, err := os.Stat(file); err != nil || !st.Mode().IsRegular() {
		return "", &codedErr{"BAD_REQUEST", "cannot read " + file}
	}
	return ct, nil
}

func (h *host) ensureProxy(dev netip.Addr) (*proxy, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.prox != nil {
		if local, err := localAddrFor(dev); err == nil && local == h.prox.local {
			return h.prox, nil
		}
		h.prox.Close()
		h.prox = nil
	}
	p, err := startProxy(dev)
	if err != nil {
		return nil, &codedErr{"PROXY", "cannot start local proxy: " + err.Error()}
	}
	h.prox = p
	return p, nil
}

// connect must be called with castMu held.
func (h *host) connect(ctx context.Context, addr, pinKey string) (*castConn, error) {
	h.mu.Lock()
	cur := h.cc
	if cur != nil && cur.addr == addr && h.ccKey == pinKey && cur.alive() {
		h.mu.Unlock()
		return cur, nil
	}
	h.cc, h.app = nil, nil // detach first: a deliberate close must not trigger a reconnect
	h.mu.Unlock()
	if cur != nil {
		cur.Close()
	}
	cc, err := h.dial(ctx, addr, pinKey)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.cc, h.ccKey = cc, pinKey
	h.mu.Unlock()
	return cc, nil
}

func (h *host) dial(ctx context.Context, addr, pinKey string) (*castConn, error) {
	verify := func(fp string) error { return h.pins.check(pinKey, fp) }
	cc, err := dialCast(ctx, addr, verify, h.onCastEvent, h.onCastClosed)
	if err != nil {
		var ce *codedErr
		if errors.As(err, &ce) {
			return nil, err
		}
		return nil, &codedErr{"DEVICE", "cannot reach TV: " + err.Error()}
	}
	return cc, nil
}

// onCastClosed runs when the control connection dies on its own (Wi-Fi blip,
// TV reboot). The TV may well still be playing from our proxy, so try to get
// the control channel back before giving up and revoking everything.
func (h *host) onCastClosed(c *castConn) {
	h.mu.Lock()
	if h.cc != c || h.closed {
		h.mu.Unlock()
		return
	}
	key, playing := h.ccKey, h.app != nil
	h.cc = nil
	h.mu.Unlock()
	if !playing {
		return // an idle (warmed) connection: nothing was controlled, nothing to report
	}
	for _, wait := range rejoinWaits {
		time.Sleep(wait)
		if done, ok := h.rejoin(c.addr, key); done {
			if ok {
				return
			}
			break
		}
	}
	h.mu.Lock()
	superseded := h.cc != nil || h.closed
	if !superseded {
		h.app, h.job = nil, nil
	}
	h.mu.Unlock()
	if superseded {
		return
	}
	h.proxyDo(func(p *proxy) { p.keepOnly(nil) })
	h.awake.release()
	h.emit(map[string]any{"type": "disconnected", "reason": "lost connection to the TV"})
}

// rejoin reports done when retrying is pointless, ok when control is back.
func (h *host) rejoin(addr, key string) (done, ok bool) {
	h.castMu.Lock()
	defer h.castMu.Unlock()
	h.mu.Lock()
	superseded := h.cc != nil || h.closed
	h.mu.Unlock()
	if superseded {
		return true, true // a newer cast owns the state now
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cc, err := h.dial(ctx, addr, key)
	if err != nil {
		var ce *codedErr
		return errors.As(err, &ce) && ce.code == "DEVICE_IDENTITY", false
	}
	app, err := cc.join(ctx, defaultReceiver)
	if err != nil {
		cc.ready.Store(false)
		cc.Close()
		var ce *codedErr
		return errors.As(err, &ce) && ce.code == "NO_SESSION", false
	}
	h.mu.Lock()
	h.cc, h.ccKey, h.app = cc, key, app
	h.mu.Unlock()
	_, _ = cc.mediaCmd(ctx, app, map[string]any{"type": "GET_STATUS"}) // refreshes msid via onCastEvent
	return true, true
}

func (h *host) onCastEvent(typ string, raw json.RawMessage) {
	switch typ {
	case "MEDIA_STATUS":
		var st struct {
			Status []struct {
				MediaSessionID int64    `json:"mediaSessionId"`
				PlayerState    string   `json:"playerState"`
				IdleReason     string   `json:"idleReason"`
				CurrentTime    float64  `json:"currentTime"`
				ActiveTrackIDs *[]int64 `json:"activeTrackIds"`
				Media          *struct {
					Duration float64 `json:"duration"`
					Tracks   []struct {
						ID       int64  `json:"trackId"`
						Type     string `json:"type"`
						Name     string `json:"name"`
						Language string `json:"language"`
					} `json:"tracks"`
				} `json:"media"`
			} `json:"status"`
		}
		if json.Unmarshal(raw, &st) != nil || len(st.Status) == 0 {
			return
		}
		s := st.Status[0]
		h.mu.Lock()
		if s.MediaSessionID != 0 {
			h.msid = s.MediaSessionID
		}
		m := h.metrics
		job := h.job
		relayed := m.relayed() && h.app != nil
		if job != nil && job.switching {
			h.mu.Unlock()
			return // about the stream that is being replaced
		}
		state, pos, total := s.PlayerState, s.CurrentTime, 0.0
		stalled, retry, hint := false, false, ""
		if job != nil {
			if stalled = job.note(state, pos, time.Now()); stalled {
				state = "BUFFERING"
			}
			if c := job.plan.conv; c != nil {
				// The TV counts from where the converted stream begins.
				pos, total = pos+c.start, c.total
			}
			if state == "IDLE" && s.IdleReason == "ERROR" {
				if retry = job.canRetry(); retry {
					job.retried, job.switching = true, true
				} else {
					hint = job.hint()
				}
			}
		}
		h.mu.Unlock()
		m.noteState(state)
		if relayed {
			switch state {
			case "PLAYING", "BUFFERING":
				h.awake.hold()
			case "PAUSED":
				h.awake.releaseIn(pauseAwake)
			case "IDLE":
				h.awake.release()
			}
		}
		ev := map[string]any{"type": "media", "state": state, "currentTime": pos, "idleReason": s.IdleReason}
		if stalled {
			ev["stalled"] = true
		}
		if hint != "" {
			ev["hint"] = hint
		}
		if total > 0 {
			ev["duration"] = total
		}
		if retry {
			// Not the end yet: the popup sees a stream that is still loading.
			h.emit(map[string]any{"type": "media", "state": "BUFFERING", "currentTime": pos, "idleReason": ""})
			go h.retryRelay(job, ev)
			return
		}
		if s.Media != nil {
			if total <= 0 {
				ev["duration"] = s.Media.Duration
			}
			// Subtitle and audio tracks the TV found in the stream. Their names
			// come from the site's manifest: bounded here, shown as text only.
			tracks := []map[string]any{}
			for _, t := range s.Media.Tracks {
				if (t.Type == "TEXT" || t.Type == "AUDIO") && len(tracks) < maxTracks {
					tracks = append(tracks, map[string]any{"id": t.ID, "type": t.Type, "name": clip(t.Name, 64), "language": clip(t.Language, 16)})
				}
			}
			ev["tracks"] = tracks
		}
		if s.ActiveTrackIDs != nil {
			ev["activeTrackIds"] = *s.ActiveTrackIDs
		}
		h.emit(ev)
	case "RECEIVER_STATUS":
		var st struct {
			Status struct {
				Volume struct {
					Level float64 `json:"level"`
					Muted bool    `json:"muted"`
				} `json:"volume"`
			} `json:"status"`
		}
		if json.Unmarshal(raw, &st) == nil {
			h.emit(map[string]any{"type": "volume", "level": st.Status.Volume.Level, "muted": st.Status.Volume.Muted})
		}
	}
}

const maxTracks = 64

// clip bounds a string from the TV to n characters.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// setTracks switches subtitle and audio tracks: ids lists every track that
// should be on (none: subtitles off, the default audio stays).
func (h *host) setTracks(ctx context.Context, ids []int64) error {
	h.mu.Lock()
	cc, app, msid := h.cc, h.app, h.msid
	h.mu.Unlock()
	if cc == nil || app == nil || !cc.alive() {
		return &codedErr{"NO_SESSION", "nothing is casting"}
	}
	if len(ids) > 8 {
		return bad("too many tracks")
	}
	if ids == nil {
		ids = []int64{} // the TV wants a list, not null
	}
	_, err := cc.mediaCmd(ctx, app, map[string]any{"type": "EDIT_TRACKS_INFO", "mediaSessionId": msid, "activeTrackIds": ids})
	return err
}

func (h *host) control(ctx context.Context, action string, v float64) error {
	h.mu.Lock()
	cc, app, msid := h.cc, h.app, h.msid
	h.mu.Unlock()
	if cc == nil || app == nil || !cc.alive() {
		return &codedErr{"NO_SESSION", "nothing is casting"}
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return bad("invalid value")
	}
	var job *castJob
	var conv *converter
	if action == "seek" || action == "seekBy" {
		h.mu.Lock()
		m := h.metrics
		if job = h.job; job != nil {
			conv = job.plan.conv
		}
		h.mu.Unlock()
		m.noteSeek()
	}
	// seek moves to position to of the stream as the viewer knows it. In a
	// converted stream the TV counts from where converting began; a position
	// that is not converted (yet) means converting again from there.
	seek := func(to float64) error {
		to = math.Max(to, 0)
		if conv != nil {
			if at := to - conv.start; at < 0 || (at > conv.seconds()-1 && !conv.finished()) {
				return h.seekConverted(job, to)
			}
			to -= conv.start
		}
		_, err := cc.mediaCmd(ctx, app, map[string]any{"type": "SEEK", "mediaSessionId": msid, "currentTime": to})
		return err
	}
	var err error
	switch action {
	case "play", "pause":
		_, err = cc.mediaCmd(ctx, app, map[string]any{"type": strings.ToUpper(action), "mediaSessionId": msid})
	case "seek":
		err = seek(v)
	case "seekBy":
		var raw json.RawMessage
		if raw, err = cc.mediaCmd(ctx, app, map[string]any{"type": "GET_STATUS"}); err == nil {
			var st struct {
				Status []struct {
					CurrentTime float64 `json:"currentTime"`
				} `json:"status"`
			}
			if json.Unmarshal(raw, &st) != nil || len(st.Status) == 0 {
				return &codedErr{"DEVICE", "no playback position"}
			}
			now := st.Status[0].CurrentTime
			if conv != nil {
				now += conv.start
			}
			err = seek(now + v)
		}
	case "volume":
		_, err = cc.request(ctx, nsReceiver, receiverID, map[string]any{"type": "SET_VOLUME", "volume": map[string]any{"level": math.Min(math.Max(v, 0), 1)}})
	case "stop":
		_, _ = cc.request(ctx, nsReceiver, receiverID, map[string]any{"type": "STOP", "sessionId": app.sessionID})
		h.mu.Lock()
		h.app, h.job = nil, nil
		h.mu.Unlock()
		h.proxyDo(func(p *proxy) { p.keepOnly(nil) }) // revoke the proxy immediately
		h.awake.release()
	default:
		return bad("unknown action")
	}
	return err
}

func (h *host) shutdown() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	if h.cc != nil {
		h.cc.Close()
	}
	if h.prox != nil {
		h.prox.Close()
	}
	h.awake.release()
	removeConvRoot()
}

// seekConverted moves a converted stream to a position that is not converted
// yet (or lies before where converting began): ffmpeg starts again from
// there and the TV loads the new stream. That takes a few seconds, so it
// happens in the background; the popup is told the stream is loading.
func (h *host) seekConverted(job *castJob, to float64) error {
	h.mu.Lock()
	if h.job != job || job.switching {
		h.mu.Unlock()
		return nil // already on its way somewhere
	}
	job.switching = true
	total := job.plan.conv.total
	h.mu.Unlock()
	if total > 10 && to > total-5 {
		to = total - 5 // the last seconds, not past the end
	}
	ev := map[string]any{"type": "media", "state": "BUFFERING", "currentTime": to, "idleReason": ""}
	if total > 0 {
		ev["duration"] = total
	}
	h.emit(ev)
	go func() {
		h.castMu.Lock()
		defer h.castMu.Unlock()
		h.mu.Lock()
		cc, app := h.cc, h.app
		current := h.job == job && !h.closed && cc != nil && app != nil
		if !current {
			job.switching = false
		}
		h.mu.Unlock()
		if !current {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), convReadyWait+loadTimeout)
		defer cancel()
		// The plan is copied: the TV's reports keep reading the old one until
		// the new stream is loaded.
		h.mu.Lock()
		next := *job.plan
		h.mu.Unlock()
		err := h.convert(ctx, &next, to)
		var msid int64
		if err == nil {
			lctx, lcancel := context.WithTimeout(ctx, loadTimeout)
			msid, err = cc.load(lctx, app, next.loadMedia(job.m.Title), 0, true)
			lcancel()
		}
		h.mu.Lock()
		job.switching = false
		if err == nil && h.job == job {
			h.msid, job.plan, job.state = msid, &next, ""
		}
		current = h.job == job
		h.mu.Unlock()
		if err != nil && current {
			// The stream that played is gone with its converter.
			h.emit(map[string]any{"type": "media", "state": "IDLE", "idleReason": "ERROR", "currentTime": to,
				"hint": "Converting from that position did not work: " + err.Error()})
		}
	}()
	return nil
}
