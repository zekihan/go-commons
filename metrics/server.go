package metrics

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

const shutdownTimeout = 5 * time.Second

// Server returns an HTTP server serving only Handler at /metrics on addr.
// Serve metrics on a separate, internal-only address (for example :9090)
// so /metrics is not exposed through public ingress:
//
//	go registry.ListenAndServe(ctx, ":9090")
func (registry *Registry) Server(addr string) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/metrics", registry.Handler())

	return &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: shutdownTimeout,
	}
}

// ListenAndServe runs Server(addr) until ctx is canceled or the server
// fails. On cancellation it waits for graceful shutdown and reports any
// error draining requests.
func (registry *Registry) ListenAndServe(ctx context.Context, addr string) error {
	server := registry.Server(addr)

	err := runServer(ctx, server.ListenAndServe, server.Shutdown)
	if err != nil {
		return fmt.Errorf("metrics: serve on %s: %w", addr, err)
	}

	return nil
}

func runServer(
	ctx context.Context,
	listen func() error,
	shutdown func(context.Context) error,
) error {
	drained := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()

		drained <- shutdown(shutdownCtx)
	})

	err := listen()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}

	// ListenAndServe returns as soon as Shutdown closes the listener.
	if stop() {
		return err
	}

	shutdownErr := <-drained
	if shutdownErr != nil {
		return errors.Join(err, fmt.Errorf("shutdown: %w", shutdownErr))
	}

	return err
}
