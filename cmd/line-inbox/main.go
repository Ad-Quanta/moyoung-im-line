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

	"github.com/beeper/line/pkg/standalone"
)

func main() {
	configPath := flag.String("config", "line-inbox.yaml", "LINE 独立配置文件路径")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *configPath); err != nil {
		log.Fatal(err)
	}
}

// run 初始化独立 PostgreSQL 状态库，并在退出时取消跨请求保留的登录流程。
func run(ctx context.Context, configPath string) error {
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
	server := &http.Server{
		Handler:           lineServer.Handler(),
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
