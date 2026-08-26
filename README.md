# grab

Paste a YouTube link, get an mp3 or an mp4 back. A small Go server around
`yt-dlp` + `ffmpeg` — a password gate, a job queue with live progress, and
the ability to clip a start/end range out of a video, including (with real
caveats, see below) one that's still broadcasting live.

Single shared password by design: this is a personal tool, not a multi-user
service.

## What it does

Paste a URL, hit fetch. You get the title, thumbnail, and duration back,
plus two buttons: **Download MP3** and **Download MP4**. Optionally trim to
a `start–end` range first (`mm:ss`, `h:mm:ss`, or plain seconds).

Downloads run as background jobs with a live progress bar rather than
blocking the request — even an ordinary video takes real time to fetch and
transcode, and a clip out of a live broadcast can take much longer than
that (more on why below).

Everything is deleted from disk a few hours after it finishes. This isn't
a media library — it's a way to get a file onto your machine.

## Live streams

A stream that's still broadcasting has no finished file to hand back — so
this leans on two things yt-dlp already does:

- **`--live-from-start`** replays the broadcast from its beginning (when the
  platform allows rewinding) instead of joining at the live edge.
- **`--download-sections "*start-end"`** asks it to stop once it has the
  requested range, instead of pulling the whole thing.

Leave the range blank on a live video and it captures the whole broadcast
from the start — this works reliably. Give it both a start *and* an end and
it attempts a clip — this works for some streams and fails for others,
because:

**YouTube has been moving live broadcasts onto a newer protocol (SABR), and
yt-dlp's section-clipping doesn't support it yet.** This is an open upstream
limitation, not something this app can paper over — I confirmed it against
a real live conference stream while building this, and tried forcing five
different yt-dlp player-clients (`tv`, `tv_embedded`, `ios`, `android`,
`mweb`, `web`) to route around it; none currently do, for a stream YouTube
has flagged for SABR. When a clip fails for this reason, the job's error
message says so plainly instead of surfacing yt-dlp's cryptic
`This format cannot be partially downloaded`. The workaround is the same
either way: drop the end time and take the whole thing, or wait for the
stream to end and clip it normally — both are unaffected by this.

A video that `is_upcoming` (hasn't started) is rejected outright.

## Running it

```sh
go build -o grab .
./grab -set-password     # sets the one shared password (prompts, no echo)
./grab                   # 127.0.0.1:8388
./grab -insecure-cookies # local HTTP only — see below
```

Requires `yt-dlp` and `ffmpeg` on `PATH`; it checks for both at startup and
refuses to run without them. Install `ffmpeg` however your system normally
does; for `yt-dlp`, the
[static binary from GitHub releases](https://github.com/yt-dlp/yt-dlp/releases/latest)
tends to age better than a distro package, since YouTube changes things
often enough that you'll want `yt-dlp -U` on a semi-regular basis.

There is **no signup route**. The only way the password gets set is
`-set-password`, run by hand on the machine itself — never over SSH into a
pasted command, and never through anything that logs its input. Run it
again to change the password. It writes one bcrypt hash to
`~/.config/grab/config.json`, mode `0600`:

```json
{
  "password_hash": "$2a$12$..."
}
```

Sessions are an in-memory token map, so restarting the process signs
everyone out — a fine trade against needing a database for one password.
Login attempts are rate-limited per IP.

**`-insecure-cookies`** exists because session cookies are `Secure` by
default and a browser silently drops those over plain HTTP. Without this
flag, signing in over `http://localhost` looks like it works and never
actually sticks. Don't use it in production, i.e. anywhere with real TLS in
front of it.

## Safety notes for anyone self-hosting this

- **`/api/info` and `/api/jobs` only accept `youtube.com` / `youtu.be`
  hosts** (`allowedHosts` in `ytdlp.go`). Without that allowlist, an
  info-lookup endpoint that shells out to yt-dlp is a generic
  fetch-any-URL-server-side primitive — yt-dlp's generic extractor will
  happily hit arbitrary pages, which is an SSRF door worth keeping shut on
  anything with no other network-level access control in front of it.
- At most **2 downloads run concurrently** (`maxConcurrentJobs` in
  `jobs.go`) — tune to your CPU count. An unbounded number of simultaneous
  transcodes is fine right up until it isn't.
- **You are responsible for what you download with this.** It's a thin
  wrapper around a tool that can fetch almost anything on YouTube; whether
  that's fine for a given video is a question this code has no way to
  answer for you.

## Layout

| File | |
| --- | --- |
| `main.go` | Server wiring, embedded static assets, cache-busted asset URLs |
| `config.go` | `~/.config/grab/config.json` load/save |
| `auth.go` | Password check, sessions, rate limiting, `-set-password` |
| `login.go` | The one page that has to work with no JavaScript |
| `ytdlp.go` | URL validation, `yt-dlp -J` info lookup, command building, error explanations |
| `jobs.go` | Job queue, progress parsing, disk cleanup, HTTP handlers |
| `web/` | Frontend: `index.html`, `app.js`, `style.css` |

Go standard library plus `golang.org/x/crypto` (bcrypt) and
`golang.org/x/term` (no-echo password prompt). No database — jobs and
sessions are in-memory, config is one small JSON file.

## Why this instead of an existing self-hosted downloader

There are already good ones — [MeTube](https://github.com/alexta69/metube)
and [yt-dlp-web-ui](https://github.com/marcopeocchi/yt-dlp-web-ui) among
them. Neither quite fit what I wanted:

- **MeTube** is mature and natively installable, but has no clip/trim
  support and no live-stream handling at all.
- **yt-dlp-web-ui** is a native Go binary with built-in auth — closest in
  spirit — but trimming means typing raw yt-dlp flags into a custom-args
  box rather than a start/end field, and it doesn't special-case live
  streams either.
- A third one, [wytui](https://wytui.willuhmjs.com/), has the closest UI to
  what I wanted (a time-range picker for clipping live streams) but ships
  only as a Docker image, and I didn't want to take on a container and an
  unvetted auth story for something this small.

So: a couple hundred lines that does the one thing I actually wanted,
matching how I run everything else — one static binary, one systemd unit,
nothing else to operate.
