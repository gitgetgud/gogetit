// Package downloader is the download engine: a persistent queue of HTTP
// downloads with per-job parallel connections, resume and retries.
package downloader

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"gogetit/internal/store"
)

const (
	// MaxConnections is the most parallel connections a single job may use.
	MaxConnections = 16
	// MaxConcurrentLimit is the most jobs that may run at once.
	MaxConcurrentLimit = 20

	tickInterval = 500 * time.Millisecond
	saveInterval = 2 * time.Second
	userAgent    = "Mozilla/5.0 (compatible; gogetit)"
)

var (
	ErrNotFound     = errors.New("download not found")
	ErrInvalidState = errors.New("download is not in a state that allows this")
	ErrInvalid      = errors.New("invalid request")
)

// Settings can be changed at runtime from the web UI.
type Settings struct {
	MaxConcurrent      int   `json:"max_concurrent"`      // jobs running at once
	DefaultConnections int   `json:"default_connections"` // used when a job does not choose
	SpeedLimit         int64 `json:"speed_limit"`         // bytes per second over all jobs, 0 = unlimited
}

func (s Settings) Validate() error {
	switch {
	case s.MaxConcurrent < 1 || s.MaxConcurrent > MaxConcurrentLimit:
		return fmt.Errorf("%w: max_concurrent must be between 1 and %d", ErrInvalid, MaxConcurrentLimit)
	case s.DefaultConnections < 1 || s.DefaultConnections > MaxConnections:
		return fmt.Errorf("%w: default_connections must be between 1 and %d", ErrInvalid, MaxConnections)
	case s.SpeedLimit < 0:
		return fmt.Errorf("%w: speed_limit must not be negative", ErrInvalid)
	}
	return nil
}

type Options struct {
	Dir       string            // download directory
	Jobs      *store.File       // job list
	Settings  *store.File       // saved settings
	Defaults  Settings          // used until settings are saved
	Transport http.RoundTripper // optional, for tests
	Logger    *slog.Logger
}

// AddRequest describes one URL to download.
type AddRequest struct {
	URL      string
	Filename string            // optional name override
	Headers  map[string]string // extra request headers (Cookie, Referer, User-Agent)
}

// AddOptions apply to every URL of one Add call.
type AddOptions struct {
	Folder      string // optional subfolder of the download directory
	Connections int    // parallel connections, 0 = server default
	Source      string // who queued it
}

type Manager struct {
	dir          string
	client       *http.Client
	limiter      Limiter
	jobsFile     *store.File
	settingsFile *store.File
	log          *slog.Logger

	// Tunables, changed only by tests.
	minSegment   int64
	maxRetries   int
	retryBase    time.Duration
	stallTimeout time.Duration

	mu       sync.Mutex
	entries  map[string]*entry
	order    []string // creation order
	settings Settings
	subs     map[*Subscription]struct{}
	active   int  // run goroutines alive
	dirty    bool // progress not yet saved
	closing  bool

	saveMu sync.Mutex
	saveCh chan struct{}
	stop   chan struct{}
	runs   sync.WaitGroup
	bg     sync.WaitGroup
}

func New(o Options) (*Manager, error) { return newManager(o, nil) }

// newManager lets tests adjust the tunables before any job starts.
func newManager(o Options, tune func(*Manager)) (*Manager, error) {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Transport == nil {
		o.Transport = newTransport()
	}
	if err := o.Defaults.Validate(); err != nil {
		return nil, err
	}
	m := &Manager{
		dir:          o.Dir,
		client:       &http.Client{Transport: o.Transport},
		jobsFile:     o.Jobs,
		settingsFile: o.Settings,
		log:          o.Logger,
		minSegment:   1 << 20,
		maxRetries:   5,
		retryBase:    time.Second,
		stallTimeout: 60 * time.Second,
		entries:      map[string]*entry{},
		settings:     o.Defaults,
		subs:         map[*Subscription]struct{}{},
		saveCh:       make(chan struct{}, 1),
		stop:         make(chan struct{}),
	}

	var saved Settings
	if found, err := o.Settings.Load(&saved); err != nil {
		return nil, fmt.Errorf("reading settings: %w", err)
	} else if found && saved.Validate() == nil {
		m.settings = saved
	}
	m.limiter.SetRate(m.settings.SpeedLimit)

	var jobs []Job
	if _, err := o.Jobs.Load(&jobs); err != nil {
		return nil, fmt.Errorf("reading job list: %w", err)
	}
	for _, j := range jobs {
		if j.ID == "" || m.entries[j.ID] != nil {
			continue
		}
		if j.Status == StatusRunning { // interrupted by a restart
			j.Status = StatusQueued
		}
		m.entries[j.ID] = &entry{Job: j}
		m.order = append(m.order, j.ID)
	}

	if tune != nil {
		tune(m)
	}
	m.bg.Go(m.loop)
	m.mu.Lock()
	m.scheduleLocked()
	m.mu.Unlock()
	return m, nil
}

// newTransport builds the HTTP transport used for downloads. HTTP/2 is
// disabled on purpose: it would multiplex a job's "parallel connections" over
// a single TCP connection. Compression is disabled so byte ranges and sizes
// refer to the file as stored.
func newTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   MaxConnections,
		DisableCompression:    true,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
}

// ValidateURL accepts absolute http and https URLs only.
func ValidateURL(raw string) error {
	if len(raw) > 8192 {
		return fmt.Errorf("%w: URL is too long", ErrInvalid)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("%w: %q is not an http(s) URL", ErrInvalid, raw)
	}
	return nil
}

// Add queues downloads. Connections is fixed for the lifetime of each job.
func (m *Manager) Add(items []AddRequest, o AddOptions) ([]View, error) {
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: no URLs given", ErrInvalid)
	}
	for _, it := range items {
		if err := ValidateURL(it.URL); err != nil {
			return nil, err
		}
	}
	folder := ""
	if o.Folder != "" {
		if folder = SanitizeName(o.Folder); folder == "" {
			return nil, fmt.Errorf("%w: folder name is not usable", ErrInvalid)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing {
		return nil, errors.New("server is shutting down")
	}
	conns := o.Connections
	if conns == 0 {
		conns = m.settings.DefaultConnections
	}
	if conns < 1 || conns > MaxConnections {
		return nil, fmt.Errorf("%w: connections must be between 1 and %d", ErrInvalid, MaxConnections)
	}

	now := time.Now().UTC()
	added := make([]*entry, 0, len(items))
	for _, it := range items {
		e := &entry{Job: Job{
			ID:            newID(),
			URL:           it.URL,
			Filename:      provisionalName(it.Filename, it.URL),
			RequestedName: SanitizeName(it.Filename),
			Folder:        folder,
			Status:        StatusQueued,
			Size:          -1,
			Connections:   conns,
			Headers:       it.Headers,
			Source:        o.Source,
			CreatedAt:     now,
		}}
		m.entries[e.ID] = e
		m.order = append(m.order, e.ID)
		added = append(added, e)
	}
	m.scheduleLocked()
	views := make([]View, len(added))
	for i, e := range added {
		views[i] = e.view()
		if e.Status == StatusQueued { // started jobs were announced by the scheduler
			m.emitJobLocked(e)
		}
	}
	m.requestSave()
	return views, nil
}

// List returns every job in the order it was added.
func (m *Manager) List() []View {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]View, 0, len(m.order))
	for _, id := range m.order {
		out = append(out, m.entries[id].view())
	}
	return out
}

func (m *Manager) Pause(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[id]
	if e == nil {
		return ErrNotFound
	}
	if e.Status != StatusQueued && e.Status != StatusRunning {
		return ErrInvalidState
	}
	e.Status = StatusPaused
	if e.cancel != nil {
		e.cancel()
	}
	m.changedLocked(e)
	return nil
}

// Resume puts a paused job back in the queue.
func (m *Manager) Resume(id string) error { return m.requeue(id, StatusPaused) }

// Retry puts a failed job back in the queue; data already on disk is kept.
func (m *Manager) Retry(id string) error { return m.requeue(id, StatusFailed) }

func (m *Manager) requeue(id string, from Status) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[id]
	if e == nil {
		return ErrNotFound
	}
	if e.Status != from {
		return ErrInvalidState
	}
	e.Status = StatusQueued
	e.Error = ""
	e.FinishedAt = nil
	m.changedLocked(e)
	m.scheduleLocked()
	return nil
}

// Remove drops a job from the list. Partial data is always deleted; the
// finished file only when deleteFile is set.
func (m *Manager) Remove(id string, deleteFile bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[id]
	if e == nil {
		return ErrNotFound
	}
	delete(m.entries, id)
	m.order = slices.DeleteFunc(m.order, func(s string) bool { return s == id })
	if e.active {
		// The run goroutine still owns the files; it cleans up on exit.
		e.remove = true
		e.cancel()
	} else {
		m.deleteFiles(e, deleteFile && e.Status == StatusDone)
	}
	m.emitLocked(Event{Type: "remove", ID: id})
	m.requestSave()
	return nil
}

// ClearFinished drops completed jobs from the list and keeps their files.
func (m *Manager) ClearFinished() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	m.order = slices.DeleteFunc(m.order, func(id string) bool {
		if m.entries[id].Status != StatusDone {
			return false
		}
		delete(m.entries, id)
		m.emitLocked(Event{Type: "remove", ID: id})
		n++
		return true
	})
	if n > 0 {
		m.requestSave()
	}
	return n
}

func (m *Manager) Settings() Settings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings
}

func (m *Manager) SetSettings(s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if err := m.settingsFile.Save(s); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settings = s
	m.limiter.SetRate(s.SpeedLimit)
	m.scheduleLocked()
	return nil
}

func (m *Manager) Subscribe() *Subscription {
	s := &Subscription{C: make(chan Event, 256), m: m}
	m.mu.Lock()
	m.subs[s] = struct{}{}
	m.mu.Unlock()
	return s
}

// Close stops all downloads, keeping their progress, and saves the job list.
// Jobs that were running are picked up again on the next start.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return
	}
	m.closing = true
	for _, e := range m.entries {
		if e.cancel != nil {
			e.cancel()
		}
	}
	m.mu.Unlock()
	m.runs.Wait()
	close(m.stop)
	m.bg.Wait()
	m.persist()
}

// scheduleLocked starts queued jobs, oldest first, while there are free slots.
func (m *Manager) scheduleLocked() {
	if m.closing {
		return
	}
	for _, id := range m.order {
		if m.active >= m.settings.MaxConcurrent {
			return
		}
		e := m.entries[id]
		if e.Status != StatusQueued || e.active {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		now := time.Now().UTC()
		e.Status = StatusRunning
		e.Error = ""
		e.StartedAt = &now
		e.active = true
		e.cancel = cancel
		e.speed = 0
		e.lastBytes = e.Downloaded
		e.lastTick = now
		m.active++
		m.emitJobLocked(e)
		m.runs.Go(func() { m.run(ctx, e) })
	}
}

// run owns a job from start until it stops for any reason.
func (m *Manager) run(ctx context.Context, e *entry) {
	err := m.download(ctx, e)

	m.mu.Lock()
	defer m.mu.Unlock()
	e.active = false
	e.cancel()
	e.cancel = nil
	e.speed = 0
	m.active--

	switch {
	case e.remove:
		// Whatever was produced goes, including a file finished at the last moment.
		m.deleteFiles(e, err == nil)
	case err == nil:
		now := time.Now().UTC()
		e.Status = StatusDone
		e.Error = ""
		e.FinishedAt = &now
		e.Headers = nil // cookies are not kept longer than needed
		e.Segments = nil
		if e.Size < 0 {
			e.Size = e.Downloaded
		}
		m.log.Info("download finished", "id", e.ID, "file", e.Filename, "bytes", e.Size)
	case m.closing:
		// Stays "running" on disk and is re-queued on the next start.
	case e.Status != StatusRunning:
		// Paused by the user (and possibly queued again already).
	default:
		now := time.Now().UTC()
		e.Status = StatusFailed
		e.Error = describe(err)
		e.FinishedAt = &now
		m.log.Warn("download failed", "id", e.ID, "url", e.URL, "err", e.Error)
	}
	if !e.remove {
		m.emitJobLocked(e)
	}
	m.requestSave()
	m.scheduleLocked()
}

// loop publishes progress and saves state periodically.
func (m *Manager) loop() {
	t := time.NewTicker(tickInterval)
	defer t.Stop()
	lastSave := time.Now()
	for {
		select {
		case <-m.stop:
			return
		case <-m.saveCh:
			m.persist()
			lastSave = time.Now()
		case now := <-t.C:
			m.mu.Lock()
			for _, e := range m.entries {
				if !e.active {
					continue
				}
				if dt := now.Sub(e.lastTick).Seconds(); dt > 0 {
					inst := max(float64(e.Downloaded-e.lastBytes)/dt, 0)
					if e.speed == 0 {
						e.speed = inst
					} else {
						e.speed = 0.7*e.speed + 0.3*inst
					}
					e.lastBytes, e.lastTick = e.Downloaded, now
				}
				m.emitJobLocked(e)
			}
			save := m.dirty && now.Sub(lastSave) >= saveInterval
			m.mu.Unlock()
			if save {
				m.persist()
				lastSave = now
			}
		}
	}
}

// persist writes the job list to disk.
func (m *Manager) persist() {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	jobs := make([]Job, 0, len(m.order))
	for _, id := range m.order {
		j := m.entries[id].Job
		j.Segments = slices.Clone(j.Segments)
		jobs = append(jobs, j)
	}
	m.dirty = false
	m.mu.Unlock()
	if err := m.jobsFile.Save(jobs); err != nil {
		m.log.Error("saving job list", "err", err)
	}
}

// requestSave asks the background loop to save soon.
func (m *Manager) requestSave() {
	select {
	case m.saveCh <- struct{}{}:
	default:
	}
}

func (m *Manager) changedLocked(e *entry) {
	m.emitJobLocked(e)
	m.requestSave()
}

func (m *Manager) emitJobLocked(e *entry) {
	v := e.view()
	m.emitLocked(Event{Type: "job", Job: &v})
}

func (m *Manager) emitLocked(ev Event) {
	for s := range m.subs {
		select {
		case s.C <- ev:
		default:
			s.lagged.Store(true)
		}
	}
}

// deleteFiles removes a job's partial file and, if asked, its finished file.
func (m *Manager) deleteFiles(e *entry, final bool) {
	if !e.NameFixed {
		return
	}
	dir := filepath.Join(m.dir, e.Folder)
	os.Remove(filepath.Join(dir, e.Filename+partSuffix))
	if final {
		os.Remove(filepath.Join(dir, e.Filename))
	}
	if e.Folder != "" {
		os.Remove(dir) // only succeeds when the folder is empty
	}
}

// uniqueNameLocked returns name, or "name (n)", such that it collides with
// nothing on disk and with no other unfinished job.
func (m *Manager) uniqueNameLocked(e *entry, name string) string {
	dir := filepath.Join(m.dir, e.Folder)
	taken := func(n string) bool {
		if exists(filepath.Join(dir, n)) || exists(filepath.Join(dir, n+partSuffix)) {
			return true
		}
		for _, o := range m.entries {
			if o != e && o.NameFixed && o.Status != StatusDone && o.Folder == e.Folder && o.Filename == n {
				return true
			}
		}
		return false
	}
	if !taken(name) {
		return name
	}
	base, ext := splitExt(name)
	for i := 1; ; i++ {
		if c := fmt.Sprintf("%s (%d)%s", base, i, ext); !taken(c) {
			return c
		}
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// describe turns an error into something short enough for the UI.
func describe(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "connection closed before the download finished"
	case errors.Is(err, context.Canceled):
		return "connection stalled"
	}
	return err.Error()
}
