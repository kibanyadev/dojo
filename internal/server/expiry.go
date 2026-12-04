package server

import (
	"context"
	"log/slog"
	"time"
)

const defaultExpirySeconds = 600

// ParseExpiryInterval reads DOJO_EXPIRY_INTERVAL_SECONDS, how often the API sweeps expired labs
// (design 3.8; default 600).
func ParseExpiryInterval(get func(string) string) (time.Duration, error) {
	secs, err := envInt(get, "DOJO_EXPIRY_INTERVAL_SECONDS", defaultExpirySeconds, 3600)
	if err != nil {
		return 0, err
	}
	return time.Duration(secs) * time.Second, nil
}

// Expirer runs one expiry sweep and returns how many labs it expired.
type Expirer interface {
	ExpireLabs(ctx context.Context) (int, error)
}

// RunExpiry sweeps once at startup, then every interval until ctx ends. A failed sweep is logged
// and retried next tick.
func RunExpiry(ctx context.Context, e Expirer, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		n, err := e.ExpireLabs(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			slog.Error("expiry sweep failed", "error", err)
		case n > 0:
			slog.Info("expired stale labs", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
