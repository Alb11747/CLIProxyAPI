package management

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestUsageCheckCacheExpiresFromCompletion(t *testing.T) {
	now := time.Unix(100, 0)
	cache := usageCheckCache{nowFunc: func() time.Time { return now }}
	calls := 0
	load := func() (apiCallResponse, error) {
		calls++
		now = now.Add(time.Second) // Upstream latency must not consume the TTL.
		return apiCallResponse{StatusCode: 200, Body: fmt.Sprint(calls)}, nil
	}
	get := func(key string) apiCallResponse {
		t.Helper()
		response, err := cache.get(context.Background(), key, load)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	if get("a").Body != "1" {
		t.Fatal("first read")
	}
	now = now.Add(usageCheckTTL - time.Nanosecond)
	if get("a").Body != "1" || calls != 1 {
		t.Fatal("cache expired early")
	}
	now = now.Add(time.Nanosecond)
	if get("a").Body != "2" || calls != 2 {
		t.Fatal("cache did not expire at five seconds")
	}
	if get("b").Body != "3" {
		t.Fatal("different keys shared a result")
	}
}

func TestUsageCheckCacheFailurePolicy(t *testing.T) {
	for _, status := range []int{200, 429, 401, 403, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			cache := usageCheckCache{}
			calls := 0
			load := func() (apiCallResponse, error) { calls++; return apiCallResponse{StatusCode: status}, nil }
			for range 2 {
				if _, err := cache.get(context.Background(), "a", load); err != nil {
					t.Fatal(err)
				}
			}
			want := 2
			if status == 200 || status == 429 {
				want = 1
			}
			if calls != want {
				t.Fatalf("calls = %d, want %d", calls, want)
			}
		})
	}
	cache := usageCheckCache{}
	calls := 0
	load := func() (apiCallResponse, error) { calls++; return apiCallResponse{}, errors.New("network failure") }
	for range 2 {
		if _, err := cache.get(context.Background(), "a", load); err == nil {
			t.Fatal("transport error hidden")
		}
	}
	if calls != 2 {
		t.Fatal("transport failure cached")
	}
}

func TestUsageCheckCacheCombinesConcurrentReads(t *testing.T) {
	cache := usageCheckCache{}
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	load := func() (apiCallResponse, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return apiCallResponse{StatusCode: 200, Body: "shared"}, nil
	}
	results := make(chan error, 20)
	for range 20 {
		go func() {
			response, err := cache.get(context.Background(), "a", load)
			if err == nil && response.Body != "shared" {
				err = errors.New("wrong response")
			}
			results <- err
		}()
	}
	<-started
	close(release)
	for range 20 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
}

func TestUsageCheckCacheCanceledWaiter(t *testing.T) {
	cache := usageCheckCache{}
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	load := func() (apiCallResponse, error) {
		close(started)
		<-release
		return apiCallResponse{StatusCode: 200}, nil
	}
	go func() { _, err := cache.get(context.Background(), "a", load); finished <- err }()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cache.get(ctx, "a", load); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation = %v", err)
	}
	close(release)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

func TestUsageCheckEligibilityAndKey(t *testing.T) {
	url := "https://chatgpt.com/backend-api/wham/usage"
	if !isUsageCheck("GET", url, "") {
		t.Fatal("usage read excluded")
	}
	for _, request := range []apiCallRequest{
		{Method: "POST", URL: url},
		{Method: "GET", URL: url, Data: "{}"},
		{Method: "GET", URL: url + "?extra=1"},
		{Method: "GET", URL: "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume"},
		{Method: "GET", URL: "https://other.example/usage"},
	} {
		if isUsageCheck(request.Method, request.URL, request.Data) {
			t.Fatalf("unsafe cache eligibility: %+v", request)
		}
	}
	body := apiCallRequest{Method: "GET", URL: url}
	headers := http.Header{"Authorization": {"Bearer token"}}
	key := usageCheckKey("a", "", "", body, headers, "")
	if key == usageCheckKey("b", "", "", body, headers, "") {
		t.Fatal("accounts not separated")
	}
	if key == usageCheckKey("a", "direct", "", body, headers, "") {
		t.Fatal("proxies not separated")
	}
	headers.Set("Authorization", "Bearer new-token")
	if key == usageCheckKey("a", "", "", body, headers, "") {
		t.Fatal("credentials not separated")
	}
}

func TestUsageCheckCacheBound(t *testing.T) {
	cache := usageCheckCache{}
	for i := range usageCheckCacheLimit + 10 {
		_, err := cache.get(context.Background(), fmt.Sprint(i), func() (apiCallResponse, error) { return apiCallResponse{StatusCode: 200}, nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(cache.entries) > usageCheckCacheLimit {
		t.Fatalf("cache grew to %d", len(cache.entries))
	}
}

func TestUsageCheckCacheSkipsOversizedResponses(t *testing.T) {
	for _, response := range []apiCallResponse{
		{StatusCode: 200, Body: strings.Repeat("x", usageCheckResponseLimit+1)},
		{StatusCode: 200, Header: http.Header{"Large": {strings.Repeat("x", usageCheckResponseLimit)}}},
	} {
		cache := usageCheckCache{}
		calls := 0
		load := func() (apiCallResponse, error) { calls++; return response, nil }
		for range 2 {
			got, err := cache.get(context.Background(), "a", load)
			if err != nil || got.StatusCode != 200 || got.Body != response.Body {
				t.Fatalf("oversized response changed: status=%d, error=%v", got.StatusCode, err)
			}
		}
		if calls != 2 {
			t.Fatal("oversized response retained")
		}
	}
}
