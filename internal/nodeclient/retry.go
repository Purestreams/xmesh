package nodeclient

import (
	"context"
	"log/slog"
	"time"
)

// RetryInitialConfig keeps transient Controller outages from preventing startup.
// An explicit rejection is returned immediately rather than masking revoked credentials.
func RetryInitialConfig(ctx context.Context, refresh func(context.Context) error, logger *slog.Logger) error {
	delay := time.Second
	for {
		err := refresh(ctx)
		if err == nil || ctx.Err() != nil || AuthorizationRejected(err) {
			return err
		}
		logger.Warn("initial controller configuration unavailable; retrying", "error", err, "delay", delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		delay = min(delay*2, 30*time.Second)
	}
}
