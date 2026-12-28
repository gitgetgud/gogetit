package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"gogetit/internal/auth"
	"gogetit/internal/downloader"
)

const maxItemsPerRequest = 500

// ---- pairing, sessions -------------------------------------------------

func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
		Name string `json:"name"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	token, dev, err := s.auth.Pair(req.Code, req.Name)
	switch {
	case errors.Is(err, auth.ErrBadCode):
		writeError(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, auth.ErrRateLimited):
		writeError(w, http.StatusTooManyRequests, err.Error())
	case err != nil:
		slog.Error("saving the new device", "err", err)
		writeError(w, http.StatusInternalServerError, "could not save the new device")
	default:
		writeJSON(w, http.StatusOK, map[string]string{
			"token":     token,
			"device_id": dev.ID,
			"name":      dev.Name,
			"version":   s.version,
		})
	}
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	authed := true
	if s.auth.PasswordRequired() {
		c, err := r.Cookie(sessionCookie)
		authed = err == nil && s.auth.ValidSession(c.Value)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"password_required": s.auth.PasswordRequired(),
		"authenticated":     authed,
		"version":           s.version,
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if err := s.cop.Check(r); err != nil {
		writeError(w, http.StatusForbidden, "cross-origin request refused")
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	session, err := s.auth.Login(req.Password)
	switch {
	case errors.Is(err, auth.ErrRateLimited):
		writeError(w, http.StatusTooManyRequests, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusUnauthorized, "wrong password")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    session,
		Path:     "/",
		MaxAge:   30 * 24 * 3600,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.auth.Logout(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	resp := map[string]any{"ok": true, "version": s.version}
	if d := who(r).device; d != nil {
		resp["device"] = d.Name
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleUnpair lets an extension revoke its own token.
func (s *Server) handleUnpair(w http.ResponseWriter, r *http.Request) {
	d := who(r).device
	if d == nil {
		writeError(w, http.StatusBadRequest, "only a paired extension can unpair itself")
		return
	}
	if _, err := s.auth.Revoke(d.ID); err != nil {
		slog.Error("saving the device list", "err", err)
		writeError(w, http.StatusInternalServerError, "could not save the device list")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- downloads ---------------------------------------------------------

type addItem struct {
	URL       string `json:"url"`
	Filename  string `json:"filename"`
	Referer   string `json:"referer"`
	Cookies   string `json:"cookies"`
	UserAgent string `json:"user_agent"`
}

type addRequest struct {
	Items       []addItem `json:"items"`
	Folder      string    `json:"folder"`
	Connections *int      `json:"connections"` // absent or null: server default
}

func (s *Server) handleAdd(w http.ResponseWriter, r *http.Request) {
	var req addRequest
	if !readJSON(w, r, &req) {
		return
	}
	if len(req.Items) > maxItemsPerRequest {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("at most %d URLs per request", maxItemsPerRequest))
		return
	}
	opts := downloader.AddOptions{Folder: req.Folder, Source: who(r).source()}
	if req.Connections != nil {
		// 0 means "default" inside the engine, so it has to be refused here.
		if *req.Connections < 1 || *req.Connections > downloader.MaxConnections {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("connections must be between 1 and %d", downloader.MaxConnections))
			return
		}
		opts.Connections = *req.Connections
	}

	items := make([]downloader.AddRequest, 0, len(req.Items))
	for _, it := range req.Items {
		headers := map[string]string{}
		for name, value := range map[string]string{"Referer": it.Referer, "Cookie": it.Cookies, "User-Agent": it.UserAgent} {
			if value == "" {
				continue
			}
			if !validHeaderValue(value) {
				writeError(w, http.StatusBadRequest, strings.ToLower(name)+" contains characters that are not allowed in a header")
				return
			}
			headers[name] = value
		}
		items = append(items, downloader.AddRequest{URL: strings.TrimSpace(it.URL), Filename: it.Filename, Headers: headers})
	}

	jobs, err := s.dl.Add(items, opts)
	if err != nil {
		writeDownloaderError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"jobs": jobs})
}

func validHeaderValue(v string) bool {
	if len(v) > 32<<10 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"jobs": s.dl.List()})
}

func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var err error
	switch r.PathValue("action") {
	case "pause":
		err = s.dl.Pause(id)
	case "resume":
		err = s.dl.Resume(id)
	case "retry":
		err = s.dl.Retry(id)
	default:
		writeError(w, http.StatusNotFound, "unknown action")
		return
	}
	if err != nil {
		writeDownloaderError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRemove(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("delete_file")
	if err := s.dl.Remove(r.PathValue("id"), q == "1" || q == "true"); err != nil {
		writeDownloaderError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleClear(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]int{"removed": s.dl.ClearFinished()})
}

func writeDownloaderError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, downloader.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, downloader.ErrInvalidState):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, downloader.ErrInvalid):
		writeError(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), downloader.ErrInvalid.Error()+": "))
	default:
		slog.Error("download request failed", "err", err)
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// handleEvents streams changes as server-sent events: one "snapshot" with
// every job, then "job" and "remove" events as things happen.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")

	// Subscribe before taking the snapshot so nothing falls in between.
	sub := s.dl.Subscribe()
	defer sub.Close()

	send := func(event string, v any) bool {
		data, err := json.Marshal(v)
		if err != nil {
			return false
		}
		_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		return err == nil
	}
	snapshot := func() bool {
		return send("snapshot", map[string]any{"jobs": s.dl.List()})
	}
	if !snapshot() || rc.Flush() != nil {
		return
	}

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.closing:
			return
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
		case ev := <-sub.C:
			ok := sendEvent(send, ev)
			// Batch whatever else is already waiting into one flush.
			for more := true; ok && more; {
				select {
				case ev = <-sub.C:
					ok = sendEvent(send, ev)
				default:
					more = false
				}
			}
			// If this client was too slow and events were dropped, a fresh
			// snapshot after the backlog puts it right again.
			if ok && sub.Lagged() {
				ok = snapshot()
			}
			if !ok {
				return
			}
		}
		if rc.Flush() != nil {
			return
		}
	}
}

func sendEvent(send func(string, any) bool, ev downloader.Event) bool {
	if ev.Type == "remove" {
		return send("remove", map[string]string{"id": ev.ID})
	}
	return send("job", ev.Job)
}

// ---- administration (web UI only) --------------------------------------

func (s *Server) handleNewCode(w http.ResponseWriter, r *http.Request) {
	code, expires := s.auth.NewPairingCode()
	writeJSON(w, http.StatusCreated, map[string]any{
		"code":        code,
		"expires_at":  expires.UTC(),
		"ttl_seconds": int(auth.CodeTTL.Seconds()),
	})
}

type deviceView struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	LastSeen  time.Time `json:"last_seen"`
}

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	devices := []deviceView{}
	for _, d := range s.auth.Devices() {
		devices = append(devices, deviceView{ID: d.ID, Name: d.Name, CreatedAt: d.CreatedAt, LastSeen: d.LastSeen})
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": devices})
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	found, err := s.auth.Revoke(r.PathValue("id"))
	switch {
	case err != nil:
		slog.Error("saving the device list", "err", err)
		writeError(w, http.StatusInternalServerError, "could not save the device list")
	case !found:
		writeError(w, http.StatusNotFound, "device not found")
	default:
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.dl.Settings())
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	var req downloader.Settings
	if !readJSON(w, r, &req) {
		return
	}
	if err := s.dl.SetSettings(req); err != nil {
		writeDownloaderError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.dl.Settings())
}
