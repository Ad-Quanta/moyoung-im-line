package standalone

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/beeper/line/pkg/line"
)

type logoutClient interface {
	Logout(context.Context) error
	RefreshAccessTokenContext(context.Context, string) (*line.TokenV3IssueResult, error)
}

// logoutAll 注销当前绑定的所有 LINE 登录，保留远端注销失败的账号以便重试。
func (s *Server) logoutAll(w http.ResponseWriter, r *http.Request) {
	owner := r.URL.Query().Get("user_id")
	s.mu.Lock()
	if s.loggingOut[owner] {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, "LINE 绑定正在注销")
		return
	}
	s.loggingOut[owner] = true
	for _, attempt := range s.attempts {
		if attempt.owner == owner {
			attempt.cancel()
		}
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.loggingOut, owner)
		s.mu.Unlock()
	}()

	// 使用服务生命周期完成清理，即使 router 的 HTTP 请求提前结束，也会保存已确认的结果。
	ctx, cancel := context.WithTimeout(s.ctx, 75*time.Second)
	defer cancel()
	accounts, err := s.store.listAccounts(ctx, owner)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取 LINE 注销账号失败")
		return
	}
	status := http.StatusOK
	for _, account := range accounts {
		if ctx.Err() != nil {
			status = http.StatusBadGateway
			break
		}
		if s.runtime != nil {
			s.runtime.stopAccount(account)
		}
		current, err := s.store.GetAccount(ctx, owner, account.LoginID)
		if err != nil {
			status = http.StatusInternalServerError
			if s.runtime != nil {
				s.runtime.start(account)
			}
			continue
		}
		remoteCtx, stop := context.WithTimeout(ctx, 20*time.Second)
		err = s.logoutRemote(remoteCtx, &current)
		stop()
		if err != nil {
			// 上游响应可能含凭据，日志仅记录 HTTP 状态。
			log.Printf("LINE 远端注销失败 status=%d", line.HTTPStatusCode(err))
			if status == http.StatusOK {
				status = http.StatusBadGateway
			}
			if s.runtime != nil {
				s.runtime.start(current)
			}
			continue
		}
		// 删除账号会通过外键级联删除该账号的游标、投递队列和发送记录。
		if err := s.store.DeleteAccount(ctx, owner, current.LoginID); err != nil {
			status = http.StatusInternalServerError
		}
	}
	if status != http.StatusOK {
		writeError(w, status, "LINE 注销未完成，请重试")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) logoutRemote(ctx context.Context, account *Account) error {
	meta := &account.Metadata
	if meta.AccessToken == "" && meta.RefreshToken == "" {
		return nil
	}
	client := s.logoutClient(meta.AccessToken)
	if meta.AccessToken != "" {
		err := client.Logout(ctx)
		if err == nil || line.IsLoggedOut(err) {
			return nil
		}
		if meta.RefreshToken == "" && line.HTTPStatusCode(err) == http.StatusUnauthorized {
			// 访问凭据已被拒绝且没有可续期的会话，重复注销可以继续清理本地数据。
			return nil
		}
		if (!line.IsAuthError(err) && line.HTTPStatusCode(err) != http.StatusUnauthorized) || meta.RefreshToken == "" {
			return err
		}
	}
	// 访问令牌失效时先刷新并持久化新令牌，避免注销重试使用已经轮换的凭据。
	refreshed, err := client.RefreshAccessTokenContext(ctx, meta.RefreshToken)
	if line.IsLoggedOut(err) || line.HTTPStatusCode(err) == http.StatusUnauthorized {
		return nil
	}
	if err != nil {
		return err
	}
	updated := *account
	updated.Metadata.AccessToken = refreshed.AccessToken
	if refreshed.RefreshToken != "" {
		updated.Metadata.RefreshToken = refreshed.RefreshToken
	}
	updated.Metadata.RefreshAt = tokenRefreshAt(refreshed.DurationUntilRefreshSec)
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.store.writeCredentials(writeCtx, updated); err != nil {
		// 若刷新已成功，则继续尝试撤销新令牌，避免持久化故障遗留有效会话。
		if revokeErr := s.logoutClient(refreshed.AccessToken).Logout(ctx); revokeErr == nil || line.IsLoggedOut(revokeErr) {
			return nil
		}
		return err
	}
	*account = updated
	err = s.logoutClient(updated.Metadata.AccessToken).Logout(ctx)
	if line.IsLoggedOut(err) {
		return nil
	}
	return err
}
