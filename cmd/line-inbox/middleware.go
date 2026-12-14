package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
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

			requestID := telemetry.RequestIDFromContext(ctx)
			traceID, spanID := telemetry.TraceIDsFromContext(ctx)
			durationMs := time.Since(start).Milliseconds()
			body := fmt.Sprintf("http request method=%s route=%s path=%s status=%d duration_ms=%d request_id=%s trace_id=%s span_id=%s",
				r.Method, route, r.URL.Path, status, durationMs, requestID, traceID, spanID)
			severity, level := ologs.INFO, zerolog.InfoLevel
			quietSuccess := status < 400 && (r.URL.Path == "/_matrix/provision/v3/whoami" || r.URL.Path == "/health")
			if status >= 500 {
				severity, level = ologs.ERROR, zerolog.ErrorLevel
			} else if quietSuccess {
				// 自动状态探测和容器健康检查的成功请求量较大，降为 Debug 避免污染 Info 日志。
				severity, level = ologs.DEBUG, zerolog.DebugLevel
			}
			if rt != nil && rt.Accepts(level) {
				// OTLP Body 使用与命令行相同的访问日志文本，同时保留结构化属性便于检索。
				rt.Emit(ctx, body, severity,
					attribute.String("http.method", r.Method),
					attribute.String("http.route", route),
					attribute.String("http.path", r.URL.Path),
					attribute.Int("http.status", status),
					attribute.Int64("duration_ms", durationMs),
				)
			}
			if !quietSuccess {
				// 低噪声成功探测只保留在 Debug/OTLP，避免本地 stdout 持续刷屏。
				logger.LocalPrintf("%s", body)
			}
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
