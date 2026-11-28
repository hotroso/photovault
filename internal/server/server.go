package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Run starts the HTTP(S) server and blocks until SIGINT or SIGTERM is received,
// then performs a graceful shutdown.
func Run(d Deps) error {
	cfg, logger := d.Cfg, d.Logger
	handler := NewRouter(d)

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
		// Omit a strict WriteTimeout so large video uploads/streams can complete.
	}

	errCh := make(chan error, 1)
	go func() {
		if cfg.UsesTLS() {
			logger.Info("server listening (HTTPS)", "addr", cfg.ListenAddr, "public_url", cfg.PublicURL)
			errCh <- srv.ListenAndServeTLS(cfg.TLSCert, cfg.TLSKey)
		} else {
			logger.Info("server listening (HTTP)", "addr", cfg.ListenAddr, "public_url", cfg.PublicURL)
			errCh <- srv.ListenAndServe()
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case sig := <-stop:
		logger.Info("received shutdown signal, shutting down", "signal", sig.String())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(ctx)
	}
}
