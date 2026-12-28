package downloader

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gogetit/internal/store"
)

// origin is a configurable file server standing in for the remote site.
type origin struct {
	*httptest.Server

	mu          sync.Mutex
	data        []byte
	etag        string
	ranges      bool
	status      int           // when set, every request gets this status
	disposition string        // Content-Disposition header
	contentType string        // defaults to application/octet-stream
	throttle    time.Duration // pause between 8 KiB chunks
	cutAfter    int           // abort a response after this many body bytes...
	cuts        int           // ...this many times
	maxConns    int           // answer 503 to body requests beyond this many
	gate        chan struct{} // body responses wait here after their headers

	requests []string // Range header of every request, "" when absent
	cur      int
	peak     int
}

func newOrigin(t *testing.T, size int) *origin {
	t.Helper()
	o := &origin{data: make([]byte, size), ranges: true, etag: `"v1"`}
	rand.Read(o.data)
	o.Server = httptest.NewServer(http.HandlerFunc(o.serve))
	t.Cleanup(o.Close)
	return o
}

func (o *origin) serve(w http.ResponseWriter, r *http.Request) {
	rng := r.Header.Get("Range")
	o.mu.Lock()
	o.requests = append(o.requests, rng)
	data, etag, ranges, status := o.data, o.etag, o.ranges, o.status
	disposition, contentType, throttle, gate := o.disposition, o.contentType, o.throttle, o.gate
	o.mu.Unlock()

	if status != 0 {
		http.Error(w, "nope", status)
		return
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	if disposition != "" {
		w.Header().Set("Content-Disposition", disposition)
	}

	start, end, code := 0, len(data)-1, http.StatusOK
	if ranges {
		w.Header().Set("Accept-Ranges", "bytes")
		ifRange := r.Header.Get("If-Range")
		if rng != "" && (ifRange == "" || ifRange == etag) {
			from, to, _ := strings.Cut(strings.TrimPrefix(rng, "bytes="), "-")
			start, _ = strconv.Atoi(from)
			if to != "" {
				end, _ = strconv.Atoi(to)
			}
			if start >= len(data) {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(data)))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			end = min(end, len(data)-1)
			code = http.StatusPartialContent
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		}
	}
	body := data[start : end+1]

	if len(body) > 1 { // not a probe: count it as a real connection
		o.mu.Lock()
		if o.maxConns > 0 && o.cur >= o.maxConns {
			o.mu.Unlock()
			http.Error(w, "too many connections", http.StatusServiceUnavailable)
			return
		}
		o.cur++
		o.peak = max(o.peak, o.cur)
		o.mu.Unlock()
		defer func() {
			o.mu.Lock()
			o.cur--
			o.mu.Unlock()
		}()
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	w.(http.Flusher).Flush()
	if gate != nil && len(body) > 1 {
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}
	for sent := 0; sent < len(body); {
		o.mu.Lock()
		cut := o.cutAfter > 0 && o.cuts > 0 && sent >= o.cutAfter
		if cut {
			o.cuts--
		}
		o.mu.Unlock()
		if cut {
			panic(http.ErrAbortHandler)
		}
		n := min(8<<10, len(body)-sent)
		if _, err := w.Write(body[sent : sent+n]); err != nil {
			return
		}
		w.(http.Flusher).Flush()
		sent += n
		if throttle > 0 {
			time.Sleep(throttle)
		}
	}
}

func (o *origin) set(f func(o *origin)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	f(o)
}

func (o *origin) seen() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.requests...)
}

type env struct {
	t     *testing.T
	dir   string // downloads
	state string // json files
}

func newEnv(t *testing.T) *env {
	return &env{t: t, dir: t.TempDir(), state: t.TempDir()}
}

// manager starts a Manager on the env's directories with test-friendly timing.
func (v *env) manager(defaults Settings) *Manager {
	v.t.Helper()
	if defaults == (Settings{}) {
		defaults = Settings{MaxConcurrent: 3, DefaultConnections: 1}
	}
	m, err := newManager(Options{
		Dir:      v.dir,
		Jobs:     store.New(filepath.Join(v.state, "jobs.json")),
		Settings: store.New(filepath.Join(v.state, "settings.json")),
		Defaults: defaults,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, func(m *Manager) {
		m.minSegment = 64 << 10
		m.retryBase = 5 * time.Millisecond
	})
	if err != nil {
		v.t.Fatal(err)
	}
	v.t.Cleanup(m.Close)
	return m
}

func add(t *testing.T, m *Manager, url string, o AddOptions) View {
	t.Helper()
	views, err := m.Add([]AddRequest{{URL: url}}, o)
	if err != nil {
		t.Fatal(err)
	}
	return views[0]
}

func find(m *Manager, id string) (View, bool) {
	for _, v := range m.List() {
		if v.ID == id {
			return v, true
		}
	}
	return View{}, false
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func waitStatus(t *testing.T, m *Manager, id string, want Status) View {
	t.Helper()
	var v View
	eventually(t, fmt.Sprintf("status %q", want), func() bool {
		v, _ = find(m, id)
		if v.Status == StatusFailed && want != StatusFailed {
			t.Fatalf("download failed: %s", v.Error)
		}
		return v.Status == want
	})
	return v
}

func waitIdle(t *testing.T, m *Manager) {
	t.Helper()
	eventually(t, "downloads to stop", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.active == 0
	})
}

func checkFile(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s: content differs (got %d bytes, want %d)", filepath.Base(path), len(got), len(want))
	}
}

func TestSingleConnectionMakesOneRequest(t *testing.T) {
	o := newOrigin(t, 300<<10)
	v := newEnv(t)
	m := v.manager(Settings{})

	job := add(t, m, o.URL+"/video.mp4", AddOptions{Connections: 1})
	done := waitStatus(t, m, job.ID, StatusDone)

	checkFile(t, filepath.Join(v.dir, "video.mp4"), o.data)
	if reqs := o.seen(); len(reqs) != 1 || reqs[0] != "" {
		t.Fatalf("want one plain request, got %q", reqs)
	}
	if done.Connections != 1 || done.Size != int64(len(o.data)) || done.Downloaded != done.Size {
		t.Fatalf("unexpected view: %+v", done)
	}
	if exists(filepath.Join(v.dir, "video.mp4.part")) {
		t.Fatal(".part file left behind")
	}
}

func TestParallelConnections(t *testing.T) {
	o := newOrigin(t, 1<<20)
	o.gate = make(chan struct{})
	v := newEnv(t)
	m := v.manager(Settings{})

	job := add(t, m, o.URL+"/big.bin", AddOptions{Connections: 4})
	// All four connections must be open at the same time before any may finish.
	eventually(t, "4 simultaneous connections", func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.cur == 4
	})
	if running, _ := find(m, job.ID); running.Connections != 4 {
		t.Fatalf("job should record 4 connections, has %d", running.Connections)
	}
	close(o.gate)
	waitStatus(t, m, job.ID, StatusDone)

	checkFile(t, filepath.Join(v.dir, "big.bin"), o.data)
	reqs := o.seen()
	if len(reqs) != 5 || reqs[0] != "bytes=0-0" {
		t.Fatalf("want a probe and 4 range requests, got %q", reqs)
	}
	if o.peak != 4 {
		t.Fatalf("peak connections = %d, want 4", o.peak)
	}
}

func TestConnectionsDefaultAndValidation(t *testing.T) {
	o := newOrigin(t, 200<<10)
	v := newEnv(t)
	m := v.manager(Settings{MaxConcurrent: 3, DefaultConnections: 3})

	// Omitted: the server default applies and is stored on the job.
	job := add(t, m, o.URL+"/a.bin", AddOptions{})
	if job.Connections != 3 {
		t.Fatalf("default connections = %d, want 3", job.Connections)
	}
	waitStatus(t, m, job.ID, StatusDone)
	checkFile(t, filepath.Join(v.dir, "a.bin"), o.data)
	if reqs := o.seen(); len(reqs) != 4 {
		t.Fatalf("want probe + 3 ranges, got %q", reqs)
	}

	// Changing the default later does not touch existing jobs, only new ones.
	if err := m.SetSettings(Settings{MaxConcurrent: 3, DefaultConnections: 2}); err != nil {
		t.Fatal(err)
	}
	if again := add(t, m, o.URL+"/b.bin", AddOptions{}); again.Connections != 2 {
		t.Fatalf("new default not applied: %d", again.Connections)
	}

	for _, n := range []int{-1, 17, 100} {
		if _, err := m.Add([]AddRequest{{URL: o.URL + "/c.bin"}}, AddOptions{Connections: n}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("connections=%d: want ErrInvalid, got %v", n, err)
		}
	}
}

func TestFallsBackToSingleWithoutRangeSupport(t *testing.T) {
	o := newOrigin(t, 500<<10)
	o.ranges = false
	v := newEnv(t)
	m := v.manager(Settings{})

	job := add(t, m, o.URL+"/norange.bin", AddOptions{Connections: 8})
	done := waitStatus(t, m, job.ID, StatusDone)

	checkFile(t, filepath.Join(v.dir, "norange.bin"), o.data)
	// The probe's own response is reused, so the file is fetched exactly once.
	if reqs := o.seen(); len(reqs) != 1 {
		t.Fatalf("want a single request, got %q", reqs)
	}
	if o.peak != 1 || done.Resumable {
		t.Fatalf("peak=%d resumable=%v, want 1 and false", o.peak, done.Resumable)
	}
}

func TestSmallFileIsNotSplit(t *testing.T) {
	o := newOrigin(t, 100<<10) // below 2 x minSegment
	v := newEnv(t)
	m := v.manager(Settings{})

	job := add(t, m, o.URL+"/small.bin", AddOptions{Connections: 4})
	waitStatus(t, m, job.ID, StatusDone)
	checkFile(t, filepath.Join(v.dir, "small.bin"), o.data)
	if o.peak != 1 {
		t.Fatalf("peak connections = %d, want 1", o.peak)
	}
}

func TestEmptyFile(t *testing.T) {
	for _, conns := range []int{1, 4} {
		o := newOrigin(t, 0)
		v := newEnv(t)
		m := v.manager(Settings{})
		job := add(t, m, o.URL+"/empty.txt", AddOptions{Connections: conns})
		waitStatus(t, m, job.ID, StatusDone)
		checkFile(t, filepath.Join(v.dir, "empty.txt"), nil)
	}
}

func TestRetryResumesAfterDroppedConnection(t *testing.T) {
	for _, conns := range []int{1, 4} {
		t.Run(fmt.Sprintf("connections=%d", conns), func(t *testing.T) {
			o := newOrigin(t, 800<<10)
			o.cutAfter, o.cuts = 64<<10, 3
			v := newEnv(t)
			m := v.manager(Settings{})

			job := add(t, m, o.URL+"/flaky.bin", AddOptions{Connections: conns})
			waitStatus(t, m, job.ID, StatusDone)
			checkFile(t, filepath.Join(v.dir, "flaky.bin"), o.data)

			resumed := 0
			for _, r := range o.seen() {
				if r != "" && r != "bytes=0-0" && !strings.HasPrefix(r, "bytes=0-") {
					resumed++
				}
			}
			if resumed == 0 {
				t.Fatalf("expected requests continuing mid-file, got %q", o.seen())
			}
		})
	}
}

func TestRetryWithoutRangeSupportStartsOver(t *testing.T) {
	o := newOrigin(t, 400<<10)
	o.ranges = false
	o.cutAfter, o.cuts = 100<<10, 1
	v := newEnv(t)
	m := v.manager(Settings{})

	job := add(t, m, o.URL+"/again.bin", AddOptions{})
	waitStatus(t, m, job.ID, StatusDone)
	checkFile(t, filepath.Join(v.dir, "again.bin"), o.data)
}

func TestGivesUpAfterRepeatedFailures(t *testing.T) {
	o := newOrigin(t, 400<<10)
	o.status = http.StatusBadGateway
	v := newEnv(t)
	m := v.manager(Settings{})

	job := add(t, m, o.URL+"/down.bin", AddOptions{})
	failed := waitStatus(t, m, job.ID, StatusFailed)
	if !strings.Contains(failed.Error, "502") {
		t.Fatalf("error = %q", failed.Error)
	}
	if n := len(o.seen()); n != m.maxRetries+1 {
		t.Fatalf("made %d requests, want %d", n, m.maxRetries+1)
	}

	// Retry works once the server is back.
	o.set(func(o *origin) { o.status = 0 })
	if err := m.Retry(job.ID); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, m, job.ID, StatusDone)
	checkFile(t, filepath.Join(v.dir, "down.bin"), o.data)
}

func TestNotFoundFailsImmediately(t *testing.T) {
	o := newOrigin(t, 10)
	o.status = http.StatusNotFound
	v := newEnv(t)
	m := v.manager(Settings{})

	for _, conns := range []int{1, 4} {
		before := len(o.seen())
		job := add(t, m, o.URL+"/missing.bin", AddOptions{Connections: conns})
		failed := waitStatus(t, m, job.ID, StatusFailed)
		if !strings.Contains(failed.Error, "404") {
			t.Fatalf("error = %q", failed.Error)
		}
		if n := len(o.seen()) - before; n > 2 {
			t.Fatalf("connections=%d: a 404 was retried (%d requests)", conns, n)
		}
	}
}

func TestPauseAndResume(t *testing.T) {
	for _, conns := range []int{1, 4} {
		t.Run(fmt.Sprintf("connections=%d", conns), func(t *testing.T) {
			o := newOrigin(t, 1<<20)
			o.throttle = 2 * time.Millisecond
			v := newEnv(t)
			m := v.manager(Settings{})

			job := add(t, m, o.URL+"/movie.mkv", AddOptions{Connections: conns})
			eventually(t, "some progress", func() bool {
				cur, _ := find(m, job.ID)
				return cur.Downloaded > 64<<10
			})
			if err := m.Pause(job.ID); err != nil {
				t.Fatal(err)
			}
			waitIdle(t, m)
			paused, _ := find(m, job.ID)
			if paused.Status != StatusPaused || paused.Downloaded == 0 || paused.Downloaded >= paused.Size {
				t.Fatalf("unexpected paused state: %+v", paused)
			}
			if !exists(filepath.Join(v.dir, "movie.mkv.part")) {
				t.Fatal("partial file missing while paused")
			}
			if err := m.Pause(job.ID); !errors.Is(err, ErrInvalidState) {
				t.Fatalf("pausing twice: %v", err)
			}

			before := len(o.seen())
			o.set(func(o *origin) { o.throttle = 0 })
			if err := m.Resume(job.ID); err != nil {
				t.Fatal(err)
			}
			done := waitStatus(t, m, job.ID, StatusDone)
			checkFile(t, filepath.Join(v.dir, "movie.mkv"), o.data)
			if done.Connections != conns {
				t.Fatalf("connections changed across resume: %d", done.Connections)
			}
			for _, r := range o.seen()[before:] {
				if r == "" || r == "bytes=0-0" {
					t.Fatalf("resume started over instead of continuing: %q", o.seen()[before:])
				}
			}
		})
	}
}

func TestResumeAcrossRestart(t *testing.T) {
	o := newOrigin(t, 1<<20)
	o.throttle = 2 * time.Millisecond
	v := newEnv(t)
	m := v.manager(Settings{})

	job := add(t, m, o.URL+"/restart.bin", AddOptions{Connections: 4})
	eventually(t, "some progress", func() bool {
		cur, _ := find(m, job.ID)
		return cur.Downloaded > 128<<10
	})
	m.Close() // the server process stops mid-download

	before := len(o.seen())
	o.set(func(o *origin) { o.throttle = 0 })
	m2 := v.manager(Settings{})
	restored, ok := find(m2, job.ID)
	if !ok || restored.Connections != 4 || restored.Downloaded == 0 {
		t.Fatalf("job not restored: %+v", restored)
	}
	waitStatus(t, m2, job.ID, StatusDone)
	checkFile(t, filepath.Join(v.dir, "restart.bin"), o.data)
	for _, r := range o.seen()[before:] {
		if r == "" || r == "bytes=0-0" {
			t.Fatalf("restart began from scratch: %q", o.seen()[before:])
		}
	}
}

func TestRemoteFileChangedWhilePaused(t *testing.T) {
	for _, conns := range []int{1, 4} {
		t.Run(fmt.Sprintf("connections=%d", conns), func(t *testing.T) {
			o := newOrigin(t, 1<<20)
			o.throttle = 2 * time.Millisecond
			v := newEnv(t)
			m := v.manager(Settings{})

			job := add(t, m, o.URL+"/doc.pdf", AddOptions{Connections: conns})
			eventually(t, "some progress", func() bool {
				cur, _ := find(m, job.ID)
				return cur.Downloaded > 64<<10
			})
			m.Pause(job.ID)
			waitIdle(t, m)

			fresh := make([]byte, 900<<10)
			rand.Read(fresh)
			o.set(func(o *origin) { o.data, o.etag, o.throttle = fresh, `"v2"`, 0 })
			m.Resume(job.ID)
			waitStatus(t, m, job.ID, StatusDone)
			// Mixing old and new bytes would be silent corruption.
			checkFile(t, filepath.Join(v.dir, "doc.pdf"), fresh)
		})
	}
}

func TestServerLimitingConnections(t *testing.T) {
	o := newOrigin(t, 1<<20)
	o.throttle = time.Millisecond
	o.maxConns = 2
	v := newEnv(t)
	m := v.manager(Settings{})

	job := add(t, m, o.URL+"/limited.bin", AddOptions{Connections: 6})
	waitStatus(t, m, job.ID, StatusDone)
	checkFile(t, filepath.Join(v.dir, "limited.bin"), o.data)
	if o.peak != 2 {
		t.Fatalf("peak = %d, want the server's cap of 2", o.peak)
	}
}

func TestFilenames(t *testing.T) {
	o := newOrigin(t, 1000)
	v := newEnv(t)
	m := v.manager(Settings{})

	run := func(path string, req AddRequest, opts AddOptions) View {
		t.Helper()
		req.URL = o.URL + path
		views, err := m.Add([]AddRequest{req}, opts)
		if err != nil {
			t.Fatal(err)
		}
		return waitStatus(t, m, views[0].ID, StatusDone)
	}

	// Content-Disposition beats the URL.
	o.set(func(o *origin) { o.disposition = `attachment; filename="Holiday Video.mp4"` })
	if got := run("/dl?id=42", AddRequest{}, AddOptions{}); got.Filename != "Holiday Video.mp4" {
		t.Fatalf("disposition name = %q", got.Filename)
	}
	// RFC 5987 encoded names.
	o.set(func(o *origin) { o.disposition = `attachment; filename*=UTF-8''na%C3%AFve%20file.txt` })
	if got := run("/dl", AddRequest{}, AddOptions{}); got.Filename != "naïve file.txt" {
		t.Fatalf("encoded name = %q", got.Filename)
	}
	// A requested name beats everything.
	if got := run("/dl", AddRequest{Filename: "mine.bin"}, AddOptions{}); got.Filename != "mine.bin" {
		t.Fatalf("requested name = %q", got.Filename)
	}
	// No usable name anywhere: fall back to the content type.
	o.set(func(o *origin) { o.disposition, o.contentType = "", "video/mp4" })
	if got := run("/", AddRequest{}, AddOptions{}); got.Filename != "download.mp4" {
		t.Fatalf("fallback name = %q", got.Filename)
	}
	// Existing files are never overwritten.
	first := run("/clip.webm", AddRequest{}, AddOptions{})
	second := run("/clip.webm", AddRequest{}, AddOptions{})
	if first.Filename != "clip.webm" || second.Filename != "clip (1).webm" {
		t.Fatalf("collision names = %q, %q", first.Filename, second.Filename)
	}
	checkFile(t, filepath.Join(v.dir, "clip (1).webm"), o.data)
	// Subfolder.
	if got := run("/in-folder.bin", AddRequest{}, AddOptions{Folder: "Season 1"}); got.Folder != "Season 1" {
		t.Fatalf("folder = %q", got.Folder)
	}
	checkFile(t, filepath.Join(v.dir, "Season 1", "in-folder.bin"), o.data)
}

func TestNamesCannotEscapeDownloadDir(t *testing.T) {
	o := newOrigin(t, 100)
	o.disposition = `attachment; filename="../../../etc/cron.d/evil"`
	root := t.TempDir()
	v := &env{t: t, dir: filepath.Join(root, "downloads"), state: t.TempDir()}
	os.Mkdir(v.dir, 0o755)
	m := v.manager(Settings{})

	reqs := []AddRequest{
		{URL: o.URL + "/a"},
		{URL: o.URL + "/b", Filename: "../../outside.txt"},
		{URL: o.URL + "/c", Filename: "/abs/path.txt"},
		{URL: o.URL + "/..%2f..%2fencoded.txt"},
	}
	views, err := m.Add(reqs, AddOptions{Folder: "../../up"})
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range views {
		waitStatus(t, m, job.ID, StatusDone)
	}

	entries, _ := os.ReadDir(root)
	if len(entries) != 1 {
		t.Fatalf("something was written outside the download dir: %v", entries)
	}
	count := 0
	filepath.WalkDir(v.dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			count++
		}
		return nil
	})
	if count != len(reqs) {
		t.Fatalf("expected %d files inside the download dir, found %d", len(reqs), count)
	}
	if _, err := m.Add([]AddRequest{{URL: o.URL + "/x"}}, AddOptions{Folder: ".."}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("folder '..' should be rejected, got %v", err)
	}
}

func TestSanitizeName(t *testing.T) {
	cases := map[string]string{
		"movie.mp4":             "movie.mp4",
		"../../etc/passwd":      "_.._etc_passwd",
		"..":                    "",
		".":                     "",
		"":                      "",
		"   ":                   "",
		".hidden":               "hidden",
		"a/b\\c:d*e?f\"g<h>i|j": "a_b_c_d_e_f_g_h_i_j",
		"tab\there\x00.txt":     "tabhere.txt",
		"trailing dot. ":        "trailing dot",
		"\xff\xfebad utf8.bin":  "_bad utf8.bin",
	}
	for in, want := range cases {
		if got := SanitizeName(in); got != want {
			t.Errorf("SanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
	long := SanitizeName(strings.Repeat("é", 300) + ".mkv")
	if len(long) > maxNameBytes || !strings.HasSuffix(long, ".mkv") {
		t.Errorf("long name not truncated properly: %d bytes, %q", len(long), long[len(long)-8:])
	}
}

func TestQueueRespectsMaxConcurrent(t *testing.T) {
	o := newOrigin(t, 200<<10)
	o.gate = make(chan struct{})
	v := newEnv(t)
	m := v.manager(Settings{MaxConcurrent: 2, DefaultConnections: 1})

	var reqs []AddRequest
	for i := range 5 {
		reqs = append(reqs, AddRequest{URL: fmt.Sprintf("%s/file%d.bin", o.URL, i)})
	}
	views, err := m.Add(reqs, AddOptions{})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "two running downloads", func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.cur == 2
	})
	time.Sleep(50 * time.Millisecond)
	running, queued := 0, 0
	for _, job := range m.List() {
		switch job.Status {
		case StatusRunning:
			running++
		case StatusQueued:
			queued++
		}
	}
	if running != 2 || queued != 3 {
		t.Fatalf("running=%d queued=%d, want 2 and 3", running, queued)
	}
	close(o.gate)
	for _, job := range views {
		waitStatus(t, m, job.ID, StatusDone)
	}
	if o.peak != 2 {
		t.Fatalf("peak = %d, want 2", o.peak)
	}
}

func TestRemove(t *testing.T) {
	o := newOrigin(t, 1<<20)
	o.throttle = 2 * time.Millisecond
	v := newEnv(t)
	m := v.manager(Settings{})

	// Removing a running job deletes its partial data.
	job := add(t, m, o.URL+"/gone.bin", AddOptions{Connections: 2})
	eventually(t, "some progress", func() bool {
		cur, _ := find(m, job.ID)
		return cur.Downloaded > 0
	})
	if err := m.Remove(job.ID, false); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, m)
	if _, ok := find(m, job.ID); ok {
		t.Fatal("job still listed")
	}
	if left, _ := os.ReadDir(v.dir); len(left) != 0 {
		t.Fatalf("files left behind: %v", left)
	}

	// Removing a finished job keeps the file unless asked otherwise.
	o.set(func(o *origin) { o.throttle = 0 })
	keep := add(t, m, o.URL+"/keep.bin", AddOptions{})
	drop := add(t, m, o.URL+"/drop.bin", AddOptions{})
	waitStatus(t, m, keep.ID, StatusDone)
	waitStatus(t, m, drop.ID, StatusDone)
	m.Remove(keep.ID, false)
	m.Remove(drop.ID, true)
	if !exists(filepath.Join(v.dir, "keep.bin")) || exists(filepath.Join(v.dir, "drop.bin")) {
		t.Fatal("delete_file flag not honoured")
	}
	if err := m.Remove("nope", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removing unknown id: %v", err)
	}
}

func TestHeadersAreSentAndForgotten(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Write([]byte("secret content"))
	}))
	defer srv.Close()
	v := newEnv(t)
	m := v.manager(Settings{})

	views, err := m.Add([]AddRequest{{
		URL:     srv.URL + "/members/file.txt",
		Headers: map[string]string{"Cookie": "session=abc", "Referer": "https://example.com/page", "User-Agent": "TestBrowser/1.0"},
	}}, AddOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, m, views[0].ID, StatusDone)
	if got.Get("Cookie") != "session=abc" || got.Get("Referer") != "https://example.com/page" || got.Get("User-Agent") != "TestBrowser/1.0" {
		t.Fatalf("headers not forwarded: %v", got)
	}

	m.Close()
	saved, err := os.ReadFile(filepath.Join(v.state, "jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(saved, []byte("session=abc")) {
		t.Fatal("cookies of a finished job are still stored on disk")
	}
}

func TestSpeedLimit(t *testing.T) {
	o := newOrigin(t, 300<<10)
	v := newEnv(t)
	m := v.manager(Settings{MaxConcurrent: 3, DefaultConnections: 1, SpeedLimit: 600 << 10})

	start := time.Now()
	job := add(t, m, o.URL+"/slow.bin", AddOptions{Connections: 3})
	waitStatus(t, m, job.ID, StatusDone)
	// 300 KiB at 600 KiB/s is about half a second, minus the initial burst.
	if took := time.Since(start); took < 200*time.Millisecond {
		t.Fatalf("limit not applied: finished in %v", took)
	}
	checkFile(t, filepath.Join(v.dir, "slow.bin"), o.data)
}

func TestRejectsBadURLs(t *testing.T) {
	v := newEnv(t)
	m := v.manager(Settings{})
	for _, u := range []string{"", "ftp://host/file", "file:///etc/passwd", "javascript:alert(1)", "/relative", "http://"} {
		if _, err := m.Add([]AddRequest{{URL: u}}, AddOptions{}); !errors.Is(err, ErrInvalid) {
			t.Errorf("URL %q: want ErrInvalid, got %v", u, err)
		}
	}
	if len(m.List()) != 0 {
		t.Fatal("invalid URLs were queued")
	}
}

func TestEventsReachSubscribers(t *testing.T) {
	o := newOrigin(t, 100<<10)
	v := newEnv(t)
	m := v.manager(Settings{})
	sub := m.Subscribe()
	defer sub.Close()

	job := add(t, m, o.URL+"/e.bin", AddOptions{})
	waitStatus(t, m, job.ID, StatusDone)
	m.Remove(job.ID, true)

	var sawDone, sawRemove bool
	deadline := time.After(5 * time.Second)
	for !sawRemove {
		select {
		case ev := <-sub.C:
			if ev.Type == "job" && ev.Job.ID == job.ID && ev.Job.Status == StatusDone {
				sawDone = true
			}
			if ev.Type == "remove" && ev.ID == job.ID {
				sawRemove = true
			}
		case <-deadline:
			t.Fatal("events did not arrive")
		}
	}
	if !sawDone {
		t.Fatal("no event for the finished state")
	}
}
