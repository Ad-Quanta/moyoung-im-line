package standalone

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

//go:embed migrations/000001_init.up.sql
var initialSchema string

// ErrAccountOwner 表示同一个远端账号已分配给另一个绑定。
var ErrAccountOwner = errors.New("LINE 账号已属于其他绑定")

// Store 保存已完成的 LINE 登录以及重启恢复所需的数据。
type Store struct{ db *sql.DB }

// OpenStore 访问配置指定的 LINE 运行状态 schema，并执行版本化 migration。
func OpenStore(ctx context.Context, dsn, schema string) (*Store, error) {
	if err := validateSchema(schema); err != nil {
		return nil, fmt.Errorf("database_schema: %w", err)
	}
	return openStore(ctx, dsn, schema)
}

func openStore(ctx context.Context, dsn, schema string) (*Store, error) {
	cfg, err := pgx.ParseConfig(strings.TrimSpace(dsn))
	if err != nil {
		return nil, errors.New("LINE PostgreSQL DSN 格式无效")
	}
	// 每次建立连接时指定 schema，连接重建后也只访问 LINE 的表。
	cfg.RuntimeParams["search_path"] = pgx.Identifier{schema}.Sanitize()
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(1)
	// 配置中的 schema 不要求管理员预先创建。迁移版本表仍记录在该 schema 内。
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS "+quoteSchema(schema)); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("创建 LINE schema: %w", err)
	}
	if err := initializeStore(ctx, db, schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("初始化 LINE PostgreSQL 状态库: %w", err)
	}
	return &Store{db: db}, nil
}

func initializeStore(ctx context.Context, db *sql.DB, schema string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var schemaOK bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(current_schema() = $1, false)`, schema).Scan(&schemaOK); err != nil {
		return err
	}
	if !schemaOK {
		return fmt.Errorf("schema %s 不存在或当前账号无 USAGE 权限", schema)
	}
	// 并行启动时串行执行迁移，版本记录与建表一并提交。
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(current_schema()::text, 0))`); err != nil {
		return err
	}
	// line_runtime_schema_migrations 是本服务的 migration 版本表，不和 Router 的 schema_migrations 混用。
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS line_runtime_schema_migrations (version INTEGER PRIMARY KEY)`); err != nil {
		return err
	}
	var version int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM line_runtime_schema_migrations`).Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		if _, err := tx.ExecContext(ctx, initialSchema); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO line_runtime_schema_migrations(version) VALUES (1)`); err != nil {
			return err
		}
	case 1:
	default:
		return fmt.Errorf("不支持的 LINE PostgreSQL 状态库版本 %d", version)
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

// SaveAccount 只允许同一绑定更新账号，防止另一绑定覆盖账号凭据。
func (s *Store) SaveAccount(ctx context.Context, account Account) error {
	return s.saveLogin(ctx, &account)
}

// saveLogin 设置新会话版本，避免被旧账号任务覆盖。
func (s *Store) saveLogin(ctx context.Context, account *Account) error {
	generation := rand.Text()
	if strings.TrimSpace(account.LoginID) == "" || strings.TrimSpace(account.OwnerID) == "" {
		return errors.New("login_id 和 owner_id 不能为空")
	}
	metadata, err := json.Marshal(account.Metadata)
	if err != nil {
		return fmt.Errorf("编码 LINE 账号状态: %w", err)
	}
	now := time.Now().UTC()
	result, err := s.db.ExecContext(ctx, `
        INSERT INTO line_accounts (login_id, owner_id, display_name, metadata, updated_at, session_generation)
        VALUES ($1, $2, $3, $4, $5, $6)
        ON CONFLICT(login_id) DO UPDATE SET display_name=excluded.display_name,
            metadata=excluded.metadata, updated_at=excluded.updated_at, session_generation=excluded.session_generation
        WHERE line_accounts.owner_id = excluded.owner_id`,
		account.LoginID, account.OwnerID, account.DisplayName, string(metadata), now, generation)
	if err != nil {
		return fmt.Errorf("保存 LINE 账号: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrAccountOwner
	}
	account.generation = generation
	return nil
}

// GetAccountByLoginID 按 LINE 账号 ID 查找当前记录，用于新设备替换旧设备。
func (s *Store) GetAccountByLoginID(ctx context.Context, loginID string) (Account, error) {
	var account Account
	var metadata string
	err := s.db.QueryRowContext(ctx, `
        SELECT login_id, owner_id, display_name, metadata, updated_at, session_generation
        FROM line_accounts WHERE login_id = $1`, loginID).Scan(
		&account.LoginID, &account.OwnerID, &account.DisplayName, &metadata, &account.UpdatedAt, &account.generation)
	if err != nil {
		return Account{}, err
	}
	if err := json.Unmarshal([]byte(metadata), &account.Metadata); err != nil {
		return Account{}, fmt.Errorf("解码 LINE 账号状态: %w", err)
	}
	return account, nil
}

// ReplaceAccount 用新设备记录原子替换同一 LINE 账号的旧绑定。
func (s *Store) ReplaceAccount(ctx context.Context, account Account) error {
	generation := rand.Text()
	if strings.TrimSpace(account.LoginID) == "" || strings.TrimSpace(account.OwnerID) == "" {
		return errors.New("login_id 和 owner_id 不能为空")
	}
	metadata, err := json.Marshal(account.Metadata)
	if err != nil {
		return fmt.Errorf("编码 LINE 账号状态: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM line_accounts WHERE login_id = $1`, account.LoginID); err != nil {
		return fmt.Errorf("删除旧 LINE 账号: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `
        INSERT INTO line_accounts (login_id, owner_id, display_name, metadata, updated_at, session_generation)
        VALUES ($1, $2, $3, $4, $5, $6)`,
		account.LoginID, account.OwnerID, account.DisplayName, string(metadata), time.Now().UTC(), generation); err != nil {
		return fmt.Errorf("保存新 LINE 账号: %w", err)
	}
	return tx.Commit()
}

// GetAccount 读取指定绑定下的账号，使用 sql.ErrNoRows 表示绑定下没有该账号。
func (s *Store) GetAccount(ctx context.Context, ownerID, loginID string) (Account, error) {
	var account Account
	var metadata string
	err := s.db.QueryRowContext(ctx, `
        SELECT login_id, owner_id, display_name, metadata, updated_at, session_generation
        FROM line_accounts WHERE login_id = $1 AND owner_id = $2`, loginID, ownerID).Scan(
		&account.LoginID, &account.OwnerID, &account.DisplayName, &metadata, &account.UpdatedAt, &account.generation)
	if err != nil {
		return Account{}, fmt.Errorf("读取 LINE 账号: %w", err)
	}
	if err := json.Unmarshal([]byte(metadata), &account.Metadata); err != nil {
		return Account{}, fmt.Errorf("解码 LINE 账号状态: %w", err)
	}
	return account, nil
}

// DeleteAccount 只清理当前绑定拥有的账号。
func (s *Store) DeleteAccount(ctx context.Context, ownerID, loginID string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM line_accounts WHERE login_id = $1 AND owner_id = $2", loginID, ownerID)
	if err != nil {
		return fmt.Errorf("删除 LINE 账号: %w", err)
	}
	return nil
}

// listAccounts 读取绑定拥有的已保存账号，凭据只用于服务内部恢复。
func (s *Store) listAccounts(ctx context.Context, ownerID string) ([]Account, error) {
	return s.readAccounts(ctx, "WHERE owner_id = $1", ownerID)
}

// allAccounts 仅在独立进程启动时恢复各绑定的已保存会话。
func (s *Store) allAccounts(ctx context.Context) ([]Account, error) {
	return s.readAccounts(ctx, "")
}

func (s *Store) readAccounts(ctx context.Context, filter string, args ...any) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, `
        SELECT login_id, owner_id, display_name, metadata, updated_at, session_generation
        FROM line_accounts `+filter+` ORDER BY login_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accounts := make([]Account, 0)
	for rows.Next() {
		var account Account
		var metadata string
		if err := rows.Scan(&account.LoginID, &account.OwnerID, &account.DisplayName, &metadata, &account.UpdatedAt, &account.generation); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(metadata), &account.Metadata); err != nil {
			return nil, err
		}
		accounts = append(accounts, account)
	}
	return accounts, rows.Err()
}

func quoteSchema(schema string) string {
	return `"` + schema + `"`
}
