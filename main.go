package main

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"flag"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func fsSub(f embed.FS, dir string) (fs.FS, error) {
	return fs.Sub(f, dir)
}

//go:embed web
var webFS embed.FS

type server struct {
	cfg           *config
	jobs          *jobManager
	sessions      *sessionStore
	limiter       *limiter
	secureCookies bool
	logger        *log.Logger
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8388", "listen address")
	dataDir := flag.String("data", "", "data directory (default ./data)")
	setPassword := flag.Bool("set-password", false, "set the shared password, then exit")
	insecureCookies := flag.Bool("insecure-cookies", false, "allow session cookies over plain HTTP (local dev only)")
	flag.Parse()

	logger := log.New(os.Stdout, "", log.LstdFlags)

	if *setPassword {
		if err := setPasswordInteractive(); err != nil {
			logger.Fatalf("set-password: %v", err)
		}
		return
	}

	cfg, err := loadConfig()
	if err != nil {
		logger.Fatalf("config: %v — run:  ./grab -set-password", err)
	}

	for _, bin := range []string{"yt-dlp", "ffmpeg"} {
		if _, err := exec.LookPath(bin); err != nil {
			logger.Fatalf("%s not found on PATH — see README.md for install steps", bin)
		}
	}

	dir := *dataDir
	if dir == "" {
		wd, _ := os.Getwd()
		dir = filepath.Join(wd, "data")
	}
	jobsDir := filepath.Join(dir, "jobs")
	if err := os.MkdirAll(jobsDir, 0o700); err != nil {
		logger.Fatalf("data dir: %v", err)
	}

	if err := buildIndex(); err != nil {
		logger.Fatalf("index: %v", err)
	}

	s := &server{
		cfg:           cfg,
		jobs:          newJobManager(jobsDir),
		sessions:      newSessionStore(),
		limiter:       newLimiter(),
		secureCookies: !*insecureCookies,
		logger:        logger,
	}

	go func() {
		t := time.NewTicker(15 * time.Minute)
		defer t.Stop()
		for range t.C {
			s.jobs.sweep()
			s.sessions.sweep()
		}
	}()

	static, err := fsSub(webFS, "web")
	if err != nil {
		logger.Fatalf("static fs: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/static/", http.StripPrefix("/static/", cacheHeaders(http.FileServer(http.FS(static)))))
	mux.HandleFunc("/favicon.svg", s.serveAsset("favicon.svg", "image/svg+xml"))

	mux.HandleFunc("/login", s.handleLoginPage)
	mux.HandleFunc("/auth/login", s.handleLogin)
	mux.HandleFunc("/auth/logout", s.handleLogout)

	mux.HandleFunc("/api/info", s.requireAPI(s.handleAPIInfo))
	mux.HandleFunc("/api/jobs", s.requireAPI(s.handleAPICreateJob))
	mux.HandleFunc("/api/jobs/", s.requireAPI(s.handleAPIJobStatus))
	mux.HandleFunc("/dl/", s.requirePage(s.handleDownload))

	mux.HandleFunc("/", s.requirePage(s.handleIndex))

	logger.Printf("grab listening on %s", *addr)
	logger.Fatal(http.ListenAndServe(*addr, mux))
}

func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(indexHTML)
}

func (s *server) serveAsset(name, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := webFS.ReadFile("web/" + name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(b)
	}
}

// cacheHeaders sets Cache-Control on embedded assets. Cloudflare edge-caches
// .css and .js by extension for over two weeks whatever max-age we ask for,
// which would freeze the UI after a deploy. "no-cache" makes it revalidate
// instead: the browser still reuses the file, but only after an ETag check,
// so a rebuilt binary is live immediately.
func cacheHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		h.ServeHTTP(w, r)
	})
}

// indexHTML is the shell with a build stamp appended to the asset URLs. The
// stamp is a hash of the assets themselves, so a rebuilt binary serves new
// URLs automatically — no bump script to remember, and nothing to get wrong.
var indexHTML []byte

func buildIndex() error {
	raw, err := webFS.ReadFile("web/index.html")
	if err != nil {
		return err
	}
	h := sha256.New()
	for _, f := range []string{"web/app.js", "web/style.css"} {
		b, err := webFS.ReadFile(f)
		if err != nil {
			return err
		}
		h.Write(b)
	}
	stamp := hex.EncodeToString(h.Sum(nil))[:8]

	out := strings.ReplaceAll(string(raw), "/static/app.js", "/static/app.js?v="+stamp)
	out = strings.ReplaceAll(out, "/static/style.css", "/static/style.css?v="+stamp)
	indexHTML = []byte(out)
	return nil
}
