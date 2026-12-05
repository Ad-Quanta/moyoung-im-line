package telemetry

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// defaultTraceRatio 默认全量采样：LINE Inbox 是消息入口，链路缺失会让排障成本很高。
// 部署方仍可通过 OTEL_TRACES_SAMPLER 显式降采样。
const defaultTraceRatio = 1.0

// SamplerFromEnv 按 OpenTelemetry 规范解析 OTEL_TRACES_SAMPLER 与 OTEL_TRACES_SAMPLER_ARG。
// 非法配置只打印本地告警并回退默认采样器，绝不影响服务启动。
func SamplerFromEnv() sdktrace.Sampler {
	name := strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER")))
	arg := strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER_ARG"))
	sampler, err := parseSampler(name, arg)
	if err != nil {
		log.Printf("OTEL_TRACES_SAMPLER 配置无效 name=%q arg=%q，回退 parentbased_traceidratio=%v: %v", name, arg, defaultTraceRatio, err)
		return defaultSampler()
	}
	return sampler
}

func defaultSampler() sdktrace.Sampler {
	return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(defaultTraceRatio))
}

func parseSampler(name, arg string) (sdktrace.Sampler, error) {
	if name == "" {
		return defaultSampler(), nil
	}
	switch name {
	case "always_on":
		return sdktrace.AlwaysSample(), nil
	case "always_off":
		return sdktrace.NeverSample(), nil
	case "traceidratio":
		ratio, err := parseRatio(arg)
		if err != nil {
			return nil, err
		}
		return sdktrace.TraceIDRatioBased(ratio), nil
	case "parentbased_always_on":
		return sdktrace.ParentBased(sdktrace.AlwaysSample()), nil
	case "parentbased_always_off":
		return sdktrace.ParentBased(sdktrace.NeverSample()), nil
	case "parentbased_traceidratio":
		ratio, err := parseRatio(arg)
		if err != nil {
			return nil, err
		}
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio)), nil
	default:
		return nil, fmt.Errorf("不支持的采样器 %q", name)
	}
}

func parseRatio(arg string) (float64, error) {
	if arg == "" {
		return defaultTraceRatio, nil
	}
	ratio, err := strconv.ParseFloat(arg, 64)
	if err != nil {
		return 0, fmt.Errorf("解析采样比例失败: %w", err)
	}
	if ratio < 0 || ratio > 1 {
		return 0, fmt.Errorf("采样比例必须在 [0,1] 之间，当前为 %v", ratio)
	}
	return ratio, nil
}

