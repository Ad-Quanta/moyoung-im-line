package telemetry

import (
	"bytes"
	"encoding/json"
	"strconv"
	"time"

	ologs "github.com/hyperdxio/opentelemetry-logs-go/logs"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
)

// ZerologSink 是 zerolog 的额外日志出口，把同一行 JSON 转发到 OTLP。
//
// 使用方式：把它追加到 zerolog.MultiLevelWriter 中，而不是包裹本地 writer。
// 这样本地 stdout/file 的格式与等级过滤完全不变，OTLP 也能收到完整的原始字段。
type ZerologSink struct {
	rt *Runtime
}

// NewZerologSink 创建 OTLP 日志出口；rt 为 nil 或未启用日志导出时返回 nil。
func NewZerologSink(rt *Runtime) *ZerologSink {
	if !rt.LogsEnabled() {
		return nil
	}
	return &ZerologSink{rt: rt}
}

// WriteLevel 接收 zerolog 传入的等级与 JSON 字节，不向本地写入任何内容。
func (s *ZerologSink) WriteLevel(level zerolog.Level, p []byte) (int, error) {
	if s == nil || s.rt == nil || !s.rt.Accepts(level) {
		return len(p), nil
	}
	s.forward(level, p)
	return len(p), nil
}

// Write 让 ZerologSink 同时满足 io.Writer；等级从 JSON 的 level 字段推断。
func (s *ZerologSink) Write(p []byte) (int, error) {
	if s == nil || s.rt == nil {
		return len(p), nil
	}
	decoded, ok := decodeZerologLine(p)
	level := zerolog.InfoLevel
	if ok && decoded.level != "" {
		if parsed, err := zerolog.ParseLevel(decoded.level); err == nil {
			level = parsed
		}
	}
	if !s.rt.Accepts(level) {
		return len(p), nil
	}
	s.emit(level, decoded, p)
	return len(p), nil
}

// forward 在已解析出等级的情况下直接转发，避免重复解析。
func (s *ZerologSink) forward(level zerolog.Level, p []byte) {
	decoded, ok := decodeZerologLine(p)
	if !ok {
		return
	}
	s.emit(level, decoded, p)
}

func (s *ZerologSink) emit(level zerolog.Level, decoded zerologLine, raw []byte) {
	// Body 与本地 docker 日志一致：推送 zerolog 的整行 JSON，而不是只取 message 字段。
	body := string(bytes.TrimSpace(raw))
	if body == "" {
		body = decoded.message
	}
	s.rt.EmitRecordAt(nil, decoded.at, body, severityFromZerolog(level), decoded.attrs)
}

// zerologLine 是解析后的 zerolog JSON 行。
type zerologLine struct {
	level   string
	message string
	at      time.Time
	attrs   []attribute.KeyValue
}

// decodeZerologLine 解析 zerolog 的 JSON 输出。
// 解析失败时返回 ok=false，调用方应跳过该行而不是把非法内容发往 OTLP。
func decodeZerologLine(p []byte) (zerologLine, bool) {
	trimmed := bytes.TrimSpace(p)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return zerologLine{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var fields map[string]any
	if err := decoder.Decode(&fields); err != nil {
		return zerologLine{}, false
	}

	out := zerologLine{at: time.Now()}
	out.attrs = make([]attribute.KeyValue, 0, len(fields))
	for key, value := range fields {
		switch key {
		case "level":
			if text, ok := value.(string); ok {
				out.level = text
			}
		case "message":
			if text, ok := value.(string); ok {
				out.message = text
			}
		case "time":
			if text, ok := value.(string); ok {
				if parsed, err := time.Parse(time.RFC3339Nano, text); err == nil {
					out.at = parsed
				}
			}
		default:
			if attr, ok := attributeFromJSON(key, value); ok {
				out.attrs = append(out.attrs, attr)
			}
		}
	}
	return out, true
}

// attributeFromJSON 把 JSON 值转换为 OTel 属性；复杂类型转为 JSON 字符串保留结构。
func attributeFromJSON(key string, value any) (attribute.KeyValue, bool) {
	switch typed := value.(type) {
	case nil:
		return attribute.KeyValue{}, false
	case string:
		return attribute.String(key, typed), true
	case bool:
		return attribute.Bool(key, typed), true
	case json.Number:
		if integer, err := strconv.ParseInt(typed.String(), 10, 64); err == nil {
			return attribute.Int64(key, integer), true
		}
		if floating, err := typed.Float64(); err == nil {
			return attribute.Float64(key, floating), true
		}
		return attribute.String(key, typed.String()), true
	case float64:
		return attribute.Float64(key, typed), true
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return attribute.KeyValue{}, false
		}
		return attribute.String(key, string(encoded)), true
	}
}

// severityFromZerolog 把 zerolog 等级映射为 OTel 严重级别。
func severityFromZerolog(level zerolog.Level) ologs.SeverityNumber {
	switch level {
	case zerolog.TraceLevel:
		return ologs.TRACE
	case zerolog.DebugLevel:
		return ologs.DEBUG
	case zerolog.WarnLevel:
		return ologs.WARN
	case zerolog.ErrorLevel:
		return ologs.ERROR
	case zerolog.FatalLevel, zerolog.PanicLevel:
		return ologs.FATAL
	default:
		return ologs.INFO
	}
}
