package api

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gogetit/internal/auth"
	"gogetit/internal/downloader"
	"gogetit/internal/store"
)

type fixture struct {
	t    *testing.T
	url  string
	dir  string
	auth *auth.Auth
}

func setup(t *testing.T, password string) *fixture {
	t.Helper()
	state, dir := t.TempDir(), t.TempDir()
	a, err := auth.New(store.New(filepath.Join(state, "devices.json")), password)
	if err != nil {
		t.Fatal(err)
	}
	dl, err := downloader.New(downloader.Options{
		Dir:      dir,
		Jobs:     store.New(filepath.Join(state, "jobs.json")),
		Settings: store.New(filepath.Join(state, "settings.json")),
		Defaults: downloader.Settings{MaxConcurrent: 3, DefaultConnections: 2},
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	app := New(a, dl, "test")
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(func() {
		app.Shutdown()
		srv.Close()
		dl.Close()
	})
	return &fixture{t: t, url: srv.URL, dir: dir, auth: a}
}

type reply struct {
	status int
	header http.Header
	body   map[string]any
	raw    string
}

// call makes a request. opts are "Header: value" strings.
func (f *fixture) call(client *http.Client, method, path string, body any, opts ...string) reply {
	f.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		data, _ := json.Marshal(b)
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, f.url+path, rd)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, o := range opts {
		k, v, _ := strings.Cut(o, ": ")
		req.Header.Set(k, v)
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	r := reply{status: resp.StatusCode, header: resp.Header, raw: string(raw)}
	json.Unmarshal(raw, &r.body)
	return r
}

func (f *fixture) pair(name string) string {
	f.t.Helper()
	code := f.call(nil, "POST", "/api/pairing-codes", nil).body["code"].(string)
	r := f.call(nil, "POST", "/api/pair", map[string]string{"code": code, "name": name})
	if r.status != 200 {
		f.t.Fatalf("pairing failed: %d %s", r.status, r.raw)
	}
	return "Authorization: Bearer " + r.body["token"].(string)
}

func fileServer(t *testing.T, content string) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file.bin", time.Time{}, strings.NewReader(content))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestPairingFlow(t *testing.T) {
	f := setup(t, "")

	created := f.call(nil, "POST", "/api/pairing-codes", nil)
	if created.status != 201 || created.body["ttl_seconds"].(float64) != 300 {
		t.Fatalf("pairing code: %d %s", created.status, created.raw)
	}
	code := created.body["code"].(string)

	if r := f.call(nil, "POST", "/api/pair", map[string]string{"code": "ZZZZ-ZZZZ", "name": "x"}); r.status != 401 {
		t.Fatalf("wrong code: %d", r.status)
	}
	paired := f.call(nil, "POST", "/api/pair", map[string]string{"code": code, "name": "Firefox on Linux"})
	if paired.status != 200 || paired.body["token"] == "" {
		t.Fatalf("pair: %d %s", paired.status, paired.raw)
	}
	if r := f.call(nil, "POST", "/api/pair", map[string]string{"code": code, "name": "again"}); r.status != 401 {
		t.Fatalf("code reuse: %d", r.status)
	}
	token := "Authorization: Bearer " + paired.body["token"].(string)

	ping := f.call(nil, "GET", "/api/ping", nil, token)
	if ping.status != 200 || ping.body["device"] != "Firefox on Linux" {
		t.Fatalf("ping: %d %s", ping.status, ping.raw)
	}
	if r := f.call(nil, "GET", "/api/ping", nil, "Authorization: Bearer ggi_wrong"); r.status != 401 {
		t.Fatalf("bad token: %d", r.status)
	}

	devices := f.call(nil, "GET", "/api/devices", nil)
	list := devices.body["devices"].([]any)
	if len(list) != 1 || strings.Contains(devices.raw, "token") {
		t.Fatalf("device list leaks or is wrong: %s", devices.raw)
	}

	id := list[0].(map[string]any)["id"].(string)
	if r := f.call(nil, "DELETE", "/api/devices/"+id, nil); r.status != 200 {
		t.Fatalf("revoke: %d", r.status)
	}
	if r := f.call(nil, "GET", "/api/ping", nil, token); r.status != 401 {
		t.Fatalf("revoked token still works: %d", r.status)
	}
}

func TestDeviceTokenCannotAdminister(t *testing.T) {
	f := setup(t, "")
	token := f.pair("ext")
	for _, c := range [][2]string{
		{"POST", "/api/pairing-codes"},
		{"GET", "/api/devices"},
		{"DELETE", "/api/devices/whatever"},
		{"GET", "/api/settings"},
		{"PUT", "/api/settings"},
	} {
		if r := f.call(nil, c[0], c[1], map[string]int{"max_concurrent": 1}, token); r.status != 403 {
			t.Errorf("%s %s with a device token: %d, want 403", c[0], c[1], r.status)
		}
	}
	// It can, however, unpair itself.
	if r := f.call(nil, "POST", "/api/unpair", nil, token); r.status != 200 {
		t.Fatalf("unpair: %d", r.status)
	}
	if r := f.call(nil, "GET", "/api/ping", nil, token); r.status != 401 {
		t.Fatalf("token survived unpair: %d", r.status)
	}
}

func TestAddDownloadWithConnections(t *testing.T) {
	f := setup(t, "")
	token := f.pair("Chrome on Linux")
	src := fileServer(t, strings.Repeat("media!", 1000))

	// connections omitted: the server default (2 in this fixture) is used.
	r := f.call(nil, "POST", "/api/downloads", map[string]any{"items": []map[string]string{{"url": src + "/one.bin"}}}, token)
	if r.status != 201 {
		t.Fatalf("add: %d %s", r.status, r.raw)
	}
	job := r.body["jobs"].([]any)[0].(map[string]any)
	if job["connections"].(float64) != 2 || job["source"] != "Chrome on Linux" {
		t.Fatalf("unexpected job: %v", job)
	}

	// connections given: stored on the job.
	r = f.call(nil, "POST", "/api/downloads", map[string]any{
		"items":       []map[string]string{{"url": src + "/two.bin", "cookies": "sid=1", "referer": "https://example.com/"}},
		"connections": 8,
		"folder":      "clips",
	}, token)
	job = r.body["jobs"].([]any)[0].(map[string]any)
	if r.status != 201 || job["connections"].(float64) != 8 || job["folder"] != "clips" {
		t.Fatalf("add with connections: %d %s", r.status, r.raw)
	}
	if strings.Contains(r.raw, "sid=1") {
		t.Fatal("cookies are echoed back by the API")
	}

	for _, bad := range []string{
		`{"items":[{"url":"` + src + `/x"}],"connections":0}`,
		`{"items":[{"url":"` + src + `/x"}],"connections":17}`,
		`{"items":[{"url":"` + src + `/x"}],"connections":-3}`,
		`{"items":[{"url":"` + src + `/x"}],"connections":"four"}`,
		`{"items":[{"url":"ftp://example.com/x"}]}`,
		`{"items":[]}`,
		`{"items":[{"url":"` + src + `/x","cookies":"a=b\r\nX-Injected: 1"}]}`,
		`{"items":[{"url":"` + src + `/x"}],"folder":".."}`,
		`not json`,
	} {
		if r := f.call(nil, "POST", "/api/downloads", bad, token, "Content-Type: application/json"); r.status != 400 {
			t.Errorf("body %s: status %d, want 400 (%s)", bad, r.status, r.raw)
		}
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		list := f.call(nil, "GET", "/api/downloads", nil, token).body["jobs"].([]any)
		done := 0
		for _, j := range list {
			if j.(map[string]any)["status"] == "done" {
				done++
			}
		}
		if len(list) == 2 && done == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("downloads did not finish: %v", list)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "clips", "two.bin")); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadActions(t *testing.T) {
	f := setup(t, "")
	if r := f.call(nil, "POST", "/api/downloads/nope/pause", nil); r.status != 404 {
		t.Fatalf("unknown id: %d", r.status)
	}
	if r := f.call(nil, "DELETE", "/api/downloads/nope", nil); r.status != 404 {
		t.Fatalf("unknown id: %d", r.status)
	}
	// A URL nobody listens on fails, which makes "retry" legal and "resume" not.
	r := f.call(nil, "POST", "/api/downloads", map[string]any{"items": []map[string]string{{"url": "http://127.0.0.1:1/x.bin"}}, "connections": 1})
	id := r.body["jobs"].([]any)[0].(map[string]any)["id"].(string)
	if r := f.call(nil, "POST", "/api/downloads/"+id+"/pause", nil); r.status != 200 {
		t.Fatalf("pause: %d %s", r.status, r.raw)
	}
	if r := f.call(nil, "POST", "/api/downloads/"+id+"/retry", nil); r.status != 409 {
		t.Fatalf("retry of a paused job: %d", r.status)
	}
	if r := f.call(nil, "POST", "/api/downloads/"+id+"/explode", nil); r.status != 404 {
		t.Fatalf("unknown action: %d", r.status)
	}
	if r := f.call(nil, "DELETE", "/api/downloads/"+id, nil); r.status != 200 {
		t.Fatalf("remove: %d", r.status)
	}
	if list := f.call(nil, "GET", "/api/downloads", nil).body["jobs"].([]any); len(list) != 0 {
		t.Fatalf("job still listed: %v", list)
	}
}

func TestCrossOriginRequestsAreRefused(t *testing.T) {
	f := setup(t, "")
	body := map[string]any{"items": []map[string]string{{"url": "http://127.0.0.1:1/x"}}}

	// What a browser sends when some other website posts to this server.
	if r := f.call(nil, "POST", "/api/downloads", body, "Origin: https://evil.example", "Sec-Fetch-Site: cross-site"); r.status != 403 {
		t.Fatalf("cross-site POST: %d, want 403", r.status)
	}
	if r := f.call(nil, "POST", "/api/pairing-codes", nil, "Origin: https://evil.example"); r.status != 403 {
		t.Fatalf("cross-origin POST without fetch metadata: %d, want 403", r.status)
	}
	if r := f.call(nil, "PUT", "/api/settings", map[string]int{"max_concurrent": 1, "default_connections": 1}, "Sec-Fetch-Site: cross-site"); r.status != 403 {
		t.Fatalf("cross-site PUT: %d, want 403", r.status)
	}
	// Websites get no CORS headers, so they cannot read anything either.
	if r := f.call(nil, "GET", "/api/downloads", nil, "Origin: https://evil.example"); r.header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("CORS headers sent to a website origin")
	}
	// The UI's own requests pass.
	if r := f.call(nil, "POST", "/api/pairing-codes", nil, "Origin: "+f.url, "Sec-Fetch-Site: same-origin"); r.status != 201 {
		t.Fatalf("same-origin POST: %d", r.status)
	}
	// A paired extension is cross-origin by nature and authenticates by token.
	token := f.pair("ext")
	ext := "Origin: moz-extension://0b5c1b62-7b7f-4b6e-9d9e-000000000000"
	if r := f.call(nil, "GET", "/api/downloads", nil, token, ext, "Sec-Fetch-Site: cross-site"); r.status != 200 || r.header.Get("Access-Control-Allow-Origin") == "" {
		t.Fatalf("extension request: %d, CORS=%q", r.status, r.header.Get("Access-Control-Allow-Origin"))
	}
	if r := f.call(nil, "OPTIONS", "/api/downloads", nil, ext, "Access-Control-Request-Method: POST"); r.status != 204 {
		t.Fatalf("extension preflight: %d", r.status)
	}
	if r := f.call(nil, "POST", "/api/pair", map[string]string{"code": "AAAA-AAAA"}, ext, "Sec-Fetch-Site: cross-site"); r.status != 401 {
		t.Fatalf("pairing from an extension must reach the code check: %d", r.status)
	}
}

func TestPasswordProtectsTheUI(t *testing.T) {
	f := setup(t, "s3cret")

	if r := f.call(nil, "GET", "/api/downloads", nil); r.status != 401 {
		t.Fatalf("list without login: %d", r.status)
	}
	if r := f.call(nil, "POST", "/api/pairing-codes", nil); r.status != 401 {
		t.Fatalf("pairing code without login: %d", r.status)
	}
	if r := f.call(nil, "GET", "/api/events", nil); r.status != 401 {
		t.Fatalf("events without login: %d", r.status)
	}
	// The page itself and the session probe stay reachable so the login form can load.
	if r := f.call(nil, "GET", "/", nil); r.status != 200 || !strings.Contains(r.raw, "<title>gogetit</title>") {
		t.Fatalf("index: %d", r.status)
	}
	if s := f.call(nil, "GET", "/api/session", nil); s.body["password_required"] != true || s.body["authenticated"] != false {
		t.Fatalf("session: %s", s.raw)
	}

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	if r := f.call(browser, "POST", "/api/login", map[string]string{"password": "wrong"}); r.status != 401 {
		t.Fatalf("wrong password: %d", r.status)
	}
	login := f.call(browser, "POST", "/api/login", map[string]string{"password": "s3cret"})
	if login.status != 200 {
		t.Fatalf("login: %d %s", login.status, login.raw)
	}
	if c := login.header.Get("Set-Cookie"); !strings.Contains(c, "HttpOnly") || !strings.Contains(c, "SameSite=Strict") {
		t.Fatalf("session cookie flags: %q", c)
	}
	if r := f.call(browser, "GET", "/api/downloads", nil); r.status != 200 {
		t.Fatalf("list after login: %d", r.status)
	}

	// A paired extension keeps working without the password.
	code := f.call(browser, "POST", "/api/pairing-codes", nil).body["code"].(string)
	token := "Authorization: Bearer " + f.call(nil, "POST", "/api/pair", map[string]string{"code": code}).body["token"].(string)
	if r := f.call(nil, "GET", "/api/downloads", nil, token); r.status != 200 {
		t.Fatalf("extension with token: %d", r.status)
	}

	f.call(browser, "POST", "/api/logout", nil)
	if r := f.call(browser, "GET", "/api/downloads", nil); r.status != 401 {
		t.Fatalf("list after logout: %d", r.status)
	}
}

func TestSettings(t *testing.T) {
	f := setup(t, "")
	got := f.call(nil, "GET", "/api/settings", nil)
	if got.body["default_connections"].(float64) != 2 || got.body["max_concurrent"].(float64) != 3 {
		t.Fatalf("settings: %s", got.raw)
	}
	put := f.call(nil, "PUT", "/api/settings", map[string]int{"max_concurrent": 5, "default_connections": 4, "speed_limit": 1 << 20})
	if put.status != 200 || put.body["default_connections"].(float64) != 4 {
		t.Fatalf("update: %d %s", put.status, put.raw)
	}
	for _, bad := range []map[string]int{
		{"max_concurrent": 0, "default_connections": 1},
		{"max_concurrent": 3, "default_connections": 17},
		{"max_concurrent": 3, "default_connections": 1, "speed_limit": -1},
	} {
		if r := f.call(nil, "PUT", "/api/settings", bad); r.status != 400 {
			t.Errorf("settings %v: %d, want 400", bad, r.status)
		}
	}
}

func TestEventStream(t *testing.T) {
	f := setup(t, "")
	src := fileServer(t, "hello")

	resp, err := http.Get(f.url + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	lines := make(chan string, 256)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	expect := func(what string, match func(event, data string) bool) {
		t.Helper()
		var event string
		timeout := time.After(10 * time.Second)
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatalf("stream ended while waiting for %s", what)
				}
				if v, found := strings.CutPrefix(line, "event: "); found {
					event = v
				} else if v, found := strings.CutPrefix(line, "data: "); found && match(event, v) {
					return
				}
			case <-timeout:
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}

	expect("the initial snapshot", func(event, data string) bool {
		return event == "snapshot" && strings.Contains(data, `"jobs":[]`)
	})
	r := f.call(nil, "POST", "/api/downloads", map[string]any{"items": []map[string]string{{"url": src + "/hello.txt"}}})
	id := r.body["jobs"].([]any)[0].(map[string]any)["id"].(string)
	expect("the finished job", func(event, data string) bool {
		return event == "job" && strings.Contains(data, id) && strings.Contains(data, `"status":"done"`)
	})
	f.call(nil, "DELETE", "/api/downloads/"+id+"?delete_file=1", nil)
	expect("the removal", func(event, data string) bool {
		return event == "remove" && strings.Contains(data, id)
	})
	if _, err := os.Stat(filepath.Join(f.dir, "hello.txt")); !os.IsNotExist(err) {
		t.Fatal("delete_file=1 left the file in place")
	}
}

func TestStaticUIAndHealth(t *testing.T) {
	f := setup(t, "")
	index := f.call(nil, "GET", "/", nil)
	if index.status != 200 || !strings.Contains(index.header.Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("index: %d, CSP %q", index.status, index.header.Get("Content-Security-Policy"))
	}
	for _, p := range []string{"/app.js", "/style.css"} {
		if r := f.call(nil, "GET", p, nil); r.status != 200 {
			t.Errorf("%s: %d", p, r.status)
		}
	}
	if r := f.call(nil, "GET", "/healthz", nil); r.status != 200 || r.raw != "ok\n" {
		t.Fatalf("healthz: %d %q", r.status, r.raw)
	}
	if r := f.call(nil, "GET", "/api/nope", nil); r.status != 404 || r.body["error"] == nil {
		t.Fatalf("unknown API path: %d %s", r.status, r.raw)
	}
}
