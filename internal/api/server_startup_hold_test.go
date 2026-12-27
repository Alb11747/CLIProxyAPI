package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHoldAPIRequestsUntilHoldsAPIRoutesButNotHealth(t *testing.T) {
	server := newTestServer(t)
	ready := make(chan struct{})
	server.HoldAPIRequestsUntil(ready)

	health := httptest.NewRecorder()
	server.engine.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if health.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d while held, want %d", health.Code, http.StatusOK)
	}

	models := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		request := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		request.Header.Set("Authorization", "Bearer test-key")
		server.engine.ServeHTTP(models, request)
		close(served)
	}()

	select {
	case <-served:
		t.Fatalf("/v1/models was served before startup models were ready: %d %s", models.Code, models.Body.String())
	case <-time.After(100 * time.Millisecond):
	}

	close(ready)
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("/v1/models was still held after startup models were ready")
	}
	if models.Code != http.StatusOK {
		t.Fatalf("/v1/models status = %d, want %d; body=%s", models.Code, http.StatusOK, models.Body.String())
	}
}
