package rclone

import (
	"context"
	"sync"
	"time"
)

// Gate holds new archive attempts until the latest remote cooldown expires.
// Its zero value is ready to use.
type Gate struct {
	mu    sync.Mutex
	until time.Time
}

// Trip extends the cooldown if d sets a later deadline.
func (g *Gate) Trip(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if until := time.Now().Add(d); until.After(g.until) {
		g.until = until
	}
}

// Wait blocks until the cooldown expires or ctx is canceled.
func (g *Gate) Wait(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		g.mu.Lock()
		delay := time.Until(g.until)
		g.mu.Unlock()
		if delay <= 0 {
			return ctx.Err()
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
			// A concurrent Trip may have extended the deadline.
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}
