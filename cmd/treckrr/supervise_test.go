package main

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

func TestSuperviseReturnsWorkerAndDrainFailures(t *testing.T) {
	failure := errors.New("worker failure")
	drainFailure := errors.New("drain failure")
	for _, tc := range []struct {
		name                   string
		lease, listener, drain error
	}{
		{name: "signal"},
		{name: "lease", lease: failure},
		{name: "listener", listener: failure},
		{name: "failed worker and drain", lease: failure, drain: drainFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			if tc.lease == nil && tc.listener == nil {
				stop()
			}
			closed := make(chan struct{})
			err := supervise(ctx, stop, func() error {
				if tc.lease == nil {
					<-ctx.Done()
				}
				return tc.lease
			}, func() error {
				if tc.listener != nil {
					return tc.listener
				}
				<-closed
				return http.ErrServerClosed
			}, func() error {
				close(closed)
				return tc.drain
			})
			if errors.Is(err, failure) != (tc.lease != nil || tc.listener != nil) || errors.Is(err, drainFailure) != (tc.drain != nil) {
				t.Fatalf("unexpected shutdown result: %v", err)
			}
			if tc.name == "signal" && err != nil {
				t.Fatal(err)
			}
		})
	}
}
