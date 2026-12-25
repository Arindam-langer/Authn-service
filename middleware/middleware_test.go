package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

type countingLimiter map[string]int

func (c countingLimiter) Allow(_ context.Context, key string, limit int, _ time.Duration) (bool, error) {
	c[key]++
	return c[key] <= limit, nil
}

func TestFakeForwardedHeaderDoesNotDodgeRateLimit(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	limited := RateLimitMiddleware(countingLimiter{}, 3, time.Minute)(ok)

	var last int
	for i := range 4 {
		req := httptest.NewRequest(http.MethodPost, "/signin", nil)
		// Same client, new port and new fake IP every time.
		req.RemoteAddr = "203.0.113.7:" + strconv.Itoa(4000+i)
		req.Header.Set("X-Forwarded-For", "10.0.0."+strconv.Itoa(i))
		req.Header.Set("X-Real-IP", "10.0.1."+strconv.Itoa(i))
		rec := httptest.NewRecorder()
		limited.ServeHTTP(rec, req)
		last = rec.Code
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("4th request: got %d, want 429", last)
	}
}
