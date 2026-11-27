package standalone

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/beeper/line/pkg/line"
)

type stubLogoutClient struct {
	logout  func() error
	refresh func() (*line.TokenV3IssueResult, error)
}

func (c stubLogoutClient) Logout(context.Context) error { return c.logout() }
func (c stubLogoutClient) RefreshAccessTokenContext(context.Context, string) (*line.TokenV3IssueResult, error) {
	return c.refresh()
}

func TestLogoutAllCleansBindingAndRetriesFailedAccount(t *testing.T) {
	server, store := testServer(t)
	defer store.Close()
	ctx := context.Background()
	for _, account := range []Account{
		{LoginID: "a-success", OwnerID: "owner", Metadata: AccountMetadata{AccessToken: "success"}},
		{LoginID: "b-retry", OwnerID: "owner", Metadata: AccountMetadata{AccessToken: "expired", RefreshToken: "refresh"}},
		{LoginID: "c-other", OwnerID: "other", Metadata: AccountMetadata{AccessToken: "other"}},
	} {
		if err := store.saveLogin(ctx, &account); err != nil {
			t.Fatal(err)
		}
		if _, err := store.beginSend(ctx, account); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO line_operation_cursors (login_id, revision) VALUES ($1, 1)`, account.LoginID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO line_pending_operations (login_id, revision, payload) VALUES ($1, 1, '{}')`, account.LoginID); err != nil {
			t.Fatal(err)
		}
	}
	attempts := map[string]int{}
	server.logoutClient = func(token string) logoutClient {
		return stubLogoutClient{logout: func() error {
			attempts[token]++
			switch token {
			case "success":
				return nil
			case "expired":
				return &line.HTTPError{StatusCode: http.StatusUnauthorized}
			case "renewed":
				if attempts[token] == 1 {
					return errors.New("temporary failure")
				}
				return errors.New("V3_TOKEN_CLIENT_LOGGED_OUT")
			default:
				t.Fatalf("注销请求使用了不属于当前绑定的 token %q", token)
				return nil
			}
		}, refresh: func() (*line.TokenV3IssueResult, error) {
			if token != "expired" {
				t.Fatalf("意外刷新 %q", token)
			}
			return &line.TokenV3IssueResult{AccessToken: "renewed", RefreshToken: "rotated"}, nil
		}}
	}
	// 注销同时取消当前绑定的登录流程，另一绑定流程仍然可用。
	ownerCtx, cancelOwner := context.WithCancel(ctx)
	otherCtx, cancelOther := context.WithCancel(ctx)
	defer cancelOwner()
	defer cancelOther()
	server.attempts["owner-try"] = &loginAttempt{owner: "owner", ctx: ownerCtx, cancel: cancelOwner}
	server.attempts["other-try"] = &loginAttempt{owner: "other", ctx: otherCtx, cancel: cancelOther}
	handler := server.Handler()
	logout := func(secret string) int {
		request := httptest.NewRequest(http.MethodPost, provisionPath+"/logout/all?user_id=owner", nil)
		request.Header.Set("Authorization", "Bearer "+secret)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Code
	}
	if status := logout("wrong"); status != http.StatusUnauthorized {
		t.Fatalf("未授权状态码 %d", status)
	}
	if status := logout("secret"); status != http.StatusBadGateway {
		t.Fatalf("首次注销状态码 %d", status)
	}
	if ownerCtx.Err() == nil || otherCtx.Err() != nil {
		t.Fatal("登录流程取消范围错误")
	}
	if _, err := store.GetAccount(ctx, "owner", "a-success"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("成功账号未清理: %v", err)
	}
	account, err := store.GetAccount(ctx, "owner", "b-retry")
	if err != nil || account.Metadata.AccessToken != "renewed" || account.Metadata.RefreshToken != "rotated" {
		t.Fatalf("重试凭据未保存: %v", err)
	}
	for range 2 {
		if status := logout("secret"); status != http.StatusOK {
			t.Fatalf("重试注销状态码 %d", status)
		}
	}
	if attempts["success"] != 1 || attempts["expired"] != 1 || attempts["renewed"] != 2 {
		t.Fatalf("调用次数错误: %v", attempts)
	}
	for _, table := range []string{"line_accounts", "line_send_attempts", "line_operation_cursors", "line_pending_operations"} {
		var count int
		if err := store.db.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE login_id = 'c-other'").Scan(&count); err != nil || count != 1 {
			t.Fatalf("%s 另一绑定的数据错误: %d %v", table, count, err)
		}
		if err := store.db.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE login_id != 'c-other'").Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s 注销绑定的残留数据: %d %v", table, count, err)
		}
	}
}

// 远端注销前等待实时任务退出，以便使用该任务最后保存的访问令牌。
func TestLogoutStopsRuntimeBeforeRevokingCredentials(t *testing.T) {
	server, store := testServer(t)
	defer store.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	account := Account{LoginID: "u-worker", OwnerID: "owner", Metadata: AccountMetadata{AccessToken: "old"}}
	if err := store.saveLogin(ctx, &account); err != nil {
		t.Fatal(err)
	}
	workerCtx, stopWorker := context.WithCancel(ctx)
	defer stopWorker()
	worker := &accountWorker{generation: account.generation, cancel: stopWorker, done: make(chan struct{})}
	server.runtime = &accountRuntime{workers: map[string]*accountWorker{account.LoginID: worker}}
	go func() {
		defer close(worker.done)
		<-workerCtx.Done()
		if ctx.Err() == nil {
			account.Metadata.AccessToken = "latest"
			if err := store.writeCredentials(ctx, account); err != nil {
				t.Errorf("保存最新凭据: %v", err)
			}
		}
	}()
	server.logoutClient = func(token string) logoutClient {
		if token != "latest" {
			t.Errorf("注销使用了旧凭据 %q", token)
		}
		return stubLogoutClient{logout: func() error { return nil }}
	}
	request := httptest.NewRequest(http.MethodPost, provisionPath+"/logout/all?user_id=owner", nil)
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || len(server.runtime.workers) != 0 {
		t.Fatalf("注销状态 %d，剩余任务 %d", response.Code, len(server.runtime.workers))
	}
}
