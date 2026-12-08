package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxHeights  = 12
	detailsTTL  = 10 * time.Minute
	detailsMax  = 32
	detailsWait = 6 * time.Second // never holds a cast up for longer
)

// codecName maps an RFC 6381 codec string ("avc1.640028", "mp4a.40.2") to the
// short names of streamInfo. Unknown ones are not passed on.
func codecName(c string) (name string, video bool) {
	c = strings.ToLower(strings.TrimSpace(c))
	switch {
	case strings.HasPrefix(c, "avc"):
		return "h264", true
	case strings.HasPrefix(c, "hvc"), strings.HasPrefix(c, "hev"), strings.HasPrefix(c, "dvh"):
		return "hevc", true
	case strings.HasPrefix(c, "av01"):
		return "av1", true
	case strings.HasPrefix(c, "vp09"), c == "vp9":
		return "vp9", true
	case strings.HasPrefix(c, "vp08"), c == "vp8":
		return "vp8", true
	case c == "mp4a.40.34", c == "mp4a.69", c == "mp4a.6b":
		return "mp3", false
	case c == "mp4a.a5", strings.HasPrefix(c, "ac-3"):
		return "ac3", false
	case c == "mp4a.a6", strings.HasPrefix(c, "ec-3"):
		return "eac3", false
	case strings.HasPrefix(c, "mp4a"):
		return "aac", false
	case strings.HasPrefix(c, "opus"):
		return "opus", false
	case strings.HasPrefix(c, "flac"):
		return "flac", false
	}
	return "", false
}

func (si *streamInfo) addCodecs(list string) {
	for _, c := range strings.Split(list, ",") {
		switch name, video := codecName(c); {
		case name == "":
		case video && si.VideoCodec == "":
			si.VideoCodec = name
		case !video && si.AudioCodec == "":
			si.AudioCodec = name
		}
	}
}

// addQuality notes one quality an adaptive stream offers. The best one is
// what width, height and bitrate describe.
func (si *streamInfo) addQuality(w, h int, bitrate int64) {
	if h <= 0 || h > 1<<15 || w < 0 || w > 1<<16 {
		return
	}
	if h > si.Height {
		si.Width, si.Height = w, h
		if bitrate > 0 && bitrate < 1<<40 {
			si.Bitrate = bitrate
		}
	}
	for _, have := range si.Heights {
		if have == h {
			return
		}
	}
	si.Heights = append(si.Heights, h)
	sort.Sort(sort.Reverse(sort.IntSlice(si.Heights)))
	if len(si.Heights) > maxHeights {
		si.Heights = si.Heights[:maxHeights]
	}
}

var hlsRes = regexp.MustCompile(`^(\d{1,5})[xX](\d{1,5})$`)

// hlsDetails reads what a playlist says about itself: the qualities and
// codecs of a master playlist, or the length of a media playlist.
func hlsDetails(body []byte, si *streamInfo) {
	total, ended := 0.0, false
	eachLine(body, func(raw []byte) bool {
		line := string(bytes.TrimSpace(raw))
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			var w, h int
			var bw int64
			for _, m := range hlsAttr.FindAllStringSubmatch(line[len("#EXT-X-STREAM-INF:"):], 32) {
				v := strings.Trim(m[2], `"`)
				switch m[1] {
				case "RESOLUTION":
					if r := hlsRes.FindStringSubmatch(v); r != nil {
						w, _ = strconv.Atoi(r[1])
						h, _ = strconv.Atoi(r[2])
					}
				case "BANDWIDTH":
					bw, _ = strconv.ParseInt(v, 10, 64)
				case "CODECS":
					si.addCodecs(v)
				}
			}
			si.addQuality(w, h, bw)
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			audio, ch := false, 0
			for _, m := range hlsAttr.FindAllStringSubmatch(line[len("#EXT-X-MEDIA:"):], 32) {
				v := strings.Trim(m[2], `"`)
				switch m[1] {
				case "TYPE":
					audio = v == "AUDIO"
				case "CHANNELS":
					n, _, _ := strings.Cut(v, "/")
					ch, _ = strconv.Atoi(n)
				}
			}
			if audio && ch > si.Channels && ch <= 64 {
				si.Channels = ch
			}
		case strings.HasPrefix(line, "#EXTINF:"):
			n, _, _ := strings.Cut(line[len("#EXTINF:"):], ",")
			if d, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil && d > 0 && d < 1e5 {
				total += d
			}
		case strings.HasPrefix(line, "#EXT-X-ENDLIST"):
			ended = true
		}
		return true
	})
	if ended && total > 0 && total < 1e7 {
		si.Duration = total
	}
}

var isoDuration = regexp.MustCompile(`^PT(?:(\d{1,4})H)?(?:(\d{1,5})M)?(?:(\d{1,7}(?:\.\d{1,6})?)S)?$`)

// dashDetails reads the qualities, codecs and length a DASH manifest states.
func dashDetails(body []byte, si *streamInfo) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.Strict = false
	setCodecs := ""
	for n := 0; n < 20000; n++ {
		tok, err := dec.Token()
		if err != nil {
			return
		}
		el, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		attr := func(name string) string {
			for _, a := range el.Attr {
				if a.Name.Local == name {
					return a.Value
				}
			}
			return ""
		}
		switch el.Name.Local {
		case "MPD":
			if m := isoDuration.FindStringSubmatch(attr("mediaPresentationDuration")); m != nil {
				h, _ := strconv.ParseFloat(m[1], 64)
				mi, _ := strconv.ParseFloat(m[2], 64)
				s, _ := strconv.ParseFloat(m[3], 64)
				if d := h*3600 + mi*60 + s; d > 0 && d < 1e7 {
					si.Duration = d
				}
			}
		case "AdaptationSet":
			setCodecs = attr("codecs")
			si.addCodecs(setCodecs)
		case "Representation":
			si.addCodecs(attr("codecs"))
			w, _ := strconv.Atoi(attr("width"))
			h, _ := strconv.Atoi(attr("height"))
			bw, _ := strconv.ParseInt(attr("bandwidth"), 10, 64)
			si.addQuality(w, h, bw)
		case "AudioChannelConfiguration":
			if ch, err := strconv.Atoi(attr("value")); err == nil && ch > si.Channels && ch <= 64 {
				si.Channels = ch
			}
		}
	}
}

// fileDetails reads an MP4's details from the site with a few small range
// requests. Anything that goes wrong means "not known": the cast goes on.
func (up *upstream) fileDetails(ctx context.Context, raw string, creds bool) *streamInfo {
	var size int64
	si, err := mp4Details(func(off int64, n int) ([]byte, error) {
		hdr := http.Header{"Range": {"bytes=" + strconv.FormatInt(off, 10) + "-" + strconv.FormatInt(off+int64(n)-1, 10)}}
		resp, err := up.get(ctx, http.MethodGet, raw, hdr, creds)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusPartialContent:
			// "bytes 0-65535/426246908"
			if _, total, ok := strings.Cut(resp.Header.Get("Content-Range"), "/"); ok {
				if t, err := strconv.ParseInt(strings.TrimSpace(total), 10, 64); err == nil && t > 0 {
					size = t
				}
			}
		case resp.StatusCode == http.StatusOK && off == 0:
			size = max(resp.ContentLength, 0) // no ranges here: the start is all we get
		default:
			return nil, errMP4
		}
		return io.ReadAll(io.LimitReader(resp.Body, int64(n)))
	})
	if err != nil {
		return nil
	}
	si.setSize(size)
	return si
}

// localDetails does the same for a file on this computer.
func localDetails(file string) *streamInfo {
	f, err := os.Open(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	si, err := mp4Details(func(off int64, n int) ([]byte, error) {
		b := make([]byte, n)
		got, err := f.ReadAt(b, off)
		if got == 0 && err != nil {
			return nil, err
		}
		return b[:got], nil
	})
	if err != nil {
		return nil
	}
	if st, err := f.Stat(); err == nil {
		si.setSize(st.Size())
	}
	return si
}

func (si *streamInfo) setSize(size int64) {
	if size <= 0 {
		return
	}
	si.Size = size
	if si.Duration > 1 {
		si.Bitrate = int64(float64(size) * 8 / si.Duration)
	}
}

var containers = map[string]string{
	ctHLS: "hls", ctDASH: "dash", "video/mp4": "mp4", "audio/mp4": "mp4", "video/webm": "webm", "audio/mpeg": "mp3",
}

// detailCache keeps what was learnt about a stream between the popup asking
// and the cast that follows, so the site is not asked twice. Keyed by address,
// in memory only, small.
type detailCache struct {
	mu sync.Mutex
	m  map[string]detailEntry
}

type detailEntry struct {
	si streamInfo
	at time.Time
}

func (c *detailCache) get(key string) *streamInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || time.Since(e.at) > detailsTTL {
		delete(c.m, key)
		return nil
	}
	si := e.si
	si.Heights = append([]int(nil), si.Heights...)
	return &si
}

func (c *detailCache) put(key string, si *streamInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]detailEntry{}
	}
	if _, had := c.m[key]; !had && len(c.m) >= detailsMax {
		oldest := ""
		for k, e := range c.m {
			if oldest == "" || e.at.Before(c.m[oldest].at) {
				oldest = k
			}
		}
		delete(c.m, oldest)
	}
	e := detailEntry{si: *si, at: time.Now()}
	e.si.Heights = append([]int(nil), si.Heights...)
	c.m[key] = e
}

// describe puts together what is known about a stream that was just probed.
func (h *host) describe(ctx context.Context, up *upstream, raw string, info *mediaInfo, creds bool) *streamInfo {
	si := h.details.get(raw)
	if si == nil {
		d := info.det
		si = &d
		si.Kind, si.Live, si.Container = info.kind, info.live, containers[info.contentType]
		if info.kind == "file" && si.Container == "mp4" && up != nil {
			dctx, cancel := context.WithTimeout(ctx, detailsWait)
			d := up.fileDetails(dctx, raw, creds)
			cancel()
			if d == nil {
				// Not remembered: the next question may get an answer.
				si.FFmpeg = ffmpegPath() != ""
				return si
			}
			si = d
		}
		// A playlist rarely says how many channels the sound has, and never
		// when sound and picture share a segment. The first segment does.
		if info.kind == "hls" && !info.live && !info.fmp4 && info.firstSeg != "" && up != nil &&
			si.Channels == 0 && (si.AudioCodec == "" || si.AudioCodec == "aac") {
			dctx, cancel := context.WithTimeout(ctx, detailsWait)
			n, ok := up.tsChannels(dctx, info.firstSeg, creds)
			cancel()
			if !ok {
				si.FFmpeg = ffmpegPath() != ""
				return si // not remembered either
			}
			if n > 0 {
				si.AudioCodec, si.Channels = "aac", n
			}
		}
		h.details.put(raw, si)
	}
	si.FFmpeg = ffmpegPath() != ""
	si.Convert = ""
	if si.needsAudioConvert() {
		si.Convert = "audio"
	}
	return si
}
