// Package logger 接管标准库 log，让每一行日志在保留原本地输出的同时额外推送到 OTLP。
//
// 设计约束：
//   - 本地 stderr（或调用方已设置的 log 出口）永远是主出口，OTLP 只是镜像；
//   - 标准库 log 没有等级概念，业务日志统一按 INFO 推送，进程级错误由调用方以 ERROR 单独推送；
//   - 任何 OTLP 故障都不能影响本地日志写入。
package logger

import (
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog"

	ologs "github.com/hyperdxio/opentelemetry-logs-go/logs"

	"github.com/beeper/line/pkg/observability/telemetry"
)

// otlpWriter 先写本地出口，再把同一行内容镜像到 OTLP。
// 标准库 log 在内部串行化 Write 调用，因此这里不需要额外加锁。
type otlpWriter struct {
	local io.Writer
	rt    *telemetry.Runtime
}

func (w *otlpWriter) Write(p []byte) (int, error) {
	// 本地写入的返回值必须原样返回，OTLP 推送结果不影响标准库 log 的行为。
	n, err := w.local.Write(p)
	if w.rt == nil || !w.rt.Accepts(zerolog.InfoLevel) {
		return n, err
	}
	body := strings.TrimRight(string(p), "\r\n")
	if body != "" {
		// 标准库 log 无等级信息，统一按 INFO 推送；时间取当前进程时间。
		w.rt.EmitRecordAt(nil, time.Now(), body, ologs.INFO, nil)
	}
	return n, err
}

var (
	// configured 防止重复调用 Setup 时把 OTLP tee 再包一层，造成重复推送。
	configured bool
	// localLogger 始终指向本地出口，供 LocalPrintf 在不重复推送 OTLP 的前提下补写本地日志。
	localLogger = log.New(os.Stderr, "", log.LstdFlags)
)

// Setup 在保留原本地输出与格式的前提下追加 OTLP 出口，并接管 zerolog.Ctx 的默认 logger。
//
// zerolog.Ctx 在没有 context logger 时原本返回禁用日志器；这里只补 OTLP 出口，
// 不改变本地输出，避免把原本不落盘的调试日志突然写进容器日志。
func Setup(rt *telemetry.Runtime) {
	if configured {
		return
	}
	configured = true
	localLogger = log.New(log.Writer(), log.Prefix(), log.Flags())
	if rt != nil && rt.LogsEnabled() {
		log.SetOutput(&otlpWriter{local: log.Writer(), rt: rt})
	}
	if rt != nil && rt.LogsEnabled() {
		contextLogger := zerolog.New(telemetry.NewZerologSink(rt)).With().Timestamp().Logger()
		zerolog.DefaultContextLogger = &contextLogger
	}
}

// LocalPrintf 只写本地出口，供已经自行推送结构化 OTLP 事件的调用方使用，避免同一条日志重复推送。
func LocalPrintf(format string, args ...any) {
	_ = localLogger.Output(2, fmt.Sprintf(format, args...))
}

// ResetForTest 还原标准库 log 与 zerolog 默认 context logger，仅测试使用。
func ResetForTest(out io.Writer, prefix string, flags int) {
	log.SetOutput(out)
	log.SetPrefix(prefix)
	log.SetFlags(flags)
	localLogger = log.New(out, prefix, flags)
	zerolog.DefaultContextLogger = nil
	configured = false
}
