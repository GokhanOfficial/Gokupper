package rclone

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestGateHonorsLatestCooldownAndCancellation(t *testing.T) {
	var gate Gate
	gate.Trip(time.Hour)
	gate.Trip(time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := gate.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shorter trip released the gate or cancellation was lost: %v", err)
	}

	var short Gate
	short.Trip(20 * time.Millisecond)
	openCtx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if err := short.Wait(openCtx); err != nil {
		t.Fatalf("gate did not open after cooldown: %v", err)
	}
}
