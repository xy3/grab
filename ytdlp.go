package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// videoInfo is the sliver of yt-dlp's -J output this app actually uses.
type videoInfo struct {
	Title      string  `json:"title"`
	Thumbnail  string  `json:"thumbnail"`
	Duration   float64 `json:"duration"`
	LiveStatus string  `json:"live_status"` // not_live | is_live | is_upcoming | was_live | post_live
}

// allowedHosts restricts this tool to YouTube specifically, even though
// yt-dlp itself understands hundreds of sites. Without this check, /api/info
// would be a generic "fetch any URL server-side" endpoint — including
// internal/private addresses via yt-dlp's generic extractor, which is an
// SSRF door this app has no reason to leave open.
var allowedHosts = map[string]bool{
	"youtube.com":       true,
	"www.youtube.com":   true,
	"m.youtube.com":     true,
	"music.youtube.com": true,
	"youtu.be":          true,
	"www.youtu.be":      true,
}

func validateYouTubeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("not a valid URL")
	}
	if !allowedHosts[strings.ToLower(u.Hostname())] {
		return "", fmt.Errorf("only youtube.com / youtu.be URLs are supported")
	}
	return raw, nil
}

// timestampRE accepts the handful of shapes a person types for a clip
// boundary: seconds, mm:ss, or h:mm:ss.
var timestampRE = regexp.MustCompile(`^\d{1,3}(:\d{2}){0,2}$`)

func validTimestamp(s string) bool {
	return s == "" || timestampRE.MatchString(s)
}

func fetchInfo(ctx context.Context, videoURL string) (*videoInfo, error) {
	cmd := exec.CommandContext(ctx, "yt-dlp",
		"-J", "--no-warnings", "--no-playlist", "--no-progress", videoURL)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("yt-dlp: %s", tail(stderr.String(), 4))
	}
	var info videoInfo
	if err := json.Unmarshal(stdout.Bytes(), &info); err != nil {
		return nil, fmt.Errorf("yt-dlp returned unexpected output: %w", err)
	}
	if info.LiveStatus == "" {
		info.LiveStatus = "not_live"
	}
	return &info, nil
}

// buildArgs assembles the yt-dlp command line for one job. outTmpl controls
// where the output lands; the caller picks the file back up by extension.
func buildArgs(j *job, outTmpl string) []string {
	args := []string{"--no-warnings", "--newline", "--no-playlist", "-o", outTmpl}

	switch j.Format {
	case "mp3":
		args = append(args, "-x", "--audio-format", "mp3", "--audio-quality", "0", "--embed-metadata")
	default: // "mp4"
		args = append(args, "-f", "bv*+ba/b", "--merge-output-format", "mp4", "--embed-metadata")
	}

	if j.LiveStatus == "is_live" {
		// Replays from the start of the broadcast instead of joining at the
		// live edge, which is what makes picking an earlier section of an
		// in-progress stream possible at all.
		args = append(args, "--live-from-start")
	}

	if j.Start != "" || j.End != "" {
		start := j.Start
		if start == "" {
			start = "0"
		}
		end := j.End
		if end == "" {
			end = "inf"
		}
		args = append(args, "--download-sections", fmt.Sprintf("*%s-%s", start, end),
			"--force-keyframes-at-cuts")
	}

	args = append(args, j.URL)
	return args
}

// tail returns the last n non-empty lines of s, for putting a usable error
// message in front of a user instead of yt-dlp's full, verbose stderr.
func tail(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

// explainFailure turns yt-dlp's raw output into something a user can act on.
// The one case worth naming specifically: clipping a currently-live stream
// fails whenever YouTube is serving it over its newer SABR protocol, which
// yt-dlp's --download-sections doesn't support yet (tracked upstream, not
// fixable from here — every alternative player client was tried against a
// real live stream while building this and none currently avoid it). The
// raw yt-dlp line ("This format cannot be partially downloaded") means
// nothing out of context, so replace it with the actual situation and the
// two things that do work instead.
func explainFailure(output string, j *job) string {
	if strings.Contains(output, "cannot be partially downloaded") && j.LiveStatus == "is_live" {
		return "YouTube is serving this stream in a format that can't be clipped " +
			"while it's still live (an upstream yt-dlp/YouTube limitation, not " +
			"something this app can work around). Leave start/end blank to " +
			"capture the whole broadcast so far instead, or wait until it ends " +
			"and clip it normally then."
	}
	return tail(output, 4)
}

const infoTimeout = 20 * time.Second
