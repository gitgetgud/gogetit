package downloader

import (
	"context"
	"sync"
	"time"
)

// Limiter is a token bucket shared by every connection of every download.
type Limiter struct {
	mu    sync.Mutex
	rate  int64 // bytes per second, 0 = unlimited
	avail float64
	last  time.Time
}

func (l *Limiter) SetRate(bytesPerSecond int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rate = max(bytesPerSecond, 0)
	l.avail = 0
	l.last = time.Now()
}

func (l *Limiter) Rate() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rate
}

// Wait accounts for n bytes that were just transferred and sleeps for as long
// as it takes to stay under the limit.
func (l *Limiter) Wait(ctx context.Context, n int) error {
	l.mu.Lock()
	if l.rate <= 0 {
		l.mu.Unlock()
		return nil
	}
	now := time.Now()
	l.avail += now.Sub(l.last).Seconds() * float64(l.rate)
	l.last = now
	if burst := float64(l.rate) / 4; l.avail > burst {
		l.avail = burst
	}
	l.avail -= float64(n)
	var wait time.Duration
	if l.avail < 0 {
		wait = time.Duration(-l.avail / float64(l.rate) * float64(time.Second))
	}
	l.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	return sleep(ctx, wait)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
