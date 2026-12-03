package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Sound the TV's player refuses (AAC with more than two channels) is
// converted while casting: ffmpeg reads the video through this helper's own
// relay, copies the picture as it is, re-encodes only the sound to Dolby
// Digital, and writes an HLS stream into the helper's data folder, which the
// relay serves to the TV.
//
// ffmpeg is a separate program, installed by the user. It is started only when
// a stream needs it, with a fixed argument list (the only variable parts are a
// relay address, a number of seconds and the output folder), an empty
// environment, and inside the helper's own sandbox: it can read and write
// what the helper can, and nothing more.

// ffmpegPath is the converter the installer found (XCAST_FFMPEG), or the one
// on PATH when the helper runs outside its wrapper. Empty: there is none.
// (A variable so that tests can put a stand-in there.)
var ffmpegPath = sync.OnceValue(func() string {
	p, set := os.LookupEnv("XCAST_FFMPEG")
	if !set && os.Getenv("XCAST_DATA") == "" {
		p, _ = exec.LookPath("ffmpeg")
	}
	if !filepath.IsAbs(p) {
		return ""
	}
	if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() || st.Mode()&0o111 == 0 {
		return ""
	}
	return p
})

const (
	convReadyWait = 45 * time.Second
	convSegment   = "4" // seconds, cut at the next key frame
	convPlaylist  = "index.m3u8"
)

var convAddr = regexp.MustCompile(`\[?https?://[^\s\]]+\]?`)

// convFile is every name the relay serves from a converter's folder.
var convFile = regexp.MustCompile(`^(index\.m3u8|init\.mp4|s[0-9]{5}\.(ts|m4s))$`)

type converter struct {
	dir   string  // the folder ffmpeg writes to
	name  string  // random: part of the address the TV is given
	start float64 // where in the source the converted stream begins, seconds
	total float64 // length of the source, seconds (0: unknown)
	fmp4  bool

	cmd    *exec.Cmd
	stderr bytes.Buffer
	done   chan struct{} // closed when ffmpeg is gone
	once   sync.Once
}

// convRoot is this process's folder for converted streams: one per process,
// held with a lock for as long as it is in use, so that another helper (a
// second browser, the command line) can tell an abandoned folder from one in
// use.
var (
	convRootMu   sync.Mutex
	convRootDir  string
	convRootLock *os.File
	convSwept    bool
)

func convRoot() (string, error) {
	convRootMu.Lock()
	defer convRootMu.Unlock()
	if convRootDir != "" {
		return convRootDir, nil
	}
	base := filepath.Join(dataDir(), "conv")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	if !convSwept {
		convSwept = true
		sweepConv(base)
	}
	dir := filepath.Join(base, randomName())
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	convRootDir, convRootLock = dir, lock
	return dir, nil
}

// removeConvRoot deletes this process's folder for converted streams, when
// the helper ends.
func removeConvRoot() {
	convRootMu.Lock()
	defer convRootMu.Unlock()
	if convRootDir != "" {
		convRootLock.Close()
		_ = os.RemoveAll(convRootDir)
		convRootDir, convRootLock = "", nil
	}
}

// sweepConv removes what helpers that are gone left behind (a crash, a power
// cut): any folder whose lock nobody holds.
func sweepConv(base string) {
	entries, _ := os.ReadDir(base)
	for _, e := range entries {
		dir := filepath.Join(base, e.Name())
		lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_RDWR, 0)
		if err != nil {
			if st, serr := os.Stat(dir); serr == nil && time.Since(st.ModTime()) > time.Minute {
				_ = os.RemoveAll(dir) // never got its lock
			}
			continue
		}
		if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			_ = os.RemoveAll(dir)
		}
		lock.Close()
	}
}

func randomName() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// convArgs is the whole command line. input is always an address of this
// helper's relay.
func convArgs(input, dir string, at float64, si *streamInfo) []string {
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error",
		// The relay is plain HTTP on this computer. Nothing a file says can
		// make ffmpeg open anything else.
		"-protocol_whitelist", "http,tcp",
		"-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5"}
	if at > 0 {
		args = append(args, "-ss", strconv.FormatFloat(at, 'f', 3, 64))
	}
	args = append(args, "-i", input,
		"-map", "0:v:0?", "-map", "0:a:0", "-sn", "-dn", "-map_metadata", "-1", "-map_chapters", "-1",
		"-c:v", "copy", "-c:a", "ac3", "-b:a", "448k")
	if si != nil && si.Channels > 6 {
		args = append(args, "-ac", "6") // Dolby Digital carries 5.1 at most
	}
	seg := "s%05d.ts"
	if si != nil && si.VideoCodec != "" && si.VideoCodec != "h264" {
		// Anything newer than H.264 goes into MP4 segments, as TVs expect.
		args = append(args, "-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", "init.mp4")
		seg = "s%05d.m4s"
	}
	return append(args, "-f", "hls", "-hls_time", convSegment, "-hls_init_time", "1",
		"-hls_playlist_type", "event", "-hls_flags", "independent_segments+temp_file",
		"-hls_segment_filename", filepath.Join(dir, seg), filepath.Join(dir, convPlaylist))
}

// startConverter starts ffmpeg on input from position at and waits until the
// first part of the converted stream exists.
func startConverter(ctx context.Context, input string, at float64, si *streamInfo) (*converter, error) {
	bin := ffmpegPath()
	if bin == "" {
		return nil, &codedErr{"CONVERT", "ffmpeg is not installed"}
	}
	root, err := convRoot()
	if err != nil {
		return nil, &codedErr{"CONVERT", "cannot use the data folder for converting"}
	}
	c := &converter{name: randomName(), start: at, done: make(chan struct{})}
	c.dir = filepath.Join(root, c.name)
	if err := os.Mkdir(c.dir, 0o700); err != nil {
		return nil, &codedErr{"CONVERT", "cannot use the data folder for converting"}
	}
	if si != nil {
		c.total = si.Duration
		c.fmp4 = si.VideoCodec != "" && si.VideoCodec != "h264"
	}
	c.cmd = exec.Command(bin, convArgs(input, c.dir, at, si)...)
	c.cmd.Env = []string{"PATH=/usr/bin:/bin"} // no proxies, no library overrides
	c.cmd.Dir = c.dir
	c.cmd.Stderr = &limitedBuffer{b: &c.stderr, max: 4096}
	if err := c.cmd.Start(); err != nil {
		_ = os.RemoveAll(c.dir)
		// An older sandbox profile (install.sh not run again) refuses it.
		return nil, &codedErr{"CONVERT", "cannot start ffmpeg (run ./install.sh again): " + err.Error()}
	}
	go func() {
		_ = c.cmd.Wait()
		close(c.done)
	}()
	wait := time.NewTimer(convReadyWait)
	defer wait.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if c.seconds() > 0 {
			return c, nil
		}
		select {
		case <-c.done:
			if c.seconds() > 0 {
				return c, nil // a very short file: already complete
			}
			// Without the address it read from: that is a relay token.
			msg := cleanLabel(convAddr.ReplaceAllString(lastLine(c.stderr.String()), "the video"), 200)
			c.stop()
			return nil, &codedErr{"CONVERT", "ffmpeg could not convert this video: " + msg}
		case <-ctx.Done():
			c.stop()
			return nil, &codedErr{"CONVERT", "converting did not start in time"}
		case <-wait.C:
			c.stop()
			return nil, &codedErr{"CONVERT", "converting did not start in time"}
		case <-tick.C:
		}
	}
}

// seconds says how much of the stream is converted so far.
func (c *converter) seconds() float64 {
	b, err := os.ReadFile(filepath.Join(c.dir, convPlaylist))
	if err != nil {
		return 0
	}
	total := 0.0
	eachLine(b, func(raw []byte) bool {
		if line := string(bytes.TrimSpace(raw)); strings.HasPrefix(line, "#EXTINF:") {
			n, _, _ := strings.Cut(line[len("#EXTINF:"):], ",")
			if d, err := strconv.ParseFloat(n, 64); err == nil && d > 0 {
				total += d
			}
		}
		return true
	})
	return total
}

func (c *converter) finished() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// stop ends ffmpeg and deletes what it wrote. It returns when that is done
// (a killed ffmpeg is gone at once), so nothing is left behind when the
// helper exits right after.
func (c *converter) stop() {
	c.once.Do(func() {
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		select {
		case <-c.done:
		case <-time.After(2 * time.Second):
		}
		_ = os.RemoveAll(c.dir)
	})
}

// serve answers the TV from the converter's folder: the playlist or one
// segment, by a name from a fixed pattern.
func (c *converter) serve(w http.ResponseWriter, r *http.Request, name string) {
	if !convFile.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	if name == convPlaylist {
		b, err := os.ReadFile(filepath.Join(c.dir, name))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", ctHLS)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(c.playlist(b))
		return
	}
	f, err := os.Open(filepath.Join(c.dir, name))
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
	ct := "video/mp2t"
	if !strings.HasSuffix(name, ".ts") {
		ct = "video/mp4"
	}
	w.Header().Set("Content-Type", ct)
	http.ServeContent(w, r, "", st.ModTime(), f)
}

// playlist is ffmpeg's playlist as the TV gets it. While the stream is still
// being converted a player would join at its newest end, as if it were a live
// broadcast: it is told to begin at the beginning. And if ffmpeg stopped
// before the end, the stream is closed where it stands instead of leaving the
// TV waiting for parts that will never come.
func (c *converter) playlist(b []byte) []byte {
	out := b
	if i := bytes.IndexByte(b, '\n'); i >= 0 && !bytes.Contains(b, []byte("#EXT-X-START")) {
		out = append(append(append([]byte{}, b[:i+1]...), "#EXT-X-START:TIME-OFFSET=0,PRECISE=YES\n"...), b[i+1:]...)
	}
	if c.finished() && !bytes.Contains(out, []byte("#EXT-X-ENDLIST")) {
		out = append(append([]byte{}, out...), "#EXT-X-ENDLIST\n"...)
	}
	return out
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if s == "" {
		return "no reason given"
	}
	return s
}

// limitedBuffer keeps the first max bytes of what a program says.
type limitedBuffer struct {
	mu  sync.Mutex
	b   *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := l.max - l.b.Len(); room > 0 {
		l.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
