package middleware

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"

	"github.com/gin-gonic/gin"
)

type traceIDContextKey struct{}

const TraceIDHeader = "X-Trace-Id"

// RequestTrace 为每个 HTTP 请求透传或生成 TraceId，并写入上下文与响应头（对齐 Java RequestTraceFilter）。
func RequestTrace() gin.HandlerFunc {
	return func(c *gin.Context) {
		traceID := strings.TrimSpace(c.GetHeader(TraceIDHeader))
		if traceID == "" {
			traceID = strings.TrimSpace(c.GetHeader("X-Request-Id"))
		}
		if traceID == "" || len(traceID) > 64 {
			traceID = generateTraceID()
		}
		c.Set("trace_id", traceID)
		c.Header(TraceIDHeader, traceID)
		ctx := context.WithValue(c.Request.Context(), traceIDContextKey{}, traceID)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// TraceIDFromContext 从上下文中提取 TraceId。
func TraceIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(traceIDContextKey{}).(string); ok {
		return v
	}
	return ""
}

func generateTraceID() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "trace-fallback"
	}
	return hex.EncodeToString(raw[:])
}
