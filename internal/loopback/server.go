// Package loopback serves one local browser authorization flow.
package loopback

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

const (
	clientTimeout     = 20 * time.Second
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	writeTimeout      = 50 * time.Second
	shutdownTimeout   = 3 * time.Second
)

// NewClient returns a client for the requests of the authorization flow that does not follow redirects.
func NewClient() *http.Client {
	return &http.Client{
		Timeout:       clientTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Serve closes the listener after the handler completes its callback.
func Serve(ctx context.Context, address string, done <-chan struct{}, handler http.Handler) error {
	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(ctx, "tcp4", address)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", address, err)
	}

	server := &http.Server{
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")

			if r.Host != address {
				http.Error(w, "Use the local address shown in the terminal.", http.StatusBadRequest)

				return
			}

			handler.ServeHTTP(w, r)
		}),
	}

	errs := make(chan error, 1)
	go func() { errs <- server.Serve(listener) }()

	fmt.Printf("Open http://%s/ in your browser.\n", address)

	select {
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve on %s: %w", address, err)
		}
	case <-done:
	case <-ctx.Done():
	}

	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()

	shutdownErr := server.Shutdown(shutdown)
	if shutdownErr != nil {
		_ = server.Close()
	}

	select {
	case <-done:
		return nil
	default:
		return errors.Join(ctx.Err(), shutdownErr)
	}
}
