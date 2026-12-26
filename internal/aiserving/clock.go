package aiserving

import (
	"context"
	"time"
)

// Clock is the time a switch goes by.
type Clock interface {
	Now() time.Time
	// Wait returns after d, or with an error when ctx ends first.
	Wait(ctx context.Context, d time.Duration) error
	// Limit returns a context that ends after d.
	Limit(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
}

// SystemClock is the clock of the machine.
type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

func (SystemClock) Wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (SystemClock) Limit(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}
