package telemetry

import (
	"context"
	"net"
	"testing"
	"time"
)

// TestDisabledWithoutEndpoint 确认未配置 endpoint 时不会向默认 localhost 导出。
func TestDisabledWithoutEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_SDK_DISABLED", "")

	ResetForTest()
	t.Cleanup(ResetForTest)

	rt, err := NewWithServiceName("moyoung-im-line-test")
	if err != nil {
		t.Fatalf("初始化遥测失败: %v", err)
	}
	if rt.LogsEnabled() || rt.TracesEnabled() {
		t.Fatal("未配置 endpoint 时不应启用任何 OTLP 导出")
	}
}

// TestSDKDisabled 确认 OTEL_SDK_DISABLED=true 时安全退化为纯本地日志。
func TestSDKDisabled(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	t.Setenv("OTEL_SDK_DISABLED", "true")

	ResetForTest()
	t.Cleanup(ResetForTest)

	rt, err := NewWithServiceName("moyoung-im-line-test")
	if err != nil {
		t.Fatalf("初始化遥测失败: %v", err)
	}
	if rt.LogsEnabled() || rt.TracesEnabled() {
		t.Fatal("OTEL_SDK_DISABLED 生效时不应启用任何 OTLP 导出")
	}
}

// TestUnreachableCollectorDoesNotBlock 验证采集端不可达时初始化与退出都不会阻塞或 panic。
func TestUnreachableCollectorDoesNotBlock(t *testing.T) {
	// 先监听再关闭，拿到一个当前必然拒绝连接的本地端口。
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听本地端口失败: %v", err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://"+addr)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_TRACES_ENABLED", "false")
	t.Setenv("OTEL_SDK_DISABLED", "")

	ResetForTest()
	t.Cleanup(ResetForTest)

	start := time.Now()
	rt, err := NewWithServiceName("moyoung-im-line-test")
	if err != nil {
		t.Fatalf("初始化遥测不应因采集端不可达而失败: %v", err)
	}
	if !rt.LogsEnabled() {
		t.Fatal("exporter 构建是惰性的，采集端不可达时仍应创建成功")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("初始化耗时过长，可能发生了同步连接: %v", elapsed)
	}

	rt.Emit(context.Background(), "collector down still logs locally", 9)

	// Shutdown 允许返回连接错误，但必须在超时时间内结束，绝不能悬挂进程退出。
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = rt.Shutdown(shutdownCtx)
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Fatalf("采集端不可达时退出耗时过长: %v", elapsed)
	}
}
