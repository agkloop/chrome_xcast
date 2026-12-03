package main

import (
	"encoding/binary"
	"errors"
)

// streamInfo is what the popup shows about a stream, and what decides whether
// its sound has to be converted. Every value comes from the site's bytes:
// numbers are bounded here, names are picked from fixed lists, nothing is
// passed on as the site wrote it.
type streamInfo struct {
	Kind       string  `json:"kind"`
	Container  string  `json:"container,omitempty"`
	Live       bool    `json:"live,omitempty"`
	Width      int     `json:"width,omitempty"`
	Height     int     `json:"height,omitempty"`
	Heights    []int   `json:"heights,omitempty"` // adaptive streams: every quality on offer
	VideoCodec string  `json:"videoCodec,omitempty"`
	AudioCodec string  `json:"audioCodec,omitempty"`
	Channels   int     `json:"channels,omitempty"`
	Duration   float64 `json:"duration,omitempty"`
	Size       int64   `json:"size,omitempty"`
	Bitrate    int64   `json:"bitrate,omitempty"`
	Convert    string  `json:"convert,omitempty"` // "audio": sound this TV's player refuses
	FFmpeg     bool    `json:"ffmpeg"`
	Converted  bool    `json:"converted,omitempty"`
}

// needsAudioConvert: the Cast player on many TVs stops with an error on AAC
// with more than two channels. Dolby Digital with the same channels plays.
func (si *streamInfo) needsAudioConvert() bool {
	return si != nil && si.AudioCodec == "aac" && si.Channels > 2
}

// MP4 is read through ranges: a few kilobytes at the start, and a few more
// wherever the next track begins. The sample tables in between (megabytes for
// a film) are never fetched.
const (
	mp4First   = 64 << 10
	mp4Block   = 16 << 10
	mp4Fetches = 12
	mp4Boxes   = 256 // boxes looked at, in all
)

var errMP4 = errors.New("not a readable MP4")

// mp4Source reads n bytes at off. Short answers are fine at the end of the
// file; an answer longer than asked is cut.
type mp4Source func(off int64, n int) ([]byte, error)

type mp4Reader struct {
	src     mp4Source
	chunks  []mp4Chunk
	fetches int
	boxes   int
}

type mp4Chunk struct {
	off  int64
	data []byte
}

// at returns the n bytes at off, or fewer if the file ends there.
func (r *mp4Reader) at(off int64, n int) ([]byte, error) {
	if off < 0 || n <= 0 || n > mp4Block {
		return nil, errMP4
	}
	for _, c := range r.chunks {
		if off >= c.off && off+int64(n) <= c.off+int64(len(c.data)) {
			return c.data[off-c.off : off-c.off+int64(n)], nil
		}
	}
	if r.fetches >= mp4Fetches {
		return nil, errMP4
	}
	r.fetches++
	want := mp4Block
	if len(r.chunks) == 0 {
		want = mp4First
	}
	data, err := r.src(off, want)
	if err != nil {
		return nil, err
	}
	if len(data) > want {
		data = data[:want]
	}
	r.chunks = append(r.chunks, mp4Chunk{off, data})
	if len(data) < n {
		n = len(data)
	}
	return data[:n], nil
}

type mp4Box struct {
	typ       string
	body, end int64
}

// children lists the boxes between start and end (end < 0: to the end of the
// file, for the top level). It stops quietly at anything malformed.
func (r *mp4Reader) children(start, end int64, fn func(mp4Box) (more bool)) {
	for pos := start; end < 0 || pos+8 <= end; {
		if r.boxes++; r.boxes > mp4Boxes {
			return
		}
		h, err := r.at(pos, 16)
		if err != nil || len(h) < 8 {
			return
		}
		size, hdr := int64(binary.BigEndian.Uint32(h)), int64(8)
		switch {
		case size == 1:
			if len(h) < 16 {
				return
			}
			u := binary.BigEndian.Uint64(h[8:])
			if u > 1<<62 {
				return
			}
			size, hdr = int64(u), 16
		case size == 0:
			if end < 0 {
				return // the last box of the file; nothing we need is in it
			}
			size = end - pos
		}
		if size < hdr || (end >= 0 && pos+size > end) {
			return
		}
		if !fn(mp4Box{typ: string(h[4:8]), body: pos + hdr, end: pos + size}) {
			return
		}
		pos += size
	}
}

// find returns the first child of that type.
func (r *mp4Reader) find(in mp4Box, typ string) (out mp4Box, ok bool) {
	r.children(in.body, in.end, func(b mp4Box) bool {
		if b.typ == typ {
			out, ok = b, true
		}
		return !ok
	})
	return
}

// mp4Details reads resolution, codecs, channels and duration of an MP4 (or
// MOV) file: the first video and the first audio track, which is what a TV
// plays.
func mp4Details(src mp4Source) (*streamInfo, error) {
	r := &mp4Reader{src: src}
	var moov mp4Box
	seen, found := false, false
	r.children(0, -1, func(b mp4Box) bool {
		switch b.typ {
		case "ftyp", "styp", "free", "skip", "wide", "mdat", "moof", "sidx", "uuid", "pnot", "meta":
			seen = true
		case "moov":
			moov, found = b, true
		default:
			if !seen {
				return false // does not start like an MP4
			}
		}
		return !found
	})
	if !found {
		return nil, errMP4
	}
	si := &streamInfo{Kind: "file", Container: "mp4"}
	r.children(moov.body, moov.end, func(b mp4Box) bool {
		switch b.typ {
		case "mvhd":
			si.Duration = r.clock(b)
		case "trak":
			r.track(b, si)
		}
		return si.VideoCodec == "" || si.AudioCodec == ""
	})
	if si.VideoCodec == "" && si.AudioCodec == "" {
		return nil, errMP4
	}
	return si, nil
}

// clock reads the duration in seconds from an mvhd or mdhd box.
func (r *mp4Reader) clock(b mp4Box) float64 {
	h, err := r.at(b.body, 32)
	if err != nil || len(h) < 20 {
		return 0
	}
	var scale uint32
	var dur uint64
	if h[0] == 1 {
		if len(h) < 32 {
			return 0
		}
		scale, dur = binary.BigEndian.Uint32(h[20:]), binary.BigEndian.Uint64(h[24:])
	} else {
		scale, dur = binary.BigEndian.Uint32(h[12:]), uint64(binary.BigEndian.Uint32(h[16:]))
		if dur == 1<<32-1 {
			dur = 0 // "unknown"
		}
	}
	d := float64(dur) / float64(max(scale, 1))
	if scale == 0 || d > 1e7 {
		return 0
	}
	return d
}

func (r *mp4Reader) track(trak mp4Box, si *streamInfo) {
	mdia, ok := r.find(trak, "mdia")
	if !ok {
		return
	}
	hdlr, ok := r.find(mdia, "hdlr")
	if !ok {
		return
	}
	h, err := r.at(hdlr.body, 12)
	if err != nil || len(h) < 12 {
		return
	}
	kind := string(h[8:12])
	if (kind != "vide" || si.VideoCodec != "") && (kind != "soun" || si.AudioCodec != "") {
		return
	}
	minf, ok := r.find(mdia, "minf")
	if !ok {
		return
	}
	stbl, ok := r.find(minf, "stbl")
	if !ok {
		return
	}
	stsd, ok := r.find(stbl, "stsd")
	if !ok || stsd.end-stsd.body < 16 {
		return
	}
	// The first sample entry: 8 bytes of stsd header, then a box.
	e, err := r.at(stsd.body+8, int(min(stsd.end-stsd.body-8, 2048)))
	if err != nil || len(e) < 8 {
		return
	}
	if n := int(binary.BigEndian.Uint32(e)); n >= 8 && n < len(e) {
		e = e[:n]
	}
	format, body := string(e[4:8]), e[8:]
	if kind == "vide" {
		si.VideoCodec = videoCodecs[format]
		if si.VideoCodec == "" {
			si.VideoCodec = "other"
		}
		if len(body) >= 28 {
			w, ht := int(binary.BigEndian.Uint16(body[24:])), int(binary.BigEndian.Uint16(body[26:]))
			if w > 0 && ht > 0 {
				si.Width, si.Height = w, ht
			}
		}
		return
	}
	si.AudioCodec = audioCodecs[format]
	if si.AudioCodec == "" {
		si.AudioCodec = "other"
	}
	if len(body) >= 18 {
		si.Channels = int(binary.BigEndian.Uint16(body[16:]))
	}
	switch format {
	case "mp4a":
		if oti, ch, ok := esdsInfo(body); ok {
			if c := mp4aCodecs[oti]; c != "" {
				si.AudioCodec = c
			}
			if si.AudioCodec == "aac" && ch > si.Channels {
				si.Channels = ch
			}
		}
	case "ac-3":
		if d := after(body, "dac3"); len(d) >= 2 {
			// fscod 2, bsid 5, bsmod 3, acmod 3, lfeon 1
			si.Channels = acmodChannels[d[1]>>3&7] + int(d[1]>>2&1)
		}
	case "ec-3":
		if d := after(body, "dec3"); len(d) >= 5 {
			// data_rate 13, num_ind_sub 3; then fscod 2, bsid 5, reserved 1,
			// asvc 1, bsmod 3, acmod 3, lfeon 1
			si.Channels = acmodChannels[d[3]>>1&7] + int(d[3]&1)
		}
	}
	if si.Channels < 0 || si.Channels > 64 {
		si.Channels = 0
	}
}

var (
	videoCodecs = map[string]string{
		"avc1": "h264", "avc3": "h264", "hvc1": "hevc", "hev1": "hevc", "dvh1": "hevc", "dvhe": "hevc",
		"av01": "av1", "vp09": "vp9", "vp08": "vp8", "mp4v": "mpeg4", "encv": "encrypted",
	}
	audioCodecs = map[string]string{
		"mp4a": "aac", "ac-3": "ac3", "ec-3": "eac3", "Opus": "opus", "fLaC": "flac", ".mp3": "mp3",
		"alac": "alac", "enca": "encrypted",
	}
	// What an mp4a entry really holds, by its object type.
	mp4aCodecs    = map[byte]string{0x40: "aac", 0x66: "aac", 0x67: "aac", 0x68: "aac", 0x69: "mp3", 0x6b: "mp3", 0xa5: "ac3", 0xa6: "eac3"}
	acmodChannels = [8]int{2, 1, 2, 3, 3, 4, 4, 5}
	// AAC channel configurations 0 to 7; 0 means "described elsewhere".
	aacChannels = [8]int{0, 1, 2, 3, 4, 5, 6, 8}
)

// after returns what follows the first occurrence of a box type in b: enough
// to find a child box wherever a writer nested it (QuickTime wraps esds in
// another box).
func after(b []byte, typ string) []byte {
	for i := 0; i+4 <= len(b); i++ {
		if string(b[i:i+4]) == typ {
			return b[i+4:]
		}
	}
	return nil
}

// esdsInfo reads the object type and, for AAC, the channel count from the
// decoder configuration of an mp4a sample entry.
func esdsInfo(entry []byte) (oti byte, channels int, ok bool) {
	b := after(entry, "esds")
	if len(b) < 4 {
		return 0, 0, false
	}
	b = b[4:] // version and flags
	// descriptor: tag, length (1 to 4 bytes, 7 bits each), body
	next := func() (tag byte, body []byte, ok bool) {
		if len(b) < 2 {
			return 0, nil, false
		}
		tag, b = b[0], b[1:]
		n := 0
		for i := 0; i < 4 && len(b) > 0; i++ {
			c := b[0]
			b = b[1:]
			n = n<<7 | int(c&0x7f)
			if c&0x80 == 0 {
				break
			}
		}
		if n > len(b) {
			n = len(b)
		}
		return tag, b[:n], true
	}
	tag, es, good := next()
	if !good || tag != 0x03 || len(es) < 3 {
		return 0, 0, false
	}
	flags := es[2]
	b = es[3:]
	if flags&0x80 != 0 && len(b) >= 2 { // depends on another stream
		b = b[2:]
	}
	if flags&0x40 != 0 && len(b) >= 1 { // a URL
		b = b[min(1+int(b[0]), len(b)):]
	}
	if flags&0x20 != 0 && len(b) >= 2 { // a clock reference
		b = b[2:]
	}
	tag, dc, good := next()
	if !good || tag != 0x04 || len(dc) < 13 {
		return 0, 0, false
	}
	oti = dc[0]
	b = dc[13:]
	tag, asc, good := next()
	if !good || tag != 0x05 || len(asc) < 2 {
		return oti, 0, true
	}
	// AudioSpecificConfig: object type 5 bits (31: 6 more), sampling index 4
	// bits (15: 24 more), channel configuration 4 bits.
	bit := 0
	read := func(n int) (v int) {
		for ; n > 0; n-- {
			v <<= 1
			if bit/8 < len(asc) && asc[bit/8]>>(7-bit%8)&1 == 1 {
				v |= 1
			}
			bit++
		}
		return v
	}
	if read(5) == 31 {
		read(6)
	}
	if read(4) == 15 {
		read(24)
	}
	if cfg := read(4); cfg < len(aacChannels) {
		channels = aacChannels[cfg]
	}
	return oti, channels, true
}
