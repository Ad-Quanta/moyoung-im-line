package standalone

import "testing"

func TestLoadConfigRequiresSchema(t *testing.T) {
	t.Setenv("DB_DSN", "postgres://app:secret@127.0.0.1:5432/im?sslmode=disable")
	t.Setenv("LINE_RUNTIME_SCHEMA", "")
	if _, err := LoadConfig([]byte("listen: 127.0.0.1:29320\nprovision:\n  shared_secret: secret\ninbox:\n  push_url: http://router:8080/internal/line\n  push_secret: secret\n")); err == nil {
		t.Fatal("缺少 database_schema 时应当失败")
	}
	t.Setenv("LINE_RUNTIME_SCHEMA", "custom_line_runtime")
	cfg, err := LoadConfig([]byte("listen: 127.0.0.1:29320\ndatabase_schema: line_runtime\nprovision:\n  shared_secret: secret\ninbox:\n  push_url: http://router:8080/internal/line\n  push_secret: secret\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabaseSchema != "custom_line_runtime" {
		t.Fatalf("schema=%q", cfg.DatabaseSchema)
	}
}
