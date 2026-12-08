package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

const healthShutdownTimeout = 5 * time.Second

// HealthHandler returns the HTTP handler exposing liveness (/healthz),
// readiness (/readyz), and Prometheus metrics (/metrics).
func (d *Daemon) HealthHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{\"status\":\"ok\"}\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if d.ready.Load() {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{\"status\":\"ready\"}\n"))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("{\"status\":\"not_ready\"}\n"))
	})
	mux.Handle("GET /metrics", d.metrics.Handler())
	return mux
}

func (d *Daemon) setReady(ready bool) {
	d.ready.Store(ready)
	d.metrics.SetJetstreamConnected(ready)
}

func (d *Daemon) startHealthServer(ctx context.Context) (net.Addr, func(), error) {
	addr := strings.TrimSpace(d.cfg.Daemon.HealthAddr)
	if addr == "" {
		return nil, func() {}, nil
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen health server on %q: %w", addr, err)
	}

	srv := &http.Server{
		Handler:           d.HealthHandler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			d.logger.Error("health server exited unexpectedly", "addr", ln.Addr().String(), "err", err)
		}
	}()

	d.logger.Info("serving health and prometheus metrics", "addr", ln.Addr().String())

	stop := func() {
		// Bounded by the shared shutdown deadline so health shutdown never
		// extends the deployment's stop budget past drain + grace + 5s.
		shutdownCtx, cancel := d.shutdownBudgetContext(ctx, healthShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			d.logger.Warn("health server shutdown error", "err", err)
		}
		<-done
	}
	return ln.Addr(), stop, nil
}
