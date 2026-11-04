package cliproxy

import (
	"context"
	"errors"
	"os"
	"strconv"
	"time"

	log "github.com/sirupsen/logrus"
)

func (s *Service) initializeAutoRefresh(ctx context.Context) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.refreshContext = ctx
	if os.Getenv("CLIPROXY_STANDBY") != "1" {
		s.startAutoRefreshLocked()
	}
}

func (s *Service) startAutoRefreshLocked() {
	if s.refreshContext != nil && s.coreManager != nil {
		s.coreManager.StartAutoRefresh(s.refreshContext, 15*time.Minute)
		s.refreshContext = nil
		log.Info("core auth auto-refresh started")
	}
}

func (s *Service) promoteStandby() {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.startAutoRefreshLocked()
}

// RequestDrain asks Run to drain active requests before its normal shutdown.
func (s *Service) RequestDrain() {
	select {
	case s.drainRequested <- struct{}{}:
	default:
	}
}

func drainDuration() time.Duration {
	const fallback = 1200 * time.Second
	raw := os.Getenv("CLIPROXY_DRAIN_SECONDS")
	if raw == "" {
		return fallback
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || seconds <= 0 || seconds > int64((1<<63-1)/time.Second) {
		log.Warn("invalid CLIPROXY_DRAIN_SECONDS; using 1200 seconds")
		return fallback
	}
	return time.Duration(seconds) * time.Second
}

func (s *Service) stopRefreshAndWatchers() (stopErr error) {
	s.stopBackgroundOnce.Do(func() {
		s.refreshMu.Lock()
		s.refreshContext = nil
		if s.coreManager != nil {
			s.coreManager.StopAutoRefresh()
		}
		s.refreshMu.Unlock()
		s.cfgMu.RLock()
		watcherCancel := s.watcherCancel
		s.cfgMu.RUnlock()
		if watcherCancel != nil {
			watcherCancel()
		}
		if watcher := s.currentWatcher(); watcher != nil {
			stopErr = watcher.Stop()
		}
	})
	return stopErr
}

func (s *Service) drain(ctx context.Context) error {
	log.Info("draining active proxy requests")
	stopErr := s.stopRefreshAndWatchers()
	if s.server != nil {
		// Gateway requests belong to these handlers; Shutdown closes provider sockets after they finish.
		return errors.Join(stopErr, s.server.Drain(ctx))
	}
	return stopErr
}
