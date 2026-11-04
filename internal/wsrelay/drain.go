package wsrelay

import (
	"context"
	"sync"

	"github.com/gorilla/websocket"
)

// DrainGroup tracks hijacked connections, which http.Server.Shutdown does not wait for.
type DrainGroup struct {
	mu       sync.Mutex
	drain    chan struct{}
	sessions map[*websocket.Conn]context.CancelCauseFunc
	active   sync.WaitGroup
}

// Signal closes when drain begins, so protocols can stop at a response boundary.
func (l *DrainGroup) Signal() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.drain == nil {
		l.drain = make(chan struct{})
	}
	return l.drain
}

func (l *DrainGroup) Register(conn *websocket.Conn, cancel context.CancelCauseFunc) (<-chan struct{}, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.drain == nil {
		l.drain = make(chan struct{})
	}
	select {
	case <-l.drain:
		return l.drain, false
	default:
	}
	if l.sessions == nil {
		l.sessions = make(map[*websocket.Conn]context.CancelCauseFunc)
	}
	l.sessions[conn] = cancel
	l.active.Add(1)
	return l.drain, true
}

func (l *DrainGroup) Unregister(conn *websocket.Conn) {
	l.mu.Lock()
	delete(l.sessions, conn)
	l.mu.Unlock()
	l.active.Done()
}

// Drain signals response-aware handlers, waits for sessions, and closes them at the deadline.
func (l *DrainGroup) Drain(ctx context.Context) error {
	l.mu.Lock()
	if l.drain == nil {
		l.drain = make(chan struct{})
	}
	select {
	case <-l.drain:
	default:
		close(l.drain)
	}
	l.mu.Unlock()
	done := make(chan struct{})
	go func() { l.active.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		l.mu.Lock()
		for conn, cancel := range l.sessions {
			cancel(ctx.Err())
			_ = conn.Close()
		}
		l.mu.Unlock()
		return ctx.Err()
	}
}
