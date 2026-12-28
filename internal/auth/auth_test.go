package auth

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gogetit/internal/store"
)

func newAuth(t *testing.T, password string) (*Auth, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "devices.json")
	a, err := New(store.New(path), password)
	if err != nil {
		t.Fatal(err)
	}
	return a, path
}

func TestPairingCodeFormat(t *testing.T) {
	a, _ := newAuth(t, "")
	code, expires := a.NewPairingCode()
	if !regexp.MustCompile(`^[A-HJ-NP-Z2-9]{4}-[A-HJ-NP-Z2-9]{4}$`).MatchString(code) {
		t.Fatalf("unexpected code format: %q", code)
	}
	if d := time.Until(expires); d < 4*time.Minute || d > CodeTTL+time.Second {
		t.Fatalf("unexpected expiry in %v", d)
	}
}

func TestPairIsSingleUse(t *testing.T) {
	a, _ := newAuth(t, "")
	code, _ := a.NewPairingCode()

	// Users type codes in lower case and without the dash.
	typed := strings.ToLower(strings.ReplaceAll(code, "-", " "))
	token, dev, err := a.Pair(typed, "  Firefox   on Linux ")
	if err != nil {
		t.Fatal(err)
	}
	if dev.Name != "Firefox on Linux" || token == "" {
		t.Fatalf("unexpected device %+v", dev)
	}
	if _, _, err := a.Pair(code, "second"); !errors.Is(err, ErrBadCode) {
		t.Fatalf("code worked twice: %v", err)
	}
	if got, ok := a.VerifyToken(token); !ok || got.ID != dev.ID {
		t.Fatal("token not accepted")
	}
	if _, ok := a.VerifyToken(token + "x"); ok {
		t.Fatal("tampered token accepted")
	}
	if _, ok := a.VerifyToken(""); ok {
		t.Fatal("empty token accepted")
	}
}

func TestPairingCodeExpires(t *testing.T) {
	a, _ := newAuth(t, "")
	now := time.Now()
	a.now = func() time.Time { return now }
	code, _ := a.NewPairingCode()
	now = now.Add(CodeTTL + time.Second)
	if _, _, err := a.Pair(code, "late"); !errors.Is(err, ErrBadCode) {
		t.Fatalf("expired code accepted: %v", err)
	}
}

func TestGuessingIsRateLimited(t *testing.T) {
	a, _ := newAuth(t, "")
	now := time.Now()
	a.now = func() time.Time { return now }
	code, _ := a.NewPairingCode()

	for range maxFailures {
		if _, _, err := a.Pair("AAAA-AAAA", "guess"); !errors.Is(err, ErrBadCode) {
			t.Fatalf("want ErrBadCode, got %v", err)
		}
	}
	// Even the right code is refused while locked out.
	if _, _, err := a.Pair(code, "real"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("want ErrRateLimited, got %v", err)
	}
	now = now.Add(failureWindow + time.Second)
	if _, _, err := a.Pair(code, "real"); err != nil {
		t.Fatalf("lockout did not lift: %v", err)
	}
}

func TestTokensSurviveRestartAndAreStoredHashed(t *testing.T) {
	a, path := newAuth(t, "")
	code, _ := a.NewPairingCode()
	token, dev, err := a.Pair(code, "Chrome")
	if err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), token) {
		t.Fatal("the token itself was written to disk")
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("devices file mode = %v, want 0600", fi.Mode().Perm())
	}

	b, err := New(store.New(path), "")
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := b.VerifyToken(token); !ok || got.ID != dev.ID {
		t.Fatal("token lost across restart")
	}
	if found, err := b.Revoke(dev.ID); !found || err != nil {
		t.Fatalf("revoke: %v %v", found, err)
	}
	if _, ok := b.VerifyToken(token); ok {
		t.Fatal("revoked token still accepted")
	}
	if found, _ := b.Revoke(dev.ID); found {
		t.Fatal("revoking twice reported success")
	}
}

func TestOnlyAFewCodesAreLiveAtOnce(t *testing.T) {
	a, _ := newAuth(t, "")
	first, _ := a.NewPairingCode()
	for range maxActiveCodes {
		a.NewPairingCode()
	}
	if _, _, err := a.Pair(first, "old"); !errors.Is(err, ErrBadCode) {
		t.Fatalf("oldest code should have been dropped: %v", err)
	}
}

func TestPasswordLogin(t *testing.T) {
	open, _ := newAuth(t, "")
	if open.PasswordRequired() {
		t.Fatal("no password configured, but one is required")
	}
	if _, err := open.Login(""); err == nil {
		t.Fatal("login succeeded without a configured password")
	}

	a, _ := newAuth(t, "hunter2")
	if !a.PasswordRequired() {
		t.Fatal("password not required")
	}
	if _, err := a.Login("wrong"); !errors.Is(err, ErrBadPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	session, err := a.Login("hunter2")
	if err != nil {
		t.Fatal(err)
	}
	if !a.ValidSession(session) || a.ValidSession("nope") || a.ValidSession("") {
		t.Fatal("session validation is off")
	}
	a.Logout(session)
	if a.ValidSession(session) {
		t.Fatal("session survived logout")
	}
}
