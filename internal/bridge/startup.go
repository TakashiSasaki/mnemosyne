package bridge

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"syscall"
	"time"
)

func startBackend(startup context.Context, cfg Config, client *http.Client) (*legacyClient, backendCatalog, error) {
	probeTimeout := cfg.RequestTimeout
	if cfg.StartupTimeout != 0 {
		probeTimeout = min(probeTimeout, cfg.ProbeTimeout)
	}
	for attempt := 1; ; attempt++ {
		probe, done := context.WithTimeout(startup, probeTimeout)
		session, err := connectLegacy(probe, cfg.BackendURL, cfg.BackendProtocol, cfg.Version, client)
		var catalog backendCatalog
		if err == nil {
			catalog, err = readCatalog(probe, session)
			if err != nil {
				_ = session.closeWithin(probe)
				err = fmt.Errorf("discover catalog: %w", err)
			}
		}
		done()
		if err == nil {
			if attempt > 1 {
				cfg.Logger.Info("backend startup ready", "attempts", attempt)
			}
			return session, catalog, nil
		}
		if startup.Err() != nil {
			return nil, backendCatalog{}, fmt.Errorf("backend startup ended after %d attempt(s): %w (last error: %v)", attempt, startup.Err(), err)
		}
		if cfg.StartupTimeout == 0 || !retryStartup(err) {
			return nil, backendCatalog{}, fmt.Errorf("backend startup failed: %w", err)
		}
		if attempt == 1 {
			cfg.Logger.Warn("waiting for backend startup", "deadline", cfg.StartupTimeout, "error", err)
		}
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-startup.Done():
			timer.Stop()
			return nil, backendCatalog{}, fmt.Errorf("backend startup ended after %d attempt(s): %w (last error: %v)", attempt, startup.Err(), err)
		case <-timer.C:
		}
	}
}

func retryStartup(err error) bool {
	var status *backendHTTPError
	if errors.As(err, &status) {
		return status.Status == http.StatusBadGateway || status.Status == http.StatusServiceUnavailable || status.Status == http.StatusGatewayTimeout
	}
	var network net.Error
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		(errors.As(err, &network) && network.Timeout())
}
