package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/beeper/line/pkg/logger"
	"github.com/beeper/line/pkg/observability/telemetry"
	"github.com/beeper/line/pkg/standalone"
)

func main() {
	// main 只负责把退出码交给操作系统；遥测 flush 必须在 runMain 返回前完成。
	os.Exit(runMain())
}

// runMain 解析参数、初始化遥测并运行服务，返回进程退出码。
func runMain() int {
	configPath := flag.String("config", "line-inbox.yaml", "LINE 独立配置文件路径")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 遥测在读取配置前初始化：配置文件损坏时也要能把启动错误推送到 OTLP。
	rt := telemetry.New()
	defer func() {
		// 业务资源已在 run 返回前关闭，这里只做最后 flush，限时 5 秒避免拖住退出。
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := rt.Shutdown(shutdownCtx); err != nil {
			// 本地保留告警；此时 exporter 已不可用，不再尝试推送。
			logger.LocalPrintf("关闭 OTLP 遥测: %v", err)
		}
	}()

	// 接管标准库 log：本地输出与格式保持不变，每行额外镜像到 OTLP。
	logger.Setup(rt)

	if err := run(ctx, *configPath, rt); err != nil {
		// 本地输出保持与原 log.Fatal 一致，OTLP 侧按 ERROR 单独推送，避免重复。
		logger.LocalPrintf("%v", err)
		rt.EmitError(context.Background(), err.Error())
		return 1
	}
	return 0
}

// run 初始化独立 PostgreSQL 状态库，并在退出时取消跨请求保留的登录流程。
func run(ctx context.Context, configPath string, rt *telemetry.Runtime) error {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("读取 LINE 独立配置: %w", err)
	}
	cfg, err := standalone.LoadConfig(data)
	if err != nil {
		return err
	}
	storeCtx, cancelStore := context.WithTimeout(ctx, 30*time.Second)
	store, err := standalone.OpenStore(storeCtx, cfg.DatabaseDSN, cfg.DatabaseSchema)
	cancelStore()
	if err != nil {
		return err
	}
	defer store.Close()
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("监听 LINE provision: %w", err)
	}
	defer listener.Close()

	serverCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	lineServer := standalone.NewServer(serverCtx, cfg, store)
	if err := lineServer.StartAccounts(); err != nil {
		return err
	}
	defer lineServer.StopAccounts()
	// 中间件顺序：请求 ID 最外层生成并注入，otelhttp 在其内部创建 span，
	// 访问日志运行在 span 内，因此能同时拿到 request_id 与 trace_id/span_id。
	base := lineServer.Handler()
	traced := otelhttp.NewHandler(accessLogMiddleware(rt)(base), "line-inbox-http")
	server := &http.Server{
		Handler:           requestIDMiddleware(traced),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       time.Minute,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	log.Printf("LINE provision 已监听 %s", listener.Addr())
	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return fmt.Errorf("停止 LINE provision: %w", err)
		}
		if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
