// Package api is the HTTP layer: the JSON API used by the web UI and the
// browser extension, plus the embedded web UI itself.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"gogetit/internal/auth"
	"gogetit/internal/downloader"
	"gogetit/web"
)

const (
	sessionCookie = "gogetit_session"
	maxBody       = 1 << 20
)

type Server struct {
	auth    *auth.Auth
	dl      *downloader.Manager
	version string
	cop     *http.CrossOriginProtection

	closeOnce sync.Once
	closing   chan struct{}
}

func New(a *auth.Auth, dl *downloader.Manager, version string) *Server {
	return &Server{
		auth:    a,
		dl:      dl,
		version: version,
		cop:     http.NewCrossOriginProtection(),
		closing: make(chan struct{}),
	}
}

// Shutdown ends long-lived event streams so the HTTP server can stop.
func (s *Server) Shutdown() {
	s.closeOnce.Do(func() { close(s.closing) })
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok\n"))
	})

	// No credentials yet: these establish them.
	mux.HandleFunc("POST /api/pair", s.handlePair)
	mux.HandleFunc("GET /api/session", s.handleSession)
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.handleLogout)

	// Open to both the web UI and paired extensions.
	mux.HandleFunc("GET /api/ping", s.either(s.handlePing))
	mux.HandleFunc("POST /api/unpair", s.either(s.handleUnpair))
	mux.HandleFunc("GET /api/downloads", s.either(s.handleList))
	mux.HandleFunc("POST /api/downloads", s.either(s.handleAdd))
	mux.HandleFunc("POST /api/downloads/clear", s.either(s.handleClear))
	mux.HandleFunc("POST /api/downloads/{id}/{action}", s.either(s.handleAction))
	mux.HandleFunc("DELETE /api/downloads/{id}", s.either(s.handleRemove))
	mux.HandleFunc("GET /api/events", s.either(s.handleEvents))

	// Web UI only: a device token must not be able to mint more tokens.
	mux.HandleFunc("POST /api/pairing-codes", s.uiOnly(s.handleNewCode))
	mux.HandleFunc("GET /api/devices", s.uiOnly(s.handleDevices))
	mux.HandleFunc("DELETE /api/devices/{id}", s.uiOnly(s.handleRevoke))
	mux.HandleFunc("GET /api/settings", s.uiOnly(s.handleGetSettings))
	mux.HandleFunc("PUT /api/settings", s.uiOnly(s.handlePutSettings))

	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "no such endpoint")
	})
	mux.Handle("/", staticHandler())

	return extensionCORS(mux)
}

// principal is who makes a request: a paired device, or the web UI when
// device is nil.
type principal struct {
	device *auth.Device
}

func (p principal) source() string {
	if p.device != nil {
		return p.device.Name
	}
	return "web"
}

type principalKey struct{}

func who(r *http.Request) principal {
	p, _ := r.Context().Value(principalKey{}).(principal)
	return p
}

// authenticate works out who is calling. A bearer token is a device. Anything
// else is treated as the web UI, which must be same-origin and, if a password
// is configured, logged in.
func (s *Server) authenticate(r *http.Request) (principal, int, string) {
	if h := r.Header.Get("Authorization"); h != "" {
		token, ok := strings.CutPrefix(h, "Bearer ")
		if !ok {
			return principal{}, http.StatusUnauthorized, "unsupported authorization scheme"
		}
		d, ok := s.auth.VerifyToken(strings.TrimSpace(token))
		if !ok {
			return principal{}, http.StatusUnauthorized, "unknown or revoked token"
		}
		return principal{device: &d}, 0, ""
	}
	// Without a token the request rides on where the browser happens to be
	// (and on its cookie), so other websites must not be able to send it.
	if err := s.cop.Check(r); err != nil {
		return principal{}, http.StatusForbidden, "cross-origin request refused"
	}
	if s.auth.PasswordRequired() {
		c, err := r.Cookie(sessionCookie)
		if err != nil || !s.auth.ValidSession(c.Value) {
			return principal{}, http.StatusUnauthorized, "login required"
		}
	}
	return principal{}, 0, ""
}

func (s *Server) either(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, status, msg := s.authenticate(r)
		if status != 0 {
			writeError(w, status, msg)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	}
}

func (s *Server) uiOnly(next http.HandlerFunc) http.HandlerFunc {
	return s.either(func(w http.ResponseWriter, r *http.Request) {
		if who(r).device != nil {
			writeError(w, http.StatusForbidden, "not available to extensions")
			return
		}
		next(w, r)
	})
}

// extensionCORS lets browser extensions call the API even when the browser
// applies CORS to them (Firefox does until host access is granted). Only
// extension origins are allowed: ordinary websites get no CORS headers, so
// they can never read responses.
func extensionCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if strings.HasPrefix(origin, "chrome-extension://") || strings.HasPrefix(origin, "moz-extension://") {
			h := w.Header()
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			h.Set("Access-Control-Max-Age", "600")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func staticHandler() http.Handler {
	files := http.FileServerFS(web.FS)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// readJSON decodes a request body, answering 400 itself when that fails.
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			writeError(w, http.StatusBadRequest, "request body is not valid JSON")
		}
		return false
	}
	return true
}
