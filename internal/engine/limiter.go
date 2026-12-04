package engine

import (
	"context"
	"sync"
	"time"
)

// Limiter is a token bucket shared by any number of connections.
type Limiter struct {
	mu     sync.Mutex
	rate   float64 // bytes per second; 0 = unlimited
	tokens float64
	last   time.Time
}

func NewLimiter(rate int64) *Limiter { return &Limiter{rate: float64(rate), last: time.Now()} }

func (l *Limiter) SetRate(rate int64) {
	l.mu.Lock()
	l.rate = float64(rate)
	if l.tokens > l.rate/2 {
		l.tokens = l.rate / 2
	}
	l.mu.Unlock()
}

func (l *Limiter) Rate() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return int64(l.rate)
}

// Wait consumes n bytes worth of tokens, sleeping if the bucket is in debt.
func (l *Limiter) Wait(ctx context.Context, n int64) error {
	if l == nil || n <= 0 {
		return nil
	}
	l.mu.Lock()
	if l.rate <= 0 {
		l.mu.Unlock()
		return nil
	}
	now := time.Now()
	l.tokens += now.Sub(l.last).Seconds() * l.rate
	burst := l.rate / 4
	if l.tokens > burst {
		l.tokens = burst
	}
	l.last = now
	l.tokens -= float64(n)
	var wait time.Duration
	if l.tokens < 0 {
		wait = time.Duration(-l.tokens / l.rate * float64(time.Second))
	}
	l.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
