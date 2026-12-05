package nodeclient

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"
)

func TestRetryInitialConfigTransientFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	attempts := 0
	err := RetryInitialConfig(ctx, func(context.Context) error {
		attempts++
		if attempts == 1 {
			return errors.New("temporary outage")
		}
		return nil
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil || attempts != 2 {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
}

func TestRetryInitialConfigStopsOnRevocationAndCancellation(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	attempts := 0
	err := RetryInitialConfig(context.Background(), func(context.Context) error {
		attempts++
		return &ResponseError{StatusCode: http.StatusForbidden}
	}, logger)
	if !AuthorizationRejected(err) || attempts != 1 {
		t.Fatalf("authorization rejection: attempts=%d err=%v", attempts, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	err = RetryInitialConfig(ctx, func(context.Context) error {
		cancel()
		return ctx.Err()
	}, logger)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}
