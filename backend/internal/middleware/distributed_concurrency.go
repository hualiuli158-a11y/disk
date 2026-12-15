package middleware

import (
	"context"

	"disk/internal/concurrency"
	"disk/pkg/app"
	"disk/pkg/errcode"

	"github.com/gin-gonic/gin"
)

// DistributedConcurrentUploads 在启用 Redis 时使用 ZSET 独立租约分布式并发限流（单用户 + 全局双阈值）；
// 未启用 Redis 时自动回退为进程内 ConcurrentUploadsPerUser，保证本地开发与单测零侵入兼容。
func DistributedConcurrentUploads(guard *concurrency.UploadConcurrencyGuard, fallbackMaxPerUser int) gin.HandlerFunc {
	if guard == nil {
		return ConcurrentUploadsPerUser(fallbackMaxPerUser)
	}
	return func(c *gin.Context) {
		value, exists := c.Get("user_id")
		userID, ok := value.(uint64)
		if !exists || !ok || userID == 0 {
			c.Next()
			return
		}
		token, status, _ := guard.Acquire(c.Request.Context(), userID)
		if status != concurrency.UploadAcquireAllowed {
			app.NewResponse(c).ToErrorResponse(errcode.TooManyRequests)
			c.Abort()
			return
		}
		defer func() {
			if token != "" {
				_ = guard.Release(context.WithoutCancel(c.Request.Context()), userID, token)
			}
		}()
		c.Next()
	}
}
