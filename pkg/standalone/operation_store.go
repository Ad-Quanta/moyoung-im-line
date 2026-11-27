package standalone

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

var errSessionReplaced = errors.New("LINE 会话已被替换")

type operationCursor struct {
	revision     int64
	needsSync    bool
	nextRevision int64
}

func (s *Store) readCursor(ctx context.Context, loginID string) (operationCursor, error) {
	var cursor operationCursor
	err := s.db.QueryRowContext(ctx, `SELECT revision, full_sync_required, next_revision FROM line_operation_cursors WHERE login_id = $1`, loginID).
		Scan(&cursor.revision, &cursor.needsSync, &cursor.nextRevision)
	return cursor, err
}

// writeOperation 将游标与待投递消息原文一并提交。事务失败时，下次从上一个位置继续读取。
func (s *Store) writeOperation(ctx context.Context, account Account, revision int64, payload string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		INSERT INTO line_operation_cursors(login_id, revision)
		SELECT login_id, $1 FROM line_accounts WHERE login_id = $2 AND session_generation = $3 FOR SHARE
		ON CONFLICT(login_id) DO UPDATE SET revision = GREATEST(line_operation_cursors.revision, excluded.revision)
		WHERE NOT line_operation_cursors.full_sync_required`, revision, account.LoginID, account.generation)
	if err := checkSessionWrite(result, err); err != nil {
		return err
	}
	if payload != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO line_pending_operations(login_id, revision, payload) VALUES ($1, $2, $3) ON CONFLICT (login_id, revision) DO NOTHING`, account.LoginID, revision, payload); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// requireFullSync 保留断点与建议修复位置，等待跳过缺失历史后再恢复接收。
func (s *Store) requireFullSync(ctx context.Context, account Account, next int64) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE line_operation_cursors SET full_sync_required = TRUE, next_revision = $1
		WHERE login_id IN (SELECT login_id FROM line_accounts WHERE login_id = $2 AND session_generation = $3)`, next, account.LoginID, account.generation)
	return checkSessionWrite(result, err)
}

func (s *Store) writeCredentials(ctx context.Context, account Account) error {
	metadata, err := json.Marshal(account.Metadata)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `UPDATE line_accounts SET metadata = $1, updated_at = $2 WHERE login_id = $3 AND session_generation = $4`, string(metadata), time.Now().UTC(), account.LoginID, account.generation)
	return checkSessionWrite(result, err)
}

func checkSessionWrite(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return errSessionReplaced
	}
	return err
}

// nextPendingOperation 返回按 revision 排序的实时事件。
func (s *Store) nextPendingOperation(ctx context.Context, account Account) (int64, string, error) {
	var revision int64
	var payload string
	err := s.db.QueryRowContext(ctx, `
		SELECT revision, payload FROM line_pending_operations
		WHERE retry_after <= $1 AND login_id IN (SELECT login_id FROM line_accounts WHERE login_id = $2 AND session_generation = $3)
		ORDER BY revision LIMIT 1`, time.Now().UnixMilli(), account.LoginID, account.generation).Scan(&revision, &payload)
	return revision, payload, err
}

// acknowledgeOperation 仅在实时事件成功投递后清理记录。
func (s *Store) acknowledgeOperation(ctx context.Context, account Account, revision int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM line_pending_operations WHERE revision = $1 AND login_id IN (SELECT login_id FROM line_accounts WHERE login_id = $2 AND session_generation = $3)`, revision, account.LoginID, account.generation)
	return err
}

// deferOperation 延迟单条实时事件，避免坏事件阻塞后续消息。
func (s *Store) deferOperation(ctx context.Context, account Account, revision int64, retryAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE line_pending_operations SET retry_after = $1 WHERE revision = $2 AND login_id IN (SELECT login_id FROM line_accounts WHERE login_id = $3 AND session_generation = $4)`, retryAt.UnixMilli(), revision, account.LoginID, account.generation)
	return err
}

// resetFullSync 跳过缺失历史，只把实时游标推进到 LINE 当前最新位置。
func (s *Store) resetFullSync(ctx context.Context, account Account, revision int64) error {
	result, err := s.db.ExecContext(ctx, `UPDATE line_operation_cursors SET revision = $1, full_sync_required = FALSE, next_revision = 0
		WHERE login_id IN (SELECT login_id FROM line_accounts WHERE login_id = $2 AND session_generation = $3)`, revision, account.LoginID, account.generation)
	return checkSessionWrite(result, err)
}
