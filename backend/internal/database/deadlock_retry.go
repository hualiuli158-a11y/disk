package database

import (
	"context"
	"errors"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

const (
	DefaultDeadlockMaxAttempts = 3
	defaultDeadlockBaseBackoff = 15 * time.Millisecond
	defaultDeadlockMaxJitter   = 25 * time.Millisecond

	mysqlErrLockWaitTimeout uint16 = 1205
	mysqlErrDeadlock        uint16 = 1213
)

// IsTransientLockError 判断错误是否为 InnoDB 死锁（1213）或锁等待超时（1205）。
func IsTransientLockError(err error) bool {
	if err == nil {
		return false
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number == mysqlErrDeadlock || mysqlErr.Number == mysqlErrLockWaitTimeout
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "deadlock found") || strings.Contains(msg, "lock wait timeout exceeded")
}

// WithDeadlockRetry 在事务边界外捕获 InnoDB 死锁/锁等待瞬态异常，以指数退避 + 随机抖动自动重试。
func WithDeadlockRetry(ctx context.Context, maxAttempts int, fn func() error) error {
	if maxAttempts <= 0 {
		maxAttempts = DefaultDeadlockMaxAttempts
	}
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if err == nil {
			return nil
		}
		lastErr = err
		if !IsTransientLockError(err) || attempt == maxAttempts {
			return err
		}
		backoff := (defaultDeadlockBaseBackoff << (attempt - 1)) +
			time.Duration(rand.Int64N(int64(defaultDeadlockMaxJitter)))
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return lastErr
}
