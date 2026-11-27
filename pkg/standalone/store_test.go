package standalone

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"testing"
)

// 验证重开数据库可恢复状态，其他绑定不能读取、覆盖或删除它。
func TestAccountStorePersistenceAndOwnership(t *testing.T) {
	ctx := context.Background()
	dsn, schema := testStoreSchema(t)
	store, err := openStore(ctx, dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	account := Account{LoginID: "u123", OwnerID: "binding-a", DisplayName: "测试账号", Metadata: AccountMetadata{Mid: "u123", AccessToken: "token", OpRevision: 123, WrappedNonce: "nonce", KDFParameter1: "kdf1", KDFParameter2: "kdf2"}}
	if err := store.SaveAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openStore(ctx, dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	otherOwner := "binding-b"
	if _, err := store.GetAccount(ctx, otherOwner, account.LoginID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("跨绑定读取返回 %v", err)
	}
	other := account
	other.OwnerID = otherOwner
	if err := store.SaveAccount(ctx, other); !errors.Is(err, ErrAccountOwner) {
		t.Fatalf("跨绑定写入返回 %v", err)
	}
	if err := store.DeleteAccount(ctx, otherOwner, account.LoginID); err != nil {
		t.Fatal(err)
	}
	restored, err := store.GetAccount(ctx, account.OwnerID, account.LoginID)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Metadata.OpRevision != account.Metadata.OpRevision || restored.Metadata.AccessToken != account.Metadata.AccessToken || restored.UpdatedAt.IsZero() {
		t.Fatal("重开数据库后账号状态恢复不完整")
	}
	if restored.Metadata.WrappedNonce != "nonce" || restored.Metadata.KDFParameter1 != "kdf1" || restored.Metadata.KDFParameter2 != "kdf2" {
		t.Fatal("重开数据库后 E2EE storage 参数恢复不完整")
	}
	if err := store.DeleteAccount(ctx, account.OwnerID, account.LoginID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetAccount(ctx, account.OwnerID, account.LoginID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("删除后的读取返回 %v", err)
	}
}

// 每个测试使用随机 schema，避免测试间共享账号、游标和会话代际。
func testStoreSchema(t *testing.T) (string, string) {
	t.Helper()
	dsn := os.Getenv("LINE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("未设置 LINE_TEST_POSTGRES_DSN")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal("测试 PostgreSQL DSN 无效")
	}
	t.Cleanup(func() { _ = db.Close() })
	schema := "line_test_" + rand.Text()
	identifier := pgx.Identifier{schema}.Sanitize()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := db.ExecContext(ctx, "DROP SCHEMA "+identifier+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	return dsn, schema
}

func openTestStore(t *testing.T, ctx context.Context) (*Store, error) {
	t.Helper()
	dsn, schema := testStoreSchema(t)
	return openStore(ctx, dsn, schema)
}
