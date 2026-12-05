package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/hyperdxio/opentelemetry-logs-go/exporters/otlp/otlplogs"
	ologs "github.com/hyperdxio/opentelemetry-logs-go/logs"
	sdklogs "github.com/hyperdxio/opentelemetry-logs-go/sdk/logs"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.34.0"
	"go.opentelemetry.io/otel/trace"
)

// defaultServiceName 是未设置 OTEL_SERVICE_NAME 时的兜底服务名。
const defaultServiceName = "moyoung-im-line"

var (
	currentMu         sync.Mutex
	current           *Runtime
	activeServiceName string
)

// Runtime 持有 OTLP 日志与链路的 SDK 实例；任一信号未启用时对应字段为 nil。
type Runtime struct {
	serviceName    string
	loggerProvider *sdklogs.LoggerProvider
	tracerProvider *sdktrace.TracerProvider
	// otlpMinLevel 是 OTLP 日志出口的最低等级，由 LOG_OTLP_LEVEL 控制。
	otlpMinLevel zerolog.Level
}

// New 使用默认服务名初始化遥测；初始化失败只降级，不返回致命错误。
func New() *Runtime {
	rt, err := NewWithServiceName("")
	if err != nil {
		// 遥测不可用时仍返回一个空 Runtime，保证调用方无需判空。
		log.Printf("OTLP 遥测初始化失败，日志仅写本地: %v", err)
		return &Runtime{serviceName: defaultServiceName, otlpMinLevel: zerolog.InfoLevel}
	}
	return rt
}

// NewWithServiceName 初始化遥测。fallbackServiceName 仅在未设置 OTEL_SERVICE_NAME 时生效。
func NewWithServiceName(fallbackServiceName string) (*Runtime, error) {
	currentMu.Lock()
	defer currentMu.Unlock()
	if current != nil {
		return current, nil
	}

	name := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME"))
	if name == "" {
		name = strings.TrimSpace(fallbackServiceName)
	}
	if name == "" {
		name = defaultServiceName
	}
	activeServiceName = name

	rt := &Runtime{serviceName: name, otlpMinLevel: otlpLevelFromEnv()}

	// OTEL_SDK_DISABLED 是标准开关，命中后所有 OTLP 信号全部关闭，仅保留本地日志。
	if sdkDisabled() {
		current = rt
		return current, nil
	}

	logsConfigured := endpointConfigured("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT")
	tracesConfigured := !envDisabled("OTEL_TRACES_ENABLED") &&
		endpointConfigured("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT")

	if !logsConfigured && !tracesConfigured {
		// 显式要求未配置 endpoint 就不导出：官方 SDK 默认 localhost，
		// 若不拦截，容器内会不断向不存在的采集端重试并刷屏。
		log.Printf("OTLP 未启用：未设置 OTEL_EXPORTER_OTLP_ENDPOINT 或信号级 endpoint，日志仅写本地")
		current = rt
		return current, nil
	}

	res, err := buildResource(name)
	if err != nil {
		log.Printf("OTLP resource 构建失败，将使用 SDK 默认 resource: %v", err)
		res = resource.Default()
	}

	if logsConfigured {
		logExporter, exportErr := otlplogs.NewExporter(context.Background())
		if exportErr != nil {
			// 导出器失败不影响本地日志和链路初始化。
			log.Printf("OTLP 日志 exporter 初始化失败，日志仅写本地: %v", exportErr)
		} else {
			rt.loggerProvider = sdklogs.NewLoggerProvider(
				sdklogs.WithBatcher(logExporter),
				sdklogs.WithResource(res),
			)
		}
	}

	if tracesConfigured {
		traceExporter, exportErr := newTraceExporter(context.Background())
		if exportErr != nil {
			log.Printf("OTLP 链路 exporter 初始化失败，仅保留日志导出: %v", exportErr)
		} else {
			rt.tracerProvider = sdktrace.NewTracerProvider(
				sdktrace.WithBatcher(traceExporter),
				sdktrace.WithResource(res),
				sdktrace.WithSampler(SamplerFromEnv()),
			)
			otel.SetTracerProvider(rt.tracerProvider)
		}
	}

	// 即使没启用链路导出，也统一设置传播器，便于后续接入上游 traceparent。
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	current = rt
	return current, nil
}

// buildResource 合并 SDK 默认 resource 与显式服务信息。
// Merge 的后者优先，因此 OTEL_RESOURCE_ATTRIBUTES 保留，而显式 service.name 覆盖同名项。
func buildResource(serviceName string) (*resource.Resource, error) {
	return resource.Merge(
		resource.Default(),
		resource.NewWithAttributes(
			semconv.SchemaURL,
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(serviceVersion()),
		),
	)
}

// serviceVersion 优先使用 OTEL_SERVICE_VERSION，其次读取构建信息，最后回退 unknown。
func serviceVersion() string {
	if version := strings.TrimSpace(os.Getenv("OTEL_SERVICE_VERSION")); version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if version := strings.TrimSpace(info.Main.Version); version != "" && version != "(devel)" {
			return version
		}
	}
	return "unknown"
}

// newTraceExporter 按 OTEL_EXPORTER_OTLP_PROTOCOL 选择 gRPC 或 HTTP 导出器。
func newTraceExporter(ctx context.Context) (sdktrace.SpanExporter, error) {
	protocol := strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL")))
	if protocol == "" {
		protocol = strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")))
	}
	switch protocol {
	case "grpc":
		return otlptracegrpc.New(ctx)
	case "", "http/protobuf", "http":
		return otlptracehttp.New(ctx)
	default:
		return nil, fmt.Errorf("不支持的 OTLP 协议 %q", protocol)
	}
}

// sdkDisabled 判断 OTEL_SDK_DISABLED 是否显式打开。
func sdkDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// envDisabled 判断形如 OTEL_TRACES_ENABLED 的开关是否被显式关闭。
func envDisabled(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "0", "false", "no", "off":
		return true
	default:
		return false
	}
}

// endpointConfigured 判断任一候选环境变量是否已设置 endpoint。
func endpointConfigured(keys ...string) bool {
	for _, key := range keys {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}

// otlpLevelFromEnv 解析 LOG_OTLP_LEVEL，默认 info；off 表示只保留本地日志。
func otlpLevelFromEnv() zerolog.Level {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOG_OTLP_LEVEL"))) {
	case "off", "none", "disabled":
		return zerolog.Disabled
	case "debug":
		return zerolog.DebugLevel
	case "warn", "warning":
		return zerolog.WarnLevel
	case "error":
		return zerolog.ErrorLevel
	case "", "info":
		return zerolog.InfoLevel
	default:
		return zerolog.InfoLevel
	}
}

// ServiceName 返回当前生效的服务名。
func ServiceName() string {
	currentMu.Lock()
	defer currentMu.Unlock()
	if activeServiceName != "" {
		return activeServiceName
	}
	if name := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME")); name != "" {
		return name
	}
	return defaultServiceName
}

// Current 返回全局 Runtime；未初始化时为 nil。
func Current() *Runtime {
	currentMu.Lock()
	defer currentMu.Unlock()
	return current
}

// LogsEnabled 表示 OTLP 日志 exporter 已就绪，不代表采集端一定已收到数据。
func (r *Runtime) LogsEnabled() bool {
	return r != nil && r.loggerProvider != nil
}

// TracesEnabled 表示 OTLP 链路 exporter 已就绪。
func (r *Runtime) TracesEnabled() bool {
	return r != nil && r.tracerProvider != nil
}

// Accepts 判断某个日志等级是否需要推送到 OTLP（LOG_OTLP_LEVEL 过滤）。
func (r *Runtime) Accepts(level zerolog.Level) bool {
	if !r.LogsEnabled() || r.otlpMinLevel == zerolog.Disabled {
		return false
	}
	return level >= r.otlpMinLevel
}

// Emit 从 context 补齐 request_id 与 trace 信息后，写入一条结构化 OTLP 日志。
func (r *Runtime) Emit(ctx context.Context, body string, severity ologs.SeverityNumber, attrs ...attribute.KeyValue) {
	r.EmitAt(ctx, time.Now(), body, severity, attrs...)
}

// EmitAt 与 Emit 相同，但允许显式指定时间戳（zerolog 日志使用原始事件时间）。
func (r *Runtime) EmitAt(ctx context.Context, at time.Time, body string, severity ologs.SeverityNumber, attrs ...attribute.KeyValue) {
	if ctx == nil {
		ctx = context.Background()
	}
	if requestID := RequestIDFromContext(ctx); requestID != "" {
		attrs = append(attrs, attribute.String("request_id", requestID))
	}
	spanContext := trace.SpanContextFromContext(ctx)
	if spanContext.IsValid() {
		// 显式写入字符串属性，便于在日志系统里直接按 trace_id/span_id 检索。
		attrs = append(attrs,
			attribute.String("trace_id", spanContext.TraceID().String()),
			attribute.String("span_id", spanContext.SpanID().String()),
		)
	}
	r.EmitRecordAt(ctx, at, body, severity, attrs)
}

// EmitError 只推送到 OTLP，错误文本的本地输出仍由调用方负责，避免重复打印。
func (r *Runtime) EmitError(ctx context.Context, message string) {
	r.Emit(ctx, message, ologs.ERROR, attribute.String("log.source", "startup"))
}

// EmitRecordAt 写入一条显式 OTLP 日志；未启用日志导出时静默忽略。
func (r *Runtime) EmitRecordAt(ctx context.Context, at time.Time, body string, severity ologs.SeverityNumber, attrs []attribute.KeyValue) {
	if r == nil || r.loggerProvider == nil || strings.TrimSpace(body) == "" {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	observed := time.Now()
	severityText := severityText(severity)
	var traceID *trace.TraceID
	var spanID *trace.SpanID
	var traceFlags *trace.TraceFlags
	if ctx != nil {
		if spanContext := trace.SpanContextFromContext(ctx); spanContext.IsValid() {
			tid, sid, flags := spanContext.TraceID(), spanContext.SpanID(), spanContext.TraceFlags()
			traceID, spanID, traceFlags = &tid, &sid, &flags
		}
	}
	record := ologs.NewLogRecord(ologs.LogRecordConfig{
		Timestamp:         &at,
		ObservedTimestamp: observed,
		TraceId:           traceID,
		SpanId:            spanID,
		TraceFlags:        traceFlags,
		SeverityText:      &severityText,
		SeverityNumber:    &severity,
		Body:              &body,
		Attributes:        &attrs,
	})
	r.loggerProvider.Logger(r.serviceName + "/logs").Emit(record)
}

// severityText 把 OTel 数字等级映射成人类可读文本。
func severityText(severity ologs.SeverityNumber) string {
	switch {
	case severity >= ologs.FATAL:
		return "FATAL"
	case severity >= ologs.ERROR:
		return "ERROR"
	case severity >= ologs.WARN:
		return "WARN"
	case severity >= ologs.INFO:
		return "INFO"
	default:
		return "DEBUG"
	}
}

// Shutdown 限时关闭 exporter 并 flush 批处理队列；错误汇总返回，绝不退出进程。
func (r *Runtime) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var errs []error
	if r.loggerProvider != nil {
		if err := r.loggerProvider.ForceFlush(ctx); err != nil {
			errs = append(errs, fmt.Errorf("刷新 OTLP 日志失败: %w", err))
		}
		if err := r.loggerProvider.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("关闭 OTLP 日志 exporter 失败: %w", err))
		}
	}
	if r.tracerProvider != nil {
		if err := r.tracerProvider.ForceFlush(ctx); err != nil {
			errs = append(errs, fmt.Errorf("刷新 OTLP 链路失败: %w", err))
		}
		if err := r.tracerProvider.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("关闭 OTLP 链路 exporter 失败: %w", err))
		}
	}
	return errors.Join(errs...)
}

// ResetForTest 关闭并清空全局 Runtime，仅测试使用。
func ResetForTest() {
	currentMu.Lock()
	rt := current
	current = nil
	activeServiceName = ""
	currentMu.Unlock()
	if rt != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = rt.Shutdown(ctx)
	}
}

