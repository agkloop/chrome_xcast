# How XCast works

The [README](../README.md#how-it-works) has the diagrams; this is the long form.

1. The popup reads the page's `<video>` elements and resource timing entries to find the real `.m3u8`, `.mpd` or `.mp4` URL. MSE players only expose `blob:` URLs, so the timing entries are what find their manifests. A URL counts as video by its path or, where Chrome exposes it, by its response type; never by its query string. Open shadow roots are searched for `<video>` too, and while the popup is open it keeps looking for about 30 seconds, since many players only fetch the stream once you press play.
2. The helper does two things in parallel:
   - connects to the TV, checks its identity, and starts the Default Media Receiver. For a TV you have cast to before, the connection and the identity check are already done when you press Cast: the popup asks for them as soon as it opens with that TV picked. Nothing is started on the TV at that point, so it does not wake up;
   - probes the stream, both the way the TV would fetch it and the way your browser would.
3. If the TV can fetch the stream directly, it does, and your computer is not involved in playback. This is **direct** mode.
4. If the stream fails the TV's checks (CORS, Referer, cookies), the helper relays it through a LAN proxy. This is **proxy** mode. The proxy streams bytes through without transcoding and rewrites HLS and DASH manifests so segment requests also go through it. The playlists the probe in step 2 has just read are what the TV gets first, rewritten like any other, so the site is not asked for them twice and the first picture comes two round trips sooner. It reads ahead of the TV: the next four segments of each HLS playlist, two at a time (64 MB cap, dropped when the TV seeks or switches quality), and up to 16 MB of any other body it streams (four at a time). It retries a failed upstream request once. Some sites disguise an HLS stream: playlists named `.txt`, segments named `.html`, `.png` or `.txt` and served with the Content-Type of that name, sometimes behind a few bytes of a picture. A TV's player goes by name and type, asks the relay what a segment is, and gives up on `text/plain`. So the relay looks at how a body begins and, when it is an MPEG transport stream or an MP4 fragment, says so in place of the site's label (a body that begins as a page is still refused). A segment named that way also gets a `.ts` or `.m4s` name in the playlist the TV reads. Such a stream is not tried directly first, since that can only fail. While it relays, the helper holds macOS's "prevent idle sleep" assertion (through `/usr/bin/caffeinate`), until 30 minutes into a pause.
5. If a direct load fails on the TV, the helper retries once through the proxy. The same happens when the TV accepts the stream and then stops with an error within 20 seconds: the popup is not told of that error unless the second try fails too.
6. A cast that is already playing keeps its proxy session until the new cast has actually started. If the control connection to the TV drops, the helper reconnects (after 1, 3 and 8 seconds) and rejoins the running player. Only when that fails does it revoke the proxy and report a disconnect.


7. **What the stream is.** While planning the cast (and earlier, when the popup lists a stream), the helper reads the stream's details: from an HLS master playlist or DASH manifest the qualities and codecs it states; from an MP4 the resolution, codecs, channel count and length, by walking the file's boxes with range requests. Only headers are fetched: about 64 KB at the start and 16 KB where each further track begins, never the sample tables or the media in between. An index at the end of the file is found the same way. The details are remembered for ten minutes so the cast does not ask again. When the popup asks, no cookies are sent and addresses on the local network are refused.
8. **Sound conversion.** AAC with more than two channels is what many TVs' Cast players refuse. An MP4 file says how many channels it has in its header. An HLS stream usually does not: when its playlists leave it out, the helper reads the start of the first segment (up to 512 KB of a transport stream) and takes the count from the first AAC frame. For HLS, `ffmpeg` reads the stream's best variant through the relay (`-f hls`; the master only when the sound is a rendition of its own). If `ffmpeg` is installed and the cast is not forced to Direct, the helper starts it with a fixed argument list: read the video from the relay (this computer's own address may read the session's source, and nothing else), copy the picture, re-encode the sound to AC-3, write HLS segments into `data/conv/`. The TV plays that playlist while it grows. Two things need care there. A player joins a growing playlist at its newest end, so the helper adds `#EXT-X-START:TIME-OFFSET=0` and loads with an explicit position of zero. And the TV counts time from where converting began, so the helper adds that offset to every position it reports, reports the file's real length, and translates seeks: inside what is converted, an ordinary seek; outside, `ffmpeg` starts again from the target and the TV loads the new stream. A stream that begins mid-film begins at the key frame before the position asked for, a few seconds earlier: the copied picture can begin nowhere else, so the sound is made to begin there too (`-noaccurate_seek`; cut at the exact position instead, it began seconds after the picture and played out of step with it). A second, one-line output of the same `ffmpeg` run names that key frame's time, which is what the helper counts from. Everything written is deleted when the session ends.
9. **Where playback is.** A TV reports only when something changes, and some never report that they are waiting for data. While something plays the helper asks every two seconds. If the TV says PLAYING but its position moved by less than a quarter of the time that passed, the popup is told BUFFERING, and its clock stands still.

## Test status

**Not ready for daily use.** Read this before installing.

- The Go helper builds, passes `go vet`, and passes its 13 tests with the race detector. `govulncheck` reports no known vulnerabilities on a supported toolchain.
- The installer has been run on macOS 26. The sandbox self-test passes, the binary carries a hardened-runtime signature, and the helper refuses a caller that is not the registered extension.
- Tested from the command line against a real Cast device (a Xiaomi Android TV box), from inside the sandbox: discovery, the identity check, a **direct** cast and a **relayed** cast of a public HLS test stream. Both reached `PLAYING` on the TV.
- Tested against the test lab's hotlink-protected stream, speaking the extension's protocol to the installed sandboxed helper: the local-network confirmation gate, the automatic fall-back to relay when the TV's own fetch gets 403, playback on the TV, and pause, seek, play and stop. The lab server's log shows every stream request came from this computer with the site's Referer, none from the TV.
- Also tested against the lab's signed, expiring MP4 link (a plain `<video src="//host/file.mp4?s=…&e=…">`): relayed cast, playback, and a seek that reached the lab server as Range requests.
- Not tested: DASH streams, cookie-protected streams, and reconnect after a real network drop.
- Sound conversion, tested on the same TV box from inside the sandbox with Homebrew's ffmpeg: a 25-second clip and a real 37-minute film (H.264 with 5.1 AAC, from a site that serves about 300 KB/s). Unconverted, both stop with `IDLE/ERROR` right after `PLAYING`. Converted, both play from 0:00 while `ffmpeg` is still writing; a seek inside the converted part is immediate; a seek twenty minutes ahead plays about 12 seconds later; nothing is left in `data/conv/` after Stop. The film's first picture came about 17 seconds after the click, most of it the slow site. `xcast file.mp4` converts the same way. Whether a sound bar decodes the result as surround was not checked by ear. Not tested: HEVC or AV1 pictures (written as fMP4 segments), ffmpeg builds other than Homebrew's, and a full disk.
- The second try through the relay after an early error, and the popup's hint when `ffmpeg` is missing, were seen on the TV with the helper started without `ffmpeg`.
- The extension was loaded into Chrome 153 (a separate throwaway profile, driven over the DevTools pipe). Verified: the manifest is accepted, the ID matches the one the installer was given, the toolbar popup renders without errors, the popup reaches the sandboxed helper through the service worker, and the helper accepts Chrome as the registered caller. The page scanner found the HLS stream on a legal demo page and ignored an unparsable `src` and a fake `?x=.mp4` URL.
- **Blocked at TV discovery from Chrome** until the helper is allowed under System Settings > Privacy & Security > Local Network (entry "xcast-host"; see Known limits for why this repeats after a reinstall). The helper says so in the popup. Until it is allowed, casting from the extension cannot work, so the cast and playback controls have not been tested through Chrome.
- Not tested in Chrome: clicking the toolbar icon by hand (automation cannot grant `activeTab`, so the popup's own scan of the page was not exercised), and every permission prompt.
- The five relay issues from the security review are closed in code, each with the test its entry in [SECURITY-ISSUES.md](../SECURITY-ISSUES.md) asked for. The fix changes how a relayed DASH manifest looks to the TV (single-file entry URL, an inserted `BaseURL`, rewritten templates), and that has only been run against test servers, not a real receiver. Lower-priority points remain open; use XCast only on a network you trust.


## Casting a file from the command line

`xcast movie.mp4` uses the same helper without the browser: it looks for TVs, lists them (those used before first) and asks which one, checks the TV's identity as always, and serves the file to the TV through the LAN proxy under a single-file token, with Range support for seeking. It never picks a TV by itself, not even when it finds only one. It keeps running while the video plays, and reads a few one-letter commands from standard input (`p`, `f`, `b`, `s 1:23:45`, `v 40`, `q`). Nothing is converted: the container has to be one a Cast receiver plays.

Tested: the relay's file path against a test client (whole file, ranges, `HEAD`, forged and foreign tokens), the choice of TV, and the installed command's sandbox (it reads the named file, also through a symlink and with spaces in its path, and is refused any other). Not tested: playing a file on a real TV.

## The test lab

`testlab/` is a local stand-in for a typical embedded-player site, with generated test video:

```sh
testlab/make-media.sh      # once; needs ffmpeg
python3 testlab/server.py  # prints the address to open
```

| Page | Imitates |
|---|---|
| `embed.html` | a player inside a cross-origin HTTPS iframe |
| `protected.html` | a `blob:`-source player whose stream is only served with the site's Referer |
| `mp4.html` | a plain `<video>` with a signed, expiring MP4 link |

`testlab/nm_cast.py <tv-ip> <url> <referer>` casts a URL through the installed helper without the browser.
