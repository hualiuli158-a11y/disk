package database

import (
	"context"
	"errors"
	"testing"

	"github.com/go-sql-driver/mysql"
)

func TestWithDeadlockRetry_SucceedsAfterTransientDeadlock(t *testing.T) {
	attempts := 0
	err := WithDeadlockRetry(context.Background(), 3, func() error {
		attempts++
		if attempts < 3 {
			return &mysql.MySQLError{Number: 1213, Message: "Deadlock found when trying to get lock"}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected nil error after retries, got %v", err)
	}
	if attempts != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts)
	}
}

func TestWithDeadlockRetry_DoesNotRetryNonLockError(t *testing.T) {
	attempts := 0
	want := errors.New("duplicate key")
	err := WithDeadlockRetry(context.Background(), 3, func() error {
		attempts++
		return want
	})
	if !errors.Is(err, want) {
		t.Fatalf("expected %v, got %v", want, err)
	}
	if attempts != 1 {
		t.Fatalf("expected 1 attempt for non-lock error, got %d", attempts)
	}
}
