package standalone

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config 是 LINE 独立运行时配置，不再依赖 Matrix 或 mautrix 配置结构。
type Config struct {
	Listen         string `yaml:"listen"`
	DatabaseDSN    string `yaml:"-"`
	DatabaseSchema string `yaml:"database_schema"`

	QRLogin bool `yaml:"qr_login"`

	Provision ProvisionConfig `yaml:"provision"`
	Inbox     InboxConfig     `yaml:"inbox"`
}

// ProvisionConfig 保存独立 provision HTTP 的鉴权配置。
type ProvisionConfig struct {
	SharedSecret string `yaml:"shared_secret"`
}

// InboxConfig 保存 router 收件箱推送配置。
type InboxConfig struct {
	PushURL    string `yaml:"push_url"`
	PushSecret string `yaml:"push_secret"`
}

// LoadConfig 从独立 YAML 文件读取配置并执行启动前校验。
func LoadConfig(data []byte) (Config, error) {
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("解析 LINE 独立配置失败: %w", err)
	}
	// 连接与主仓共用 DB_DSN。schema 只从配置读取，不在代码中写死。
	cfg.DatabaseDSN = strings.TrimSpace(os.Getenv("DB_DSN"))
	if schema := strings.TrimSpace(os.Getenv("LINE_RUNTIME_SCHEMA")); schema != "" {
		cfg.DatabaseSchema = schema
	}
	cfg.DatabaseSchema = strings.TrimSpace(cfg.DatabaseSchema)
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate 检查独立运行时必须具备的配置。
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
		return fmt.Errorf("DB_DSN 不能包含 search_path，schema 必须写在 database_schema")
	}
	if err := validateSchema(c.DatabaseSchema); err != nil {
		return fmt.Errorf("database_schema: %w", err)
	}
	if strings.TrimSpace(c.Provision.SharedSecret) == "" {
		return fmt.Errorf("provision.shared_secret 不能为空")
	}
	pushURL, err := url.Parse(strings.TrimSpace(c.Inbox.PushURL))
	if err != nil || pushURL.Hostname() == "" || (pushURL.Scheme != "http" && pushURL.Scheme != "https") || pushURL.User != nil || pushURL.RawQuery != "" || pushURL.Fragment != "" {
		return fmt.Errorf("inbox.push_url 必须是有效的 HTTP 或 HTTPS 地址")
	}
	if strings.TrimSpace(c.Inbox.PushSecret) == "" {
		return fmt.Errorf("inbox.push_secret 不能为空")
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
