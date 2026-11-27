-- 四张运行状态表随账号注销级联清理。
CREATE TABLE line_accounts (
    login_id TEXT PRIMARY KEY NOT NULL, owner_id TEXT NOT NULL, display_name TEXT NOT NULL,
    metadata TEXT NOT NULL, updated_at TIMESTAMPTZ NOT NULL, session_generation TEXT NOT NULL DEFAULT ''
);
CREATE INDEX line_accounts_owner_idx ON line_accounts(owner_id);
CREATE TABLE line_operation_cursors (
    login_id TEXT PRIMARY KEY NOT NULL REFERENCES line_accounts(login_id) ON DELETE CASCADE,
    revision BIGINT NOT NULL, full_sync_required BOOLEAN NOT NULL DEFAULT FALSE, next_revision BIGINT NOT NULL DEFAULT 0
);
CREATE TABLE line_pending_operations (
    login_id TEXT NOT NULL REFERENCES line_accounts(login_id) ON DELETE CASCADE,
    revision BIGINT NOT NULL, payload TEXT NOT NULL, retry_after BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (login_id, revision)
);
CREATE INDEX line_pending_operations_ready_idx ON line_pending_operations(login_id, retry_after, revision);
CREATE TABLE line_send_attempts (
    login_id TEXT NOT NULL REFERENCES line_accounts(login_id) ON DELETE CASCADE,
    session_generation TEXT NOT NULL, request_sequence BIGINT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('sending', 'sent', 'rejected', 'unknown', 'media_pending')),
    message_id TEXT NOT NULL DEFAULT '', sent_at TEXT NOT NULL DEFAULT '', PRIMARY KEY (login_id, request_sequence)
);
