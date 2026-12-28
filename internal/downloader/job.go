package downloader

import (
	"context"
	"sync/atomic"
	"time"
)

type Status string

const (
	StatusQueued  Status = "queued"
	StatusRunning Status = "running"
	StatusPaused  Status = "paused"
	StatusDone    Status = "done"
	StatusFailed  Status = "failed"
)

// Segment is one byte range of a download that uses parallel connections.
type Segment struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`  // inclusive
	Done  int64 `json:"done"` // bytes written, counted from Start
}

// Job is the persisted record of a download.
type Job struct {
	ID            string            `json:"id"`
	URL           string            `json:"url"`
	Filename      string            `json:"filename"`
	NameFixed     bool              `json:"name_fixed"` // Filename is final and reserved on disk
	RequestedName string            `json:"requested_name,omitempty"`
	Folder        string            `json:"folder,omitempty"`
	Status        Status            `json:"status"`
	Error         string            `json:"error,omitempty"`
	Size          int64             `json:"size"` // -1 while unknown
	Downloaded    int64             `json:"downloaded"`
	Connections   int               `json:"connections"` // chosen when the job was created
	Resumable     bool              `json:"resumable"`
	Headers       map[string]string `json:"headers,omitempty"`
	ETag          string            `json:"etag,omitempty"`
	LastModified  string            `json:"last_modified,omitempty"`
	Segments      []Segment         `json:"segments,omitempty"`
	Source        string            `json:"source,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
	StartedAt     *time.Time        `json:"started_at,omitempty"`
	FinishedAt    *time.Time        `json:"finished_at,omitempty"`
}

// View is what the API exposes about a job. Request headers (cookies) are
// deliberately left out.
type View struct {
	ID                string     `json:"id"`
	URL               string     `json:"url"`
	Filename          string     `json:"filename"`
	Folder            string     `json:"folder,omitempty"`
	Status            Status     `json:"status"`
	Error             string     `json:"error,omitempty"`
	Size              int64      `json:"size"`
	Downloaded        int64      `json:"downloaded"`
	Speed             int64      `json:"speed"` // bytes per second
	ETA               int64      `json:"eta"`   // seconds, -1 when unknown
	Connections       int        `json:"connections"`
	ActiveConnections int        `json:"active_connections"`
	Resumable         bool       `json:"resumable"`
	Source            string     `json:"source,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	FinishedAt        *time.Time `json:"finished_at,omitempty"`
}

// entry is a job plus its runtime state. Everything except conns is guarded by
// Manager.mu.
type entry struct {
	Job
	active bool // a run goroutine owns the job's files
	cancel context.CancelFunc
	remove bool // removed while active: clean up when the goroutine exits

	conns     atomic.Int32
	speed     float64
	lastBytes int64
	lastTick  time.Time
}

func (e *entry) view() View {
	v := View{
		ID:          e.ID,
		URL:         e.URL,
		Filename:    e.Filename,
		Folder:      e.Folder,
		Status:      e.Status,
		Error:       e.Error,
		Size:        e.Size,
		Downloaded:  e.Downloaded,
		ETA:         -1,
		Connections: e.Connections,
		Resumable:   e.Resumable,
		Source:      e.Source,
		CreatedAt:   e.CreatedAt,
		FinishedAt:  e.FinishedAt,
	}
	if e.Status == StatusRunning {
		v.Speed = int64(e.speed)
		v.ActiveConnections = int(e.conns.Load())
		if v.Speed > 0 && e.Size > e.Downloaded {
			v.ETA = (e.Size - e.Downloaded) / v.Speed
		}
	}
	return v
}

// Event is a change pushed to subscribers.
type Event struct {
	Type string `json:"type"` // "job" or "remove"
	Job  *View  `json:"job,omitempty"`
	ID   string `json:"id,omitempty"`
}

// Subscription receives events until it is closed.
type Subscription struct {
	C      chan Event
	m      *Manager
	lagged atomic.Bool
}

// Lagged reports, once, that events were dropped because the subscriber was
// too slow. The subscriber should then reload the full list.
func (s *Subscription) Lagged() bool { return s.lagged.Swap(false) }

func (s *Subscription) Close() {
	s.m.mu.Lock()
	delete(s.m.subs, s)
	s.m.mu.Unlock()
}
