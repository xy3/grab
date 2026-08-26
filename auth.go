package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"
)

const (
	sessionCookie  = "grab_session"
	sessionTTL     = 90 * 24 * time.Hour
	bcryptCost     = 12
	minPasswordLen = 10
)

func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashPassword(pw string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcryptCost)
	return string(h), err
}

// ---------- sessions ----------
//
// One shared password, so there's no user table — just a set of valid
// tokens with an expiry. In-memory only: a restart signs everyone out,
// which is a fine trade for not needing a database for this.

type sessionStore struct {
	mu     sync.Mutex
	tokens map[string]time.Time
}

func newSessionStore() *sessionStore {
	return &sessionStore{tokens: map[string]time.Time{}}
}

func (s *sessionStore) create() string {
	tok := randomToken()
	s.mu.Lock()
	s.tokens[tok] = time.Now().Add(sessionTTL)
	s.mu.Unlock()
	return tok
}

func (s *sessionStore) valid(tok string) bool {
	if tok == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.tokens[tok]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(s.tokens, tok)
		return false
	}
	return true
}

func (s *sessionStore) delete(tok string) {
	s.mu.Lock()
	delete(s.tokens, tok)
	s.mu.Unlock()
}

// sweep drops expired tokens so the map doesn't grow forever across a long
// uptime. Not required for correctness (valid() already checks expiry) —
// just housekeeping.
func (s *sessionStore) sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for tok, exp := range s.tokens {
		if now.After(exp) {
			delete(s.tokens, tok)
		}
	}
}

// ---------- rate limiting ----------
//
// Per-IP rather than global: with a single shared password, a global counter
// would let anyone on the internet lock the owner out by guessing badly on
// purpose.

type limiter struct {
	mu       sync.Mutex
	attempts map[string][]time.Time
}

const (
	maxAttempts = 10
	attemptWin  = 15 * time.Minute
)

func newLimiter() *limiter { return &limiter{attempts: map[string][]time.Time{}} }

func (l *limiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	cutoff := time.Now().Add(-attemptWin)
	kept := l.attempts[key][:0]
	for _, t := range l.attempts[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= maxAttempts {
		l.attempts[key] = kept
		return false
	}
	l.attempts[key] = append(kept, time.Now())
	return true
}

func (l *limiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, key)
}

// clientIP prefers Cloudflare's header, since every real request arrives
// through the tunnel and would otherwise look like it came from localhost.
// This is only safe because nothing but the tunnel can reach this process.
func clientIP(r *http.Request) string {
	if ip := r.Header.Get("CF-Connecting-IP"); ip != "" {
		return ip
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---------- login / logout ----------

func (s *server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if s.currentSession(r) != "" {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	msg := ""
	if r.URL.Query().Get("error") == "1" {
		msg = `<p class="err">Wrong password.</p>`
	} else if r.URL.Query().Get("error") == "rate" {
		msg = `<p class="err">Too many attempts. Wait a bit.</p>`
	}
	fmt.Fprintf(w, loginHTML, msg)
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	ip := clientIP(r)
	if !s.limiter.allow(ip) {
		http.Redirect(w, r, "/login?error=rate", http.StatusSeeOther)
		return
	}
	_ = r.ParseForm()
	pw := r.PostFormValue("password")

	if bcrypt.CompareHashAndPassword([]byte(s.cfg.PasswordHash), []byte(pw)) != nil {
		http.Redirect(w, r, "/login?error=1", http.StatusSeeOther)
		return
	}
	s.limiter.reset(ip)

	tok := s.sessions.create()
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    tok,
		Path:     "/",
		MaxAge:   int(sessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   s.secureCookies,
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.sessions.delete(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusFound)
}

// currentSession returns the cookie's token if it is currently valid, or "".
func (s *server) currentSession(r *http.Request) string {
	c, err := r.Cookie(sessionCookie)
	if err != nil || !s.sessions.valid(c.Value) {
		return ""
	}
	return c.Value
}

// requirePage gates a page route: no valid session sends the browser to the
// login form instead of the page.
func (s *server) requirePage(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.currentSession(r) == "" {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		h(w, r)
	}
}

// requireAPI gates an API route: no valid session gets a 401 JSON body
// instead of a redirect, since fetch() callers need a status code to branch
// on, not a login page's HTML.
func (s *server) requireAPI(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.currentSession(r) == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "sign in required"})
			return
		}
		h(w, r)
	}
}

// ---------- password setup (CLI) ----------

// setPasswordInteractive is the whole setup story: one command, run by hand
// on the machine, so the password itself never appears in a shell history
// this session can read or a Claude Code transcript.
func setPasswordInteractive() error {
	fmt.Println("Setting the shared password for grab.")

	pw, err := readSecret("New password: ")
	if err != nil {
		return err
	}
	if len([]rune(pw)) < minPasswordLen {
		return fmt.Errorf("password must be at least %d characters", minPasswordLen)
	}
	again, err := readSecret("Again: ")
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(pw), []byte(again)) != 1 {
		return errors.New("passwords did not match")
	}

	hash, err := hashPassword(pw)
	if err != nil {
		return err
	}
	if err := saveConfig(&config{PasswordHash: hash}); err != nil {
		return err
	}
	fmt.Printf("Done. Config written to %s. Sign in at /.\n", configPath())
	return nil
}

var stdinReader = bufio.NewReader(os.Stdin)

// readSecret prompts and reads without echoing. Falls back to a plain read
// when stdin isn't a terminal (piping a password in is legitimate), saying
// so, since nobody should assume input was hidden when it wasn't.
func readSecret(prompt string) (string, error) {
	fmt.Print(prompt)
	if term.IsTerminal(int(syscall.Stdin)) {
		b, err := term.ReadPassword(int(syscall.Stdin))
		fmt.Println()
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	fmt.Println("(stdin is not a terminal — input will not be hidden)")
	line, err := stdinReader.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}
