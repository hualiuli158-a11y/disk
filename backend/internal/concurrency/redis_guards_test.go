package concurrency

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestRedisClient(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return mr, client
}

func TestDistributedLock_AcquireAndSafeRelease(t *testing.T) {
	_, client := newTestRedisClient(t)
	lock := NewDistributedLock(client)
	ctx := context.Background()

	tok1, ok, err := lock.TryLock(ctx, "disk:job:lock:test", time.Minute)
	if err != nil || !ok || tok1 == "" {
		t.Fatalf("expected first lock to succeed, ok=%v err=%v", ok, err)
	}
	if _, ok2, err := lock.TryLock(ctx, "disk:job:lock:test", time.Minute); err != nil || ok2 {
		t.Fatalf("expected second lock to fail while held, ok=%v err=%v", ok2, err)
	}
	// 错误 token 不得误删锁
	if err := lock.Unlock(ctx, "disk:job:lock:test", "wrong-token"); err != nil {
		t.Fatalf("unlock with wrong token errored: %v", err)
	}
	if _, ok3, _ := lock.TryLock(ctx, "disk:job:lock:test", time.Minute); ok3 {
		t.Fatalf("lock should still be held after wrong-token unlock")
	}
	// 正确 token 释放后允许重新加锁
	if err := lock.Unlock(ctx, "disk:job:lock:test", tok1); err != nil {
		t.Fatalf("unlock with owner token failed: %v", err)
	}
	if _, ok4, err := lock.TryLock(ctx, "disk:job:lock:test", time.Minute); err != nil || !ok4 {
		t.Fatalf("expected re-lock to succeed after release, ok=%v err=%v", ok4, err)
	}
}

func TestUploadConcurrencyGuard_UserAndGlobalLimits(t *testing.T) {
	_, client := newTestRedisClient(t)
	guard := NewUploadConcurrencyGuard(client, 2, 3)
	ctx := context.Background()

	tok1, status, err := guard.Acquire(ctx, 101)
	if err != nil || status != UploadAcquireAllowed {
		t.Fatalf("first acquire failed: status=%d err=%v", status, err)
	}
	tok2, status, err := guard.Acquire(ctx, 101)
	if err != nil || status != UploadAcquireAllowed {
		t.Fatalf("second acquire failed: status=%d err=%v", status, err)
	}
	// 单用户第 3 个应触发单用户超限
	_, status, err = guard.Acquire(ctx, 101)
	if err != nil || status != UploadAcquireUserLimited {
		t.Fatalf("expected user limited (0), got status=%d err=%v", status, err)
	}
	// 另一用户占第 3 个全局名额
	tok3, status, err := guard.Acquire(ctx, 102)
	if err != nil || status != UploadAcquireAllowed {
		t.Fatalf("user 102 acquire failed: status=%d err=%v", status, err)
	}
	// 第 4 个应触发全局超限
	_, status, err = guard.Acquire(ctx, 103)
	if err != nil || status != UploadAcquireGlobalLimited {
		t.Fatalf("expected global limited (-1), got status=%d err=%v", status, err)
	}

	// 释放一个后恢复准入
	if err := guard.Release(ctx, 101, tok1); err != nil {
		t.Fatalf("release failed: %v", err)
	}
	tok4, status, err := guard.Acquire(ctx, 103)
	if err != nil || status != UploadAcquireAllowed {
		t.Fatalf("acquire after release failed: status=%d err=%v", status, err)
	}
	_ = guard.Release(ctx, 101, tok2)
	_ = guard.Release(ctx, 102, tok3)
	_ = guard.Release(ctx, 103, tok4)
}

func TestQuotaGuard_ColdStartReserveAndRollback(t *testing.T) {
	_, client := newTestRedisClient(t)
	guard := NewQuotaGuard(client)
	ctx := context.Background()

	allowed, reserved, err := guard.Reserve(ctx, 42, 400, 1000, func(context.Context) (int64, error) {
		return 500, nil
	})
	if err != nil || !allowed || !reserved {
		t.Fatalf("expected reserve success, allowed=%v reserved=%v err=%v", allowed, reserved, err)
	}
	// 剩余 100，再预扣 200 应拒绝
	allowed, reserved, err = guard.Reserve(ctx, 42, 200, 1000, nil)
	if err != nil || allowed || reserved {
		t.Fatalf("expected quota exceeded, allowed=%v reserved=%v err=%v", allowed, reserved, err)
	}
	// 回滚 400 后，已用回到 500，再次预扣 200 应通过
	if err := guard.Rollback(ctx, 42, 400); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	allowed, reserved, err = guard.Reserve(ctx, 42, 200, 1000, nil)
	if err != nil || !allowed || !reserved {
		t.Fatalf("expected reserve after rollback to succeed, allowed=%v reserved=%v err=%v", allowed, reserved, err)
	}
}
