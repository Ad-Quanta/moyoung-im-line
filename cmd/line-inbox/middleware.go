package main

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	ologs "github.com/hyperdxio/opentelemetry-logs-go/logs"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/beeper/line/pkg/logger"
	"github.com/beeper/line/pkg/observability/telemetry"
)

// requestIDMiddleware 复用或生成 X-Request-Id，并把请求 ID 注入 context。
// 放在 otelhttp 外层，保证 span 与访问日志都能读到同一个请求 ID。
func requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get("X-Request-Id"))
		if id == "" {
			id = newRequestID()
		}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(telemetry.WithRequestID(r.Context(), id)))
	})
}

// newRequestID 生成 16 字节随机 ID 的十六进制表示；随机源不可用时忽略错误并返回空串。
func newRequestID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	return hex.EncodeToString(buf)
}

// statusRecorder 记录响应状态码，供访问日志与 span 状态使用。
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(p)
}

// Unwrap 让 http.ResponseController 能继续访问底层 ResponseWriter。
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// accessLogMiddleware 输出访问日志，并补齐 span 的路由名与错误状态。
// 它必须运行在 otelhttp 创建的 span 内部，才能拿到 trace_id/span_id。
func accessLogMiddleware(rt *telemetry.Runtime) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			recorder := &statusRecorder{ResponseWriter: w}
			next.ServeHTTP(recorder, r)

			ctx := r.Context()
			status := recorder.status
			if status == 0 {
				status = http.StatusOK
			}
			route := routeLabel(r.URL.Path)
			span := trace.SpanFromContext(ctx)
			if span.IsRecording() {
				// 使用路由模板而不是真实路径，避免动态片段造成 span 名高基数。
				span.SetName(r.Method + " " + route)
				span.SetAttributes(attribute.String("http.route", route))
				// 5xx 标记为服务端错误；4xx 属于客户端问题，不拉高服务端错误率。
				if status >= 500 {
					span.SetStatus(codes.Error, http.StatusText(status))
				}
			}

			severity, level := ologs.INFO, zerolog.InfoLevel
			if status >= 500 {
				severity, level = ologs.ERROR, zerolog.ErrorLevel
			}
			if rt != nil && rt.LogsEnabled() && rt.Accepts(level) {
				// 不记录请求体与请求头，避免把账号密码、Token 写进日志系统。
				rt.Emit(ctx, "http request", severity,
					attribute.String("http.method", r.Method),
					attribute.String("http.route", route),
					attribute.String("http.path", r.URL.Path),
					attribute.Int("http.status", status),
					attribute.Int64("duration_ms", time.Since(start).Milliseconds()),
				)
			}
			requestID := telemetry.RequestIDFromContext(ctx)
			traceID, spanID := telemetry.TraceIDsFromContext(ctx)
			// 本地保持 Plain 文本风格；结构化字段已经单独推送到 OTLP，这里不能重复推送。
			logger.LocalPrintf("http request method=%s route=%s path=%s status=%d duration_ms=%d request_id=%s trace_id=%s span_id=%s",
				r.Method, route, r.URL.Path, status, time.Since(start).Milliseconds(), requestID, traceID, spanID)
		})
	}
}

// routeLabel 把请求路径归一化为低基数路由名，与 standalone.Server.Handler 注册的模式一一对应。
func routeLabel(path string) string {
	switch path {
	case "/health":
		return "/health"
	case "/_matrix/provision/v3/login/flows", "/_matrix/provision/v3/whoami", "/_matrix/provision/v3/logout/all":
		return path
	}
	switch {
	case strings.HasPrefix(path, "/_matrix/provision/v3/login/start/"):
		return "/_matrix/provision/v3/login/start/{flowID}"
	case strings.HasPrefix(path, "/_matrix/provision/v3/login/step/"):
		return "/_matrix/provision/v3/login/step/{processID}/{stepID}/{stepType}"
	case strings.HasPrefix(path, "/_matrix/provision/v3/login/cancel/"):
		return "/_matrix/provision/v3/login/cancel/{processID}"
	case strings.HasPrefix(path, "/_matrix/provision/v3/inbox/send/"):
		return "/_matrix/provision/v3/inbox/send/{loginID}"
	case strings.HasPrefix(path, "/_matrix/provision/v3/inbox/download/"):
		return "/_matrix/provision/v3/inbox/download/{loginID}"
	case strings.HasPrefix(path, "/_matrix/provision/v3/"):
		return "/_matrix/provision/v3/*"
	default:
		return "/other"
	}
}
