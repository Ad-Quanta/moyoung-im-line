package logger

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/beeper/line/pkg/observability/telemetry"
)

// collector 是测试用的本地 OTLP HTTP 采集端。
type collector struct {
	mu   sync.Mutex
	logs [][]byte
	hits int
}

func newCollector(t *testing.T) (*collector, *httptest.Server) {
	t.Helper()
	c := &collector{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		if r.URL.Path == "/v1/logs" {
			c.hits++
			c.logs = append(c.logs, body)
		}
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return c, server
}

// setupTelemetry 把遥测指向本地采集端并初始化 Runtime。
func setupTelemetry(t *testing.T, endpoint string, attrs map[string]string) *telemetry.Runtime {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_SERVICE_NAME", "moyoung-im-line-test")
	t.Setenv("OTEL_TRACES_ENABLED", "false")
	t.Setenv("OTEL_SDK_DISABLED", "")
	for key, value := range attrs {
		t.Setenv(key, value)
	}
	telemetry.ResetForTest()
	t.Cleanup(telemetry.ResetForTest)
	rt, err := telemetry.NewWithServiceName("moyoung-im-line-test")
	if err != nil {
		t.Fatalf("初始化遥测失败: %v", err)
	}
	return rt
}

// captureLocal 备份并替换标准库 log 的出口，返回捕获缓冲。
func captureLocal(t *testing.T) *bytes.Buffer {
	t.Helper()
	oldOut, oldPrefix, oldFlags := log.Writer(), log.Prefix(), log.Flags()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { ResetForTest(oldOut, oldPrefix, oldFlags) })
	return &buf
}

func shutdown(t *testing.T, rt *telemetry.Runtime) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := rt.Shutdown(ctx); err != nil {
		t.Fatalf("关闭遥测失败: %v", err)
	}
}

// TestSetupMirrorsStandardLog 验证标准库日志同时写本地与 OTLP。
func TestSetupMirrorsStandardLog(t *testing.T) {
	c, server := newCollector(t)
	rt := setupTelemetry(t, server.URL, nil)
	local := captureLocal(t)

	Setup(rt)
	log.Printf("mirror %s", "line")
	shutdown(t, rt)

	if !bytes.Contains(local.Bytes(), []byte("mirror line")) {
		t.Fatalf("本地未收到日志: %q", local.String())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.logs) == 0 {
		t.Fatal("OTLP 未收到日志")
	}
	joined := bytes.Join(c.logs, nil)
	if !bytes.Contains(joined, []byte("mirror line")) {
		t.Fatalf("OTLP 未包含日志内容: %q", string(joined))
	}
}

// TestOTLPLevelOffKeepsLocalOnly 验证 LOG_OTLP_LEVEL=off 时只写本地。
func TestOTLPLevelOffKeepsLocalOnly(t *testing.T) {
	c, server := newCollector(t)
	rt := setupTelemetry(t, server.URL, map[string]string{"LOG_OTLP_LEVEL": "off"})
	local := captureLocal(t)

	Setup(rt)
	log.Printf("local only line")
	shutdown(t, rt)

	if !bytes.Contains(local.Bytes(), []byte("local only line")) {
		t.Fatalf("本地未收到日志: %q", local.String())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hits != 0 {
		t.Fatalf("LOG_OTLP_LEVEL=off 时不应推送日志，实际请求 %d 次", c.hits)
	}
}

// TestZerologContextLoggerOnlyPushesToOTLP 验证 zerolog.Ctx 日志补上 OTLP 出口且不改变本地输出。
func TestZerologContextLoggerOnlyPushesToOTLP(t *testing.T) {
	c, server := newCollector(t)
	rt := setupTelemetry(t, server.URL, map[string]string{"LOG_OTLP_LEVEL": "debug"})
	local := captureLocal(t)

	Setup(rt)
	zerolog.Ctx(context.Background()).Debug().Msg("context debug message")
	shutdown(t, rt)

	if bytes.Contains(local.Bytes(), []byte("context debug message")) {
		t.Fatalf("zerolog 调试日志不应写入本地出口: %q", local.String())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	joined := bytes.Join(c.logs, nil)
	if !bytes.Contains(joined, []byte("context debug message")) {
		t.Fatalf("OTLP 未收到 zerolog 日志: %q", string(joined))
	}
}
