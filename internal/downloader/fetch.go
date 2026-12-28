package downloader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const partSuffix = ".part"

// errRestart means the data on disk can no longer be continued (the remote
// file changed, or the server stopped honouring ranges) and the download has
// to start over.
var errRestart = errors.New("remote file changed while downloading")

// httpError is a response status that is not usable.
type httpError struct {
	code   int
	status string
}

func (e *httpError) Error() string { return "server answered " + e.status }

// permanentError wraps failures that retrying cannot fix, such as a full disk.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// permanent reports whether retrying the same request is pointless.
func permanent(err error) bool {
	var pe *permanentError
	if errors.As(err, &pe) {
		return true
	}
	var he *httpError
	if errors.As(err, &he) {
		return he.code < 500 && he.code != http.StatusRequestTimeout && he.code != http.StatusTooManyRequests
	}
	return false
}

// snap is a consistent copy of the job fields a request needs.
type snap struct {
	url         string
	headers     map[string]string
	validator   string // If-Range value
	nameFixed   bool
	partPath    string
	size        int64
	connections int
	segments    []Segment
}

func (m *Manager) snapshot(e *entry) snap {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := snap{
		url:         e.URL,
		headers:     maps.Clone(e.Headers),
		nameFixed:   e.NameFixed,
		size:        e.Size,
		connections: e.Connections,
		segments:    slices.Clone(e.Segments),
	}
	if e.NameFixed {
		s.partPath = filepath.Join(m.dir, e.Folder, e.Filename+partSuffix)
	}
	// If-Range needs a strong validator; weak ETags do not qualify.
	switch {
	case e.ETag != "" && !strings.HasPrefix(e.ETag, "W/"):
		s.validator = e.ETag
	case e.LastModified != "":
		s.validator = e.LastModified
	}
	return s
}

// response couples a response with the cancel func of its request, which is
// how a stalled body read gets aborted.
type response struct {
	*http.Response
	cancel context.CancelFunc
}

func (r *response) close() {
	r.Body.Close()
	r.cancel()
}

func (r *response) httpError() error {
	return &httpError{code: r.StatusCode, status: r.Status}
}

// get sends a GET for the job, optionally for a byte range.
func (m *Manager) get(ctx context.Context, s snap, byteRange string) (*response, error) {
	rctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, s.url, nil)
	if err != nil {
		cancel()
		return nil, &permanentError{err}
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "identity")
	for k, v := range s.headers {
		req.Header.Set(k, v)
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
		if s.validator != "" {
			req.Header.Set("If-Range", s.validator)
		}
	}
	resp, err := m.client.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	return &response{Response: resp, cancel: cancel}, nil
}

// download runs a job to completion, starting over when the partial data
// turns out to be unusable.
func (m *Manager) download(ctx context.Context, e *entry) error {
	for restarts := 0; ; restarts++ {
		// A second restart means ranges are unreliable here: stop using them.
		err := m.downloadOnce(ctx, e, restarts >= 2)
		if err == nil {
			return m.finalize(e)
		}
		if !errors.Is(err, errRestart) || restarts >= 2 || ctx.Err() != nil {
			return err
		}
		m.log.Info("restarting download from scratch", "id", e.ID)
		m.resetPartial(e)
	}
}

func (m *Manager) downloadOnce(ctx context.Context, e *entry, forceSingle bool) error {
	s := m.snapshot(e)
	if len(s.segments) > 0 {
		return m.runSegments(ctx, e) // continue a parallel download
	}
	resuming := s.nameFixed && fileSize(s.partPath) > 0
	if s.connections > 1 && !forceSingle && !resuming {
		resp, err := m.probe(ctx, e)
		switch {
		case err != nil:
			if ctx.Err() != nil || !permanent(err) {
				return err
			}
			// The server may just dislike the range probe; a plain GET tells.
		case resp.StatusCode == http.StatusPartialContent:
			_, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
			if segs := planSegments(total, s.connections, m.minSegment); ok && segs != nil {
				return m.startSegments(ctx, e, resp, total, segs)
			}
			resp.close() // too small to split
		default:
			// No range support: the probe response already is the whole file.
			return m.runSingle(ctx, e, resp)
		}
	}
	return m.runSingle(ctx, e, nil)
}

// probe asks for the first byte to learn the size and whether ranges work.
// It returns a 200 (ranges ignored) or 206 response with the body still open.
func (m *Manager) probe(ctx context.Context, e *entry) (*response, error) {
	for fails := 1; ; fails++ {
		resp, err := m.probeOnce(ctx, e)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if permanent(err) || fails > m.maxRetries {
			return nil, err
		}
		if err := sleep(ctx, m.backoff(fails)); err != nil {
			return nil, err
		}
	}
}

func (m *Manager) probeOnce(ctx context.Context, e *entry) (*response, error) {
	s := m.snapshot(e)
	s.validator = ""
	resp, err := m.get(ctx, s, "bytes=0-0")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		// Typical for an empty file.
		resp.close()
		if resp, err = m.get(ctx, s, ""); err != nil {
			return nil, err
		}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		resp.close()
		return nil, resp.httpError()
	}
	return resp, nil
}

// planSegments splits size bytes into at most n ranges of at least minSeg
// bytes. It returns nil when the file is not worth splitting.
func planSegments(size int64, n int, minSeg int64) []Segment {
	if size <= 0 {
		return nil
	}
	if most := size / minSeg; int64(n) > most {
		n = int(most)
	}
	if n < 2 {
		return nil
	}
	chunk := size / int64(n)
	segs := make([]Segment, n)
	for i := range segs {
		segs[i] = Segment{Start: int64(i) * chunk, End: int64(i+1)*chunk - 1}
	}
	segs[n-1].End = size - 1
	return segs
}

// startSegments sets up a fresh parallel download after a successful probe.
func (m *Manager) startSegments(ctx context.Context, e *entry, probe *response, total int64, segs []Segment) error {
	part, err := m.adopt(e, probe.Response, total, 0, true)
	probe.close()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return &permanentError{err}
	}
	err = f.Truncate(total)
	f.Close()
	if err != nil {
		return &permanentError{err}
	}
	m.mu.Lock()
	e.Segments = segs
	m.mu.Unlock()
	m.requestSave()
	return m.runSegments(ctx, e)
}

// runSegments downloads every unfinished segment on its own connection.
func (m *Manager) runSegments(ctx context.Context, e *entry) error {
	s := m.snapshot(e)
	f, err := os.OpenFile(s.partPath, os.O_WRONLY, 0o644)
	if err != nil {
		return errRestart // partial file is gone
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Size() != s.size {
		return errRestart
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg    sync.WaitGroup
		once  sync.Once
		first error
	)
	for i, seg := range s.segments {
		if seg.Start+seg.Done > seg.End {
			continue
		}
		wg.Go(func() {
			if err := m.segmentWorker(ctx, e, f, i); err != nil {
				once.Do(func() { first = err })
				cancel() // one segment giving up stops the others
			}
		})
	}
	wg.Wait()
	return first
}

func (m *Manager) segmentWorker(ctx context.Context, e *entry, f *os.File, i int) error {
	fails, delay := 0, 0
	seen := int64(-1)
	for {
		n, err := m.segmentAttempt(ctx, e, f, i)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var pe *permanentError
		if errors.Is(err, errRestart) || errors.As(err, &pe) {
			return err
		}
		// Servers that cap connections per client answer the surplus ones
		// with errors. As long as the job as a whole moves, keep waiting for
		// a free slot instead of failing the download.
		if total := m.downloaded(e); n > 0 || total != seen {
			fails = 0
			seen = total
		}
		if n > 0 {
			delay = 0
		}
		fails++
		delay++
		if fails > m.maxRetries {
			return err
		}
		if err := sleep(ctx, m.backoff(delay)); err != nil {
			return err
		}
	}
}

func (m *Manager) segmentAttempt(ctx context.Context, e *entry, f *os.File, i int) (int64, error) {
	s := m.snapshot(e)
	seg := s.segments[i]
	pos := seg.Start + seg.Done
	if pos > seg.End {
		return 0, nil
	}
	resp, err := m.get(ctx, s, fmt.Sprintf("bytes=%d-%d", pos, seg.End))
	if err != nil {
		return 0, err
	}
	defer resp.close()
	if resp.StatusCode == http.StatusOK {
		return 0, errRestart // If-Range mismatch, or ranges no longer honoured
	}
	if resp.StatusCode != http.StatusPartialContent {
		return 0, resp.httpError()
	}
	start, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
	if !ok || start != pos || (total >= 0 && total != s.size) {
		return 0, errRestart
	}
	need := seg.End - pos + 1
	n, err := m.copyBody(ctx, e, resp, f, pos, need, i)
	if err != nil {
		return n, err
	}
	if n < need {
		return n, io.ErrUnexpectedEOF
	}
	return n, nil
}

// runSingle downloads over one connection, resuming where possible. first is
// an already open full response (from a probe), if there is one.
func (m *Manager) runSingle(ctx context.Context, e *entry, first *response) error {
	fails := 0
	for {
		n, err := m.singleAttempt(ctx, e, first)
		first = nil
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errRestart) || permanent(err) {
			return err
		}
		if n > 0 {
			fails = 0
		}
		fails++
		if fails > m.maxRetries {
			return err
		}
		m.log.Info("retrying download", "id", e.ID, "attempt", fails, "err", describe(err))
		if err := sleep(ctx, m.backoff(fails)); err != nil {
			return err
		}
	}
}

func (m *Manager) singleAttempt(ctx context.Context, e *entry, resp *response) (int64, error) {
	s := m.snapshot(e)
	var offset int64
	if resp == nil {
		if s.nameFixed {
			offset = fileSize(s.partPath)
		}
		byteRange := ""
		if offset > 0 {
			byteRange = fmt.Sprintf("bytes=%d-", offset)
		}
		var err error
		if resp, err = m.get(ctx, s, byteRange); err != nil {
			return 0, err
		}
	}
	defer resp.close()

	size := resp.ContentLength
	resumable := strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes")
	switch {
	case resp.StatusCode == http.StatusOK:
		offset = 0 // a full response, whether or not a range was asked for
	case resp.StatusCode == http.StatusPartialContent && offset > 0:
		start, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != offset {
			return 0, errRestart
		}
		size, resumable = total, true
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && offset > 0:
		if s.size > 0 && offset == s.size {
			return 0, nil // everything was already on disk
		}
		return 0, errRestart
	default:
		return 0, resp.httpError()
	}

	part, err := m.adopt(e, resp.Response, size, offset, resumable)
	if err != nil {
		return 0, err
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, &permanentError{err}
	}
	defer f.Close()
	if err := f.Truncate(offset); err != nil {
		return 0, &permanentError{err}
	}

	n, err := m.copyBody(ctx, e, resp, f, offset, -1, -1)
	if err != nil {
		return n, err
	}
	if size >= 0 && offset+n != size {
		return n, io.ErrUnexpectedEOF
	}
	return n, nil
}

// copyBody streams a response body into f at offset off, at most limit bytes
// (limit < 0: until EOF). seg is the segment to credit, or -1.
func (m *Manager) copyBody(ctx context.Context, e *entry, resp *response, f *os.File, off, limit int64, seg int) (int64, error) {
	e.conns.Add(1)
	defer e.conns.Add(-1)

	// A connection that delivers nothing for stallTimeout is abandoned by
	// cancelling its request; the caller then retries from where it stopped.
	stall := time.AfterFunc(m.stallTimeout, resp.cancel)
	defer stall.Stop()

	buf := make([]byte, 64<<10)
	var written int64
	for {
		want := int64(len(buf))
		if limit >= 0 {
			want = min(want, limit-written)
			if want == 0 {
				return written, nil
			}
		}
		if rate := m.limiter.Rate(); rate > 0 {
			want = min(want, max(rate/8, 1024)) // small reads keep a low limit smooth
		}
		n, err := resp.Body.Read(buf[:want])
		if n > 0 {
			stall.Reset(m.stallTimeout)
			if _, werr := f.WriteAt(buf[:n], off+written); werr != nil {
				return written, &permanentError{werr}
			}
			written += int64(n)
			m.addProgress(e, seg, int64(n))
			if lerr := m.limiter.Wait(ctx, n); lerr != nil {
				return written, lerr
			}
		}
		if err == io.EOF {
			return written, nil
		}
		if err != nil {
			return written, err
		}
	}
}

func (m *Manager) addProgress(e *entry, seg int, n int64) {
	m.mu.Lock()
	e.Downloaded += n
	if seg >= 0 {
		e.Segments[seg].Done += n
	}
	m.dirty = true
	m.mu.Unlock()
}

func (m *Manager) downloaded(e *entry) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return e.Downloaded
}

// adopt records what a response says about the remote file and settles the
// local file name on first contact. It returns the path of the .part file.
func (m *Manager) adopt(e *entry, resp *http.Response, size, downloaded int64, resumable bool) (string, error) {
	dir := filepath.Join(m.dir, e.Folder)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", &permanentError{err}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !e.NameFixed {
		e.Filename = m.uniqueNameLocked(e, pickName(e.RequestedName, resp))
		e.NameFixed = true
	}
	e.Size = size
	e.Downloaded = downloaded
	e.Resumable = resumable
	e.ETag = resp.Header.Get("ETag")
	e.LastModified = resp.Header.Get("Last-Modified")
	m.changedLocked(e)
	return filepath.Join(dir, e.Filename+partSuffix), nil
}

// resetPartial throws away what was downloaded so far.
func (m *Manager) resetPartial(e *entry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.NameFixed {
		os.Remove(filepath.Join(m.dir, e.Folder, e.Filename+partSuffix))
	}
	e.Segments = nil
	e.Downloaded = 0
	e.ETag, e.LastModified = "", ""
	m.changedLocked(e)
}

// finalize moves the finished .part file to its final name.
func (m *Manager) finalize(e *entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	dir := filepath.Join(m.dir, e.Folder)
	part := filepath.Join(dir, e.Filename+partSuffix)
	if exists(filepath.Join(dir, e.Filename)) {
		// Something else created a file with our name in the meantime.
		base, ext := splitExt(e.Filename)
		for i := 1; ; i++ {
			c := fmt.Sprintf("%s (%d)%s", base, i, ext)
			if !exists(filepath.Join(dir, c)) && !exists(filepath.Join(dir, c+partSuffix)) {
				e.Filename = c
				break
			}
		}
	}
	if err := os.Rename(part, filepath.Join(dir, e.Filename)); err != nil {
		return &permanentError{err}
	}
	return nil
}

func (m *Manager) backoff(attempt int) time.Duration {
	d := m.retryBase << min(attempt-1, 4)
	return min(d, 15*m.retryBase)
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// parseContentRange reads "bytes start-end/total". total is -1 for "*".
func parseContentRange(h string) (start, total int64, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(h), "bytes ")
	if !found {
		return 0, 0, false
	}
	span, tot, found := strings.Cut(rest, "/")
	if !found {
		return 0, 0, false
	}
	from, _, found := strings.Cut(span, "-")
	if !found {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(strings.TrimSpace(from), 10, 64)
	if err != nil {
		return 0, 0, false
	}
	total = -1
	if tot = strings.TrimSpace(tot); tot != "*" {
		if total, err = strconv.ParseInt(tot, 10, 64); err != nil {
			return 0, 0, false
		}
	}
	return start, total, true
}
