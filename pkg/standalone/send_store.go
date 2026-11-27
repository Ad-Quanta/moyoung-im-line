package standalone

import (
	"context"
	"time"
)

// beginSend 为当前账号分配持久化的请求序号，先保存发送意图再调用 LINE。
func (s *Store) beginSend(ctx context.Context, account Account) (int64, error) {
	// 锁住账号，保证同一账号并发发送时依次分配序号。
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var loginID string
	if err := tx.QueryRowContext(ctx, `SELECT login_id FROM line_accounts WHERE login_id = $1 AND session_generation = $2 FOR UPDATE`, account.LoginID, account.generation).Scan(&loginID); err != nil {
		return 0, err
	}
	var sequence int64
	err = tx.QueryRowContext(ctx, `
		INSERT INTO line_send_attempts (login_id, session_generation, request_sequence, status)
		SELECT login_id, session_generation, COALESCE((SELECT MAX(request_sequence) FROM line_send_attempts WHERE login_id = a.login_id), 0) + 1, 'sending'
		FROM line_accounts a WHERE a.login_id = $1 AND a.session_generation = $2
		RETURNING request_sequence`, account.LoginID, account.generation).Scan(&sequence)
	if err != nil {
		return 0, err
	}
	return sequence, tx.Commit()
}

// finishSend 在 HTTP 取消后仍记录结果，明文媒体只能以同一消息 ID 从待上传转为已发送。
func (s *Store) finishSend(ctx context.Context, account Account, sequence int64, status string, response inboxSendResponse) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	result, err := s.db.ExecContext(ctx, `UPDATE line_send_attempts SET status = $1, message_id = $2, sent_at = $3
		WHERE login_id = $4 AND session_generation = $5 AND request_sequence = $6 AND (status = 'sending' OR (status = 'media_pending' AND $7 = 'sent' AND message_id = $8))`,
		status, response.MessageID, response.Timestamp, account.LoginID, account.generation, sequence, status, response.MessageID)
	return checkSessionWrite(result, err)
}
