package main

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

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/beeper/line/pkg/logger"
	"github.com/beeper/line/pkg/observability/telemetry"
)

// middlewareTestCollector 记录 OTLP 日志与链路请求体。
type middlewareTestCollector struct {
	mu       sync.Mutex
	logs     [][]byte
	requests map[string]int
}

func newMiddlewareTestCollector(t *testing.T) (*middlewareTestCollector, *httptest.Server) {
	t.Helper()
	c := &middlewareTestCollector{requests: map[string]int{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.requests[r.URL.Path]++
		if r.URL.Path == "/v1/logs" {
			c.logs = append(c.logs, body)
		}
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return c, server
}

// TestAccessLogCarriesRequestIDAndTraceID 验证请求 ID 响应头、本地访问日志与 OTLP 结构化字段。
func TestAccessLogCarriesRequestIDAndTraceID(t *testing.T) {
	collector, server := newMiddlewareTestCollector(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_SERVICE_NAME", "moyoung-im-line-test")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	t.Setenv("OTEL_TRACES_ENABLED", "")
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("LOG_OTLP_LEVEL", "info")

	telemetry.ResetForTest()
	t.Cleanup(telemetry.ResetForTest)
	rt, err := telemetry.NewWithServiceName("moyoung-im-line-test")
	if err != nil {
		t.Fatalf("初始化遥测失败: %v", err)
	}
	if !rt.LogsEnabled() || !rt.TracesEnabled() {
		t.Fatalf("配置 endpoint 后日志与链路都应启用，实际 logs=%v traces=%v", rt.LogsEnabled(), rt.TracesEnabled())
	}

	oldOut, oldPrefix, oldFlags := log.Writer(), log.Prefix(), log.Flags()
	var local bytes.Buffer
	log.SetOutput(&local)
	t.Cleanup(func() { logger.ResetForTest(oldOut, oldPrefix, oldFlags) })
	logger.Setup(rt)

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	handler := requestIDMiddleware(otelhttp.NewHandler(accessLogMiddleware(rt)(inner), "line-inbox-http"))
	request := httptest.NewRequest(http.MethodPost, "/_matrix/provision/v3/inbox/send/abc?user_id=@u:x", nil)
	request.Header.Set("X-Request-Id", "req-line-1")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusNoContent {
		t.Fatalf("响应码不符合预期: %d", response.Code)
	}
	if got := response.Header().Get("X-Request-Id"); got != "req-line-1" {
		t.Fatalf("响应头 X-Request-Id = %q", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := rt.Shutdown(ctx); err != nil {
		t.Fatalf("关闭遥测失败: %v", err)
	}

	if !bytes.Contains(local.Bytes(), []byte("req-line-1")) {
		t.Fatalf("本地访问日志缺少 request_id: %q", local.String())
	}
	collector.mu.Lock()
	defer collector.mu.Unlock()
	if collector.requests["/v1/logs"] == 0 {
		t.Fatalf("未收到 /v1/logs 请求，实际计数: %v", collector.requests)
	}
	if collector.requests["/v1/traces"] == 0 {
		t.Fatalf("未收到 /v1/traces 请求，实际计数: %v", collector.requests)
	}
	joined := bytes.Join(collector.logs, nil)
	for _, want := range []string{"req-line-1", "trace_id", "http request method=POST", "route=/_matrix/provision/v3/inbox/send/{loginID}", "path=/_matrix/provision/v3/inbox/send/abc", "status=204", "http.route"} {
		if !bytes.Contains(joined, []byte(want)) {
			t.Fatalf("OTLP 访问日志缺少 %q: %q", want, string(joined))
		}
	}
}

// TestRouteLabel 验证动态路径被归一化为低基数路由模板。
func TestRouteLabel(t *testing.T) {
	cases := map[string]string{
		"/health":                                      "/health",
		"/_matrix/provision/v3/login/flows":            "/_matrix/provision/v3/login/flows",
		"/_matrix/provision/v3/login/start/email":      "/_matrix/provision/v3/login/start/{flowID}",
		"/_matrix/provision/v3/login/step/p/s/qr":      "/_matrix/provision/v3/login/step/{processID}/{stepID}/{stepType}",
		"/_matrix/provision/v3/login/cancel/p":         "/_matrix/provision/v3/login/cancel/{processID}",
		"/_matrix/provision/v3/inbox/send/login-1":     "/_matrix/provision/v3/inbox/send/{loginID}",
		"/_matrix/provision/v3/inbox/download/login-1": "/_matrix/provision/v3/inbox/download/{loginID}",
		"/_matrix/provision/v3/unknown":                "/_matrix/provision/v3/*",
		"/favicon.ico":                                 "/other",
	}
	for path, want := range cases {
		if got := routeLabel(path); got != want {
			t.Errorf("routeLabel(%q) = %q, want %q", path, got, want)
		}
	}
}
