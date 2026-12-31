package standalone

import "testing"

func TestLoadConfigUsesEnvironmentSchemaAndDefaults(t *testing.T) {
	t.Setenv("DB_DSN", "postgres://app:secret@127.0.0.1:5432/im?sslmode=disable")
	t.Setenv("LINE_RUNTIME_SCHEMA", "custom_line_runtime")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabaseSchema != "custom_line_runtime" {
		t.Fatalf("schema=%q", cfg.DatabaseSchema)
	}
	if cfg.Listen != defaultListen {
		t.Fatalf("listen=%q", cfg.Listen)
	}
	if !cfg.QRLogin {
		t.Fatal("默认应开启扫码登录")
	}
	if cfg.Inbox.PushURL != defaultPushURL {
		t.Fatalf("push URL=%q", cfg.Inbox.PushURL)
	}
}

func TestLoadConfigRequiresRuntimeSchema(t *testing.T) {
	t.Setenv("DB_DSN", "postgres://app:secret@127.0.0.1:5432/im?sslmode=disable")
	t.Setenv("LINE_RUNTIME_SCHEMA", "")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("缺少 LINE_RUNTIME_SCHEMA 时应当失败")
	}
}
