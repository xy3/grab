package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type jobStatus string

const (
	statusQueued  jobStatus = "queued"
	statusRunning jobStatus = "running"
	statusDone    jobStatus = "done"
	statusFailed  jobStatus = "failed"
)

// job is a single "turn this URL into a file" request. Its mutex guards the
// fields the worker goroutine updates while handlers concurrently read them
// for status polling.
type job struct {
	ID     string
	URL    string
	Format string // "mp3" | "mp4"
	Start  string
	End    string

	mu         sync.Mutex
	Status     jobStatus
	Progress   float64
	Error      string
	Title      string
	LiveStatus string
	FilePath   string
	CreatedAt  time.Time
}

func (j *job) snapshot() map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	m := map[string]any{
		"id":       j.ID,
		"status":   j.Status,
		"progress": j.Progress,
	}
	if j.Error != "" {
		m["error"] = j.Error
	}
	if j.Status == statusDone {
		m["filename"] = downloadFilename(j.Title, j.Format)
	}
	return m
}

func (j *job) setStatus(s jobStatus) {
	j.mu.Lock()
	j.Status = s
	j.mu.Unlock()
}

func (j *job) setProgress(p float64) {
	j.mu.Lock()
	j.Progress = p
	j.mu.Unlock()
}

func (j *job) fail(msg string) {
	j.mu.Lock()
	j.Status = statusFailed
	j.Error = msg
	j.mu.Unlock()
}

// jobManager tracks in-flight and recently-finished jobs, and caps how many
// yt-dlp processes run at once — this box has 4 cores, and an unbounded
// number of simultaneous transcodes is the kind of thing that's fine right
// up until two people (or one impatient click) prove it isn't.
type jobManager struct {
	mu      sync.Mutex
	jobs    map[string]*job
	dataDir string
	sem     chan struct{}
}

const maxConcurrentJobs = 2

// jobMaxAge bounds a single yt-dlp run (mainly relevant to --live-from-start,
// which can otherwise run for as long as the broadcast does) and how long a
// finished job's file is kept on disk before the sweep reclaims it.
const jobMaxAge = 3 * time.Hour

func newJobManager(dataDir string) *jobManager {
	return &jobManager{
		jobs:    map[string]*job{},
		dataDir: dataDir,
		sem:     make(chan struct{}, maxConcurrentJobs),
	}
}

func (m *jobManager) create(url, format, start, end string) *job {
	id := randomToken()
	j := &job{
		ID:        id,
		URL:       url,
		Format:    format,
		Start:     start,
		End:       end,
		Status:    statusQueued,
		CreatedAt: time.Now(),
	}
	m.mu.Lock()
	m.jobs[id] = j
	m.mu.Unlock()
	go m.run(j)
	return j
}

func (m *jobManager) get(id string) *job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.jobs[id]
}

var progressRE = regexp.MustCompile(`(\d{1,3}(?:\.\d+)?)%`)

func (m *jobManager) run(j *job) {
	m.sem <- struct{}{}
	defer func() { <-m.sem }()

	j.setStatus(statusRunning)

	jobDir := filepath.Join(m.dataDir, j.ID)
	if err := os.MkdirAll(jobDir, 0o700); err != nil {
		j.fail("could not create job directory: " + err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), jobMaxAge)
	defer cancel()

	// Re-check the video's live status right before downloading rather than
	// trusting whatever the client saw when it fetched info — a stream can
	// start or end in the time between "fetch info" and "click download".
	info, err := fetchInfo(ctx, j.URL)
	if err != nil {
		j.fail("couldn't read video info: " + err.Error())
		return
	}
	if info.LiveStatus == "is_upcoming" {
		j.fail("this hasn't started broadcasting yet")
		return
	}
	// A clip needs both ends specified — one-sided still trips the same
	// SABR limitation explainFailure() describes, so there's no point
	// accepting it. No start/end at all means "the whole broadcast so
	// far," which works regardless of that limitation (verified against a
	// real live stream while building this — see README.md).
	if info.LiveStatus == "is_live" && (j.Start == "") != (j.End == "") {
		j.fail("provide both a start and an end time, or leave both blank to capture the whole broadcast so far")
		return
	}
	j.mu.Lock()
	j.Title = info.Title
	j.LiveStatus = info.LiveStatus
	j.mu.Unlock()

	outTmpl := filepath.Join(jobDir, "out.%(ext)s")
	args := buildArgs(j, outTmpl)

	cmd := exec.CommandContext(ctx, "yt-dlp", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		j.fail(err.Error())
		return
	}
	cmd.Stderr = cmd.Stdout // yt-dlp's progress line and its errors both matter

	if err := cmd.Start(); err != nil {
		j.fail("could not start yt-dlp: " + err.Error())
		return
	}

	var recent []string
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if m := progressRE.FindStringSubmatch(line); m != nil {
			if pct, err := strconv.ParseFloat(m[1], 64); err == nil {
				j.setProgress(pct)
			}
		}
		recent = append(recent, line)
		if len(recent) > 20 {
			recent = recent[1:]
		}
	}

	waitErr := cmd.Wait()
	if waitErr != nil {
		j.fail(explainFailure(strings.Join(recent, "\n"), j))
		os.RemoveAll(jobDir)
		return
	}

	matches, _ := filepath.Glob(filepath.Join(jobDir, "out.*"))
	if len(matches) == 0 {
		j.fail("yt-dlp finished but produced no file")
		os.RemoveAll(jobDir)
		return
	}
	out := matches[0]
	os.Chmod(out, 0o600)

	j.mu.Lock()
	j.FilePath = out
	j.Status = statusDone
	j.Progress = 100
	j.mu.Unlock()
}

// sweep deletes finished jobs' files once they've had a fair chance to be
// downloaded. This is disk hygiene, not access control — nothing here holds
// files indefinitely regardless of whether anyone came back for them.
func (m *jobManager) sweep() {
	cutoff := time.Now().Add(-jobMaxAge)
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, j := range m.jobs {
		j.mu.Lock()
		old := j.CreatedAt.Before(cutoff)
		finished := j.Status == statusDone || j.Status == statusFailed
		j.mu.Unlock()
		if old && finished {
			os.RemoveAll(filepath.Join(m.dataDir, id))
			delete(m.jobs, id)
		}
	}
}

func downloadFilename(title, format string) string {
	ext := "mp4"
	if format == "mp3" {
		ext = "mp3"
	}
	name := sanitizeFilename(title)
	if name == "" {
		name = "video"
	}
	return name + "." + ext
}

var unsafeFilenameRE = regexp.MustCompile(`[^A-Za-z0-9 ._-]+`)

func sanitizeFilename(s string) string {
	s = unsafeFilenameRE.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}

// ---------- HTTP handlers ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *server) handleAPIInfo(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	videoURL, err := validateYouTubeURL(body.URL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), infoTimeout)
	defer cancel()
	info, err := fetchInfo(ctx, videoURL)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"title":       info.Title,
		"thumbnail":   info.Thumbnail,
		"duration":    info.Duration,
		"live_status": info.LiveStatus,
	})
}

func (s *server) handleAPICreateJob(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL    string `json:"url"`
		Format string `json:"format"`
		Start  string `json:"start"`
		End    string `json:"end"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	videoURL, err := validateYouTubeURL(body.URL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if body.Format != "mp3" && body.Format != "mp4" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "format must be mp3 or mp4"})
		return
	}
	if !validTimestamp(body.Start) || !validTimestamp(body.End) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "start/end must look like mm:ss"})
		return
	}
	j := s.jobs.create(videoURL, body.Format, body.Start, body.End)
	writeJSON(w, http.StatusOK, map[string]string{"id": j.ID})
}

func (s *server) handleAPIJobStatus(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/jobs/")
	j := s.jobs.get(id)
	if j == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such job"})
		return
	}
	writeJSON(w, http.StatusOK, j.snapshot())
}

func (s *server) handleDownload(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/dl/")
	j := s.jobs.get(id)
	if j == nil {
		http.NotFound(w, r)
		return
	}
	j.mu.Lock()
	status, path, title, format := j.Status, j.FilePath, j.Title, j.Format
	j.mu.Unlock()
	if status != statusDone || path == "" {
		http.Error(w, "not ready", http.StatusConflict)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "file no longer available", http.StatusGone)
		return
	}
	defer f.Close()

	ct := "video/mp4"
	if format == "mp3" {
		ct = "audio/mpeg"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", downloadFilename(title, format)))
	io.Copy(w, f)
}
