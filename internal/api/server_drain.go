package api

import (
	"context"
	"errors"
	"net"
)

// Drain stops accepting connections and waits for HTTP streams and hijacked Responses sessions.
func (s *Server) Drain(ctx context.Context) error {
	if s.keepAliveEnabled {
		select {
		case s.keepAliveStop <- struct{}{}:
		default:
		}
	}
	s.listenerMu.Lock()
	base := s.muxBaseListener
	s.listenerMu.Unlock()
	if base != nil {
		if err := base.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			return err
		}
	}
	websocketDone := make(chan error, 1)
	liveDone := make(chan error, 1)
	go func() {
		if s.codexLiveHandler != nil {
			liveDone <- s.codexLiveHandler.DrainWebsockets(ctx)
		} else {
			liveDone <- nil
		}
	}()
	go func() {
		if s.responsesHandler != nil {
			websocketDone <- s.responsesHandler.DrainWebsockets(ctx)
		} else {
			websocketDone <- nil
		}
	}()
	err := s.server.Shutdown(ctx)
	return errors.Join(err, <-websocketDone, <-liveDone)
}
