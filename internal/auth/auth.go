// Package auth handles extension pairing, device tokens and the optional web
// UI password.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"gogetit/internal/store"
)

const (
	// CodeTTL is how long a pairing code stays valid.
	CodeTTL = 5 * time.Minute

	codeAlphabet   = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // 32 symbols, no 0/O/1/I
	codeLength     = 8
	maxActiveCodes = 5
	maxFailures    = 10
	failureWindow  = time.Minute
	sessionTTL     = 30 * 24 * time.Hour
	maxNameLength  = 64
)

var (
	ErrBadCode     = errors.New("invalid or expired pairing code")
	ErrBadPassword = errors.New("wrong password")
	ErrRateLimited = errors.New("too many failed attempts, try again in a minute")
)

// Device is a paired browser extension.
type Device struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	TokenHash string    `json:"token_hash"`
	CreatedAt time.Time `json:"created_at"`
	LastSeen  time.Time `json:"last_seen"`
}

type Auth struct {
	file     *store.File
	password string
	now      func() time.Time

	mu       sync.Mutex
	devices  []*Device
	byHash   map[string]*Device
	codes    map[string]time.Time // normalised code -> expiry
	sessions map[string]time.Time // session id -> expiry
	failures []time.Time
}

func New(file *store.File, password string) (*Auth, error) {
	a := &Auth{
		file:     file,
		password: password,
		now:      time.Now,
		byHash:   map[string]*Device{},
		codes:    map[string]time.Time{},
		sessions: map[string]time.Time{},
	}
	if _, err := file.Load(&a.devices); err != nil {
		return nil, err
	}
	for _, d := range a.devices {
		a.byHash[d.TokenHash] = d
	}
	return a, nil
}

// NewPairingCode issues a single-use code, formatted as XXXX-XXXX.
func (a *Auth) NewPairingCode() (string, time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	for c, exp := range a.codes {
		if !exp.After(now) {
			delete(a.codes, c)
		}
	}
	// Keep the number of live codes small so guessing never gets easier.
	for len(a.codes) >= maxActiveCodes {
		var oldest string
		for c, exp := range a.codes {
			if oldest == "" || exp.Before(a.codes[oldest]) {
				oldest = c
			}
		}
		delete(a.codes, oldest)
	}
	raw := make([]byte, codeLength)
	rand.Read(raw)
	code := make([]byte, codeLength)
	for i, b := range raw {
		code[i] = codeAlphabet[int(b)%len(codeAlphabet)]
	}
	expires := now.Add(CodeTTL)
	a.codes[string(code)] = expires
	return string(code[:4]) + "-" + string(code[4:]), expires
}

// Pair exchanges a pairing code for a long-lived device token. The token is
// returned exactly once; only its hash is stored.
func (a *Auth) Pair(code, name string) (string, Device, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if a.limitedLocked(now) {
		return "", Device{}, ErrRateLimited
	}
	code = normalizeCode(code)
	exp, ok := a.codes[code]
	if !ok || !exp.After(now) {
		delete(a.codes, code)
		a.failures = append(a.failures, now)
		return "", Device{}, ErrBadCode
	}
	delete(a.codes, code)

	token := "ggi_" + randomString(32)
	d := &Device{
		ID:        randomHex(6),
		Name:      cleanName(name),
		TokenHash: hashToken(token),
		CreatedAt: now.UTC(),
		LastSeen:  now.UTC(),
	}
	a.devices = append(a.devices, d)
	a.byHash[d.TokenHash] = d
	if err := a.file.Save(a.devices); err != nil {
		a.devices = a.devices[:len(a.devices)-1]
		delete(a.byHash, d.TokenHash)
		return "", Device{}, err
	}
	return token, *d, nil
}

// VerifyToken returns the device a token belongs to.
func (a *Auth) VerifyToken(token string) (Device, bool) {
	if token == "" {
		return Device{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	d, ok := a.byHash[hashToken(token)]
	if !ok {
		return Device{}, false
	}
	// Last-seen is informational, so it is only written out once a minute.
	if now := a.now(); now.Sub(d.LastSeen) > time.Minute {
		d.LastSeen = now.UTC()
		a.file.Save(a.devices)
	}
	return *d, true
}

func (a *Auth) Devices() []Device {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Device, len(a.devices))
	for i, d := range a.devices {
		out[i] = *d
	}
	return out
}

// Revoke forgets a device; its token stops working immediately.
func (a *Auth) Revoke(id string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, d := range a.devices {
		if d.ID == id {
			a.devices = append(a.devices[:i], a.devices[i+1:]...)
			delete(a.byHash, d.TokenHash)
			return true, a.file.Save(a.devices)
		}
	}
	return false, nil
}

// PasswordRequired reports whether the web UI is password protected.
func (a *Auth) PasswordRequired() bool { return a.password != "" }

// Login checks the web UI password and returns a new session id.
func (a *Auth) Login(password string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if a.limitedLocked(now) {
		return "", ErrRateLimited
	}
	got, want := sha256.Sum256([]byte(password)), sha256.Sum256([]byte(a.password))
	if a.password == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		a.failures = append(a.failures, now)
		return "", ErrBadPassword
	}
	for s, exp := range a.sessions {
		if !exp.After(now) {
			delete(a.sessions, s)
		}
	}
	session := randomString(32)
	a.sessions[session] = now.Add(sessionTTL)
	return session, nil
}

func (a *Auth) ValidSession(session string) bool {
	if session == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.sessions[session]
	return ok && exp.After(a.now())
}

func (a *Auth) Logout(session string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, session)
}

// limitedLocked reports whether too many bad codes or passwords were tried
// recently. The limit is global: pairing is rare, guessing is not.
func (a *Auth) limitedLocked(now time.Time) bool {
	keep := a.failures[:0]
	for _, t := range a.failures {
		if now.Sub(t) < failureWindow {
			keep = append(keep, t)
		}
	}
	a.failures = keep
	return len(a.failures) >= maxFailures
}

func normalizeCode(code string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(code) {
		if strings.ContainsRune(codeAlphabet, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func cleanName(name string) string {
	name = strings.Join(strings.Fields(strings.ToValidUTF8(name, "")), " ")
	if r := []rune(name); len(r) > maxNameLength {
		name = string(r[:maxNameLength])
	}
	if name == "" {
		return "Browser"
	}
	return name
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomString(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}
