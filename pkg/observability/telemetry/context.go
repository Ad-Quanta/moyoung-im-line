// Package telemetry 提供 LINE Inbox 的 OpenTelemetry 日志与链路追踪能力。
//
// 设计约束：
//   - 本地 stdout/file 日志永远是主出口，OTLP 仅作为额外出口；
//   - 未显式配置 OTLP endpoint 时不启用导出，避免误发到第三方 SaaS；
//   - 遥测初始化或关闭失败都不能阻塞、杀死业务进程；
//   - 不记录密码、Token、API Key、验证码与二维码内容。
package telemetry

import (
	"context"

	"go.opentelemetry.io/otel/trace"
)

// requestIDKey 是请求 ID 在 context 中的私有键，避免与其他包的键冲突。
type requestIDKey struct{}

// WithRequestID 把请求 ID 写入 context，后续日志可直接读取并附带 request_id。
func WithRequestID(ctx context.Context, requestID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if requestID == "" {
		return ctx
	}
	return context.WithValue(ctx, requestIDKey{}, requestID)
}

// RequestIDFromContext 从 context 读取请求 ID；不存在时返回空字符串。
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	requestID, _ := ctx.Value(requestIDKey{}).(string)
	return requestID
}

// TraceIDsFromContext 从 context 提取当前 span 的 trace_id 与 span_id。
// span 不存在或无效时返回空字符串，调用方无需判断有效性。
func TraceIDsFromContext(ctx context.Context) (traceID, spanID string) {
	if ctx == nil {
		return "", ""
	}
	spanContext := trace.SpanContextFromContext(ctx)
	if !spanContext.IsValid() {
		return "", ""
	}
	return spanContext.TraceID().String(), spanContext.SpanID().String()
}

