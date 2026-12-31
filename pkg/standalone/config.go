package standalone

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
)

const (
	// LINE 服务的 HTTP 入口固定在 Compose 暴露的容器端口。
	defaultListen = "0.0.0.0:29320"
	// LINE 默认开启扫码登录，邮箱登录始终保留。
	defaultQRLogin = true
	// Router 与 LINE 服务在同一个 im-net 网络中，使用服务名访问收件箱接口。
	defaultPushURL = "http://im-router:8080/internal/line"
)

// Config 是 LINE 独立运行时配置。运行参数使用代码默认值，schema 使用环境变量。
type Config struct {
	Listen         string
	DatabaseDSN    string
	DatabaseSchema string

	QRLogin bool
	Inbox   InboxConfig
}

// InboxConfig 保存 Router 收件箱推送配置。
type InboxConfig struct {
	PushURL string
}

// LoadConfig 从环境变量加载独立运行时配置，不再读取 YAML 文件。
func LoadConfig() (Config, error) {
	cfg := Config{
		Listen:         defaultListen,
		DatabaseDSN:    strings.TrimSpace(os.Getenv("DB_DSN")),
		DatabaseSchema: strings.TrimSpace(os.Getenv("LINE_RUNTIME_SCHEMA")),
		QRLogin:        defaultQRLogin,
		Inbox:          InboxConfig{PushURL: defaultPushURL},
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate 检查独立运行时必须具备的环境配置和代码默认配置。
func (c Config) Validate() error {
	if strings.TrimSpace(c.Listen) == "" {
		return fmt.Errorf("listen 不能为空")
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("listen 无效: %w", err)
	}
	dsn, err := url.Parse(strings.TrimSpace(c.DatabaseDSN))
	if err != nil || (dsn.Scheme != "postgres" && dsn.Scheme != "postgresql") || strings.Trim(dsn.Path, "/") == "" {
		return fmt.Errorf("DB_DSN 必须是包含数据库名的 PostgreSQL URL")
	}
	if strings.TrimSpace(dsn.Query().Get("search_path")) != "" {
		return fmt.Errorf("DB_DSN 不能包含 search_path，schema 必须写在 LINE_RUNTIME_SCHEMA")
	}
	if err := validateSchema(c.DatabaseSchema); err != nil {
		return fmt.Errorf("LINE_RUNTIME_SCHEMA: %w", err)
	}
	pushURL, err := url.Parse(strings.TrimSpace(c.Inbox.PushURL))
	if err != nil || pushURL.Hostname() == "" || (pushURL.Scheme != "http" && pushURL.Scheme != "https") || pushURL.User != nil || pushURL.RawQuery != "" || pushURL.Fragment != "" {
		return fmt.Errorf("LINE 收件箱推送地址必须是有效的 HTTP 或 HTTPS 地址")
	}
	return nil
}

// 只接受普通 PostgreSQL 标识符，创建 schema 时才加引号。
var schemaPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

func validateSchema(schema string) error {
	if !schemaPattern.MatchString(schema) {
		return fmt.Errorf("名称无效")
	}
	lower := strings.ToLower(schema)
	if lower == "information_schema" || lower == "pg_catalog" || strings.HasPrefix(lower, "pg_") {
		return fmt.Errorf("不能使用系统 schema")
	}
	return nil
}
