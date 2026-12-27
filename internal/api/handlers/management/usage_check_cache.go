package management

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const usageCheckTTL = 5 * time.Second
const usageCheckCacheLimit = 1024
const usageCheckResponseLimit = 64 * 1024

type usageCheckEntry struct {
	response apiCallResponse
	expires  time.Time
}

// This cache is shared by management clients of one server. Only read-only
// subscription checks qualify; arbitrary API calls and mutations never do.
type usageCheckCache struct {
	mu      sync.Mutex
	entries map[string]usageCheckEntry
	flight  singleflight.Group
	nowFunc func() time.Time
}

func isUsageCheck(method, url, data string) bool {
	if method != http.MethodGet || data != "" {
		return false
	}
	switch url {
	case "https://api.anthropic.com/api/oauth/usage",
		"https://chatgpt.com/backend-api/wham/usage",
		"https://chatgpt.com/backend-api/wham/rate-limit-reset-credits":
		return true
	}
	return false
}

func usageCheckKey(account, accountProxy, globalProxy string, body apiCallRequest, headers http.Header, host string) string {
	// encoding/json sorts map keys, so header insertion order is irrelevant.
	encoded, _ := json.Marshal([]any{account, accountProxy, globalProxy, body.Method, body.URL, body.ProxyURL, headers, host})
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func (cache *usageCheckCache) now() time.Time {
	if cache.nowFunc != nil {
		return cache.nowFunc()
	}
	return time.Now()
}

func (cache *usageCheckCache) lookup(key string) (apiCallResponse, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry, ok := cache.entries[key]
	if ok && cache.now().Before(entry.expires) {
		return entry.response, true
	}
	delete(cache.entries, key)
	return apiCallResponse{}, false
}

func smallUsageCheckResponse(response apiCallResponse) bool {
	size := len(response.Body)
	for name, values := range response.Header {
		size += len(name)
		for _, value := range values {
			size += len(value)
		}
	}
	return size <= usageCheckResponseLimit
}

func (cache *usageCheckCache) get(ctx context.Context, key string, load func() (apiCallResponse, error)) (apiCallResponse, error) {
	if response, ok := cache.lookup(key); ok {
		return response, nil
	}
	result := cache.flight.DoChan(key, func() (any, error) {
		if response, ok := cache.lookup(key); ok {
			return response, nil
		}
		response, errLoad := load()
		// Cache provider 429s too: repeated polling should not amplify a usage
		// endpoint's rate limit. Auth, transport and other failures stay retryable.
		if errLoad == nil && (response.StatusCode == http.StatusOK || response.StatusCode == http.StatusTooManyRequests) && smallUsageCheckResponse(response) {
			cache.mu.Lock()
			now := cache.now()
			if cache.entries == nil {
				cache.entries = make(map[string]usageCheckEntry)
			}
			for oldKey, entry := range cache.entries {
				if !now.Before(entry.expires) {
					delete(cache.entries, oldKey)
				}
			}
			if len(cache.entries) >= usageCheckCacheLimit {
				for oldKey := range cache.entries {
					delete(cache.entries, oldKey)
					break
				}
			}
			cache.entries[key] = usageCheckEntry{response: response, expires: now.Add(usageCheckTTL)}
			cache.mu.Unlock()
		}
		return response, errLoad
	})
	select {
	case <-ctx.Done():
		return apiCallResponse{}, ctx.Err()
	case value := <-result:
		if value.Err != nil {
			return apiCallResponse{}, value.Err
		}
		return value.Val.(apiCallResponse), nil
	}
}
