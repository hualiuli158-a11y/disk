package concurrency

import (
	"testing"
	"time"
)

func TestRedisTokenBucketLimiter_EnforcesBurst(t *testing.T) {
	_, client := newTestRedisClient(t)
	limiter := NewRedisTokenBucketLimiter(client, 60, 2, nil)

	if ok, _ := limiter.Allow("login:ip:127.0.0.1"); !ok {
		t.Fatalf("first request should be allowed")
	}
	if ok, _ := limiter.Allow("login:ip:127.0.0.1"); !ok {
		t.Fatalf("second request (burst=2) should be allowed")
	}
	if ok, wait := limiter.Allow("login:ip:127.0.0.1"); ok || wait <= 0 {
		t.Fatalf("third request should be limited with positive wait, ok=%v wait=%v", ok, wait)
	}
}

func TestRedisLoginAttemptGuard_BlocksAndClearsOnSuccess(t *testing.T) {
	_, client := newTestRedisClient(t)
	guard := NewRedisLoginAttemptGuard(client, 3, time.Minute, nil)
	key := "127.0.0.1\x00alice"

	for range 2 {
		guard.Failure(key)
		if ok, _ := guard.Allow(key); !ok {
			t.Fatalf("should not block before reaching limit")
		}
	}
	guard.Failure(key)
	if ok, retryAfter := guard.Allow(key); ok || retryAfter <= 0 {
		t.Fatalf("expected block after 3 failures, ok=%v retryAfter=%v", ok, retryAfter)
	}
	guard.Success(key)
	if ok, _ := guard.Allow(key); !ok {
		t.Fatalf("expected unblock after Success")
	}
}
