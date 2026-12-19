package standalone

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/beeper/line/pkg/line"
)

const provisionPath = "/_matrix/provision/v3"

// Server 承接 router 的登录协议和绑定查询，流程归属由 user_id 确定。
type Server struct {
	ctx          context.Context
	cfg          Config
	store        *Store
	mu           sync.Mutex
	attempts     map[string]*loginAttempt
	loggingOut   map[string]bool
	logoutClient func(string) logoutClient
	runtime      *accountRuntime
	sendClient   func(string) sendClient
}

// NewServer 将登录流程绑定到服务生命周期，允许 router 通过多次请求推进同一流程。
func NewServer(ctx context.Context, cfg Config, store *Store) *Server {
	return &Server{ctx: ctx, cfg: cfg, store: store, attempts: make(map[string]*loginAttempt), loggingOut: make(map[string]bool),
		sendClient:   func(token string) sendClient { return line.NewClient(token) },
		logoutClient: func(token string) logoutClient { return line.NewClient(token) }}
}

// Handler 注册独立运行时的 HTTP 入口，兼容 router 已使用的路径。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	provision := http.NewServeMux()
	provision.HandleFunc("GET /login/flows", s.flows)
	provision.HandleFunc("POST /login/start/{flowID}", s.start)
	provision.HandleFunc("POST /login/step/{processID}/{stepID}/{stepType}", s.advance)

	provision.HandleFunc("POST /login/cancel/{processID}", s.cancelAttempt)
	provision.HandleFunc("GET /whoami", s.whoami)
	provision.HandleFunc("POST /inbox/send/{loginID}", s.sendInbox)
	provision.HandleFunc("POST /inbox/download/{loginID}", s.downloadInbox)
	provision.HandleFunc("POST /logout/all", s.logoutAll)
	mux.Handle(provisionPath+"/", http.StripPrefix(provisionPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 内网入口仍按绑定键执行业务校验。
		owner := r.URL.Query().Get("user_id")
		if strings.TrimSpace(owner) == "" {
			writeError(w, http.StatusBadRequest, "缺少 user_id")
			return
		}
		if strings.HasPrefix(r.URL.Path, "/inbox/") {
			s.mu.Lock()
			loggingOut := s.loggingOut[strings.TrimSpace(owner)]
			s.mu.Unlock()
			if loggingOut {
				writeError(w, http.StatusConflict, "LINE 绑定正在注销")
				return
			}
		}
		provision.ServeHTTP(w, r)
	})))
	return mux
}

func (s *Server) flows(w http.ResponseWriter, _ *http.Request) {
	flows := []map[string]string{{"id": LoginFlowIDEmail, "name": "邮箱登录", "description": "使用 LINE 邮箱和密码登录"}}
	if s.cfg.QRLogin {
		flows = append(flows, map[string]string{"id": LoginFlowIDQR, "name": "扫码登录", "description": "使用 LINE App 扫码登录"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"flows": flows})
}

func (s *Server) start(w http.ResponseWriter, r *http.Request) {
	flowID := r.PathValue("flowID")
	if flowID != LoginFlowIDEmail && !(flowID == LoginFlowIDQR && s.cfg.QRLogin) {
		writeError(w, http.StatusNotFound, "不支持的 LINE 登录方式")
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	a := &loginAttempt{owner: r.URL.Query().Get("user_id"), ctx: ctx, cancel: cancel}
	// 先登记流程，使注销也能取消正在生成的二维码。
	id := rand.Text()
	a.mu.Lock()
	defer a.mu.Unlock()
	s.mu.Lock()
	if s.loggingOut[a.owner] {
		s.mu.Unlock()
		cancel()
		writeError(w, http.StatusConflict, "LINE 绑定正在注销")
		return
	}
	s.attempts[id] = a
	s.mu.Unlock()
	context.AfterFunc(ctx, func() {
		s.mu.Lock()
		delete(s.attempts, id)
		s.mu.Unlock()
		a.mu.Lock()
		defer a.mu.Unlock()
		a.close()
	})
	step := a.showCredentials("请输入 LINE 邮箱和密码")
	if flowID == LoginFlowIDQR {
		// 创建二维码时若请求已离开，立即回收未交付给 router 的流程。
		stop := context.AfterFunc(r.Context(), cancel)
		var err error
		step, err = a.startQR()
		if !stop() || err != nil || ctx.Err() != nil {
			cancel()
			writeError(w, http.StatusBadGateway, "创建 LINE 登录二维码失败")
			return
		}
	}
	step.LoginID = id
	a.step = step
	writeJSON(w, http.StatusOK, step)
}

func (s *Server) advance(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("processID")
	s.mu.Lock()
	a, ok := s.findAttempt(r)
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, "登录流程不存在或已结束")
		return
	}
	if !a.mu.TryLock() {
		writeError(w, http.StatusConflict, "登录步骤正在处理")
		return
	}
	defer a.mu.Unlock()
	if a.ctx.Err() != nil || a.step.StepID != r.PathValue("stepID") || a.step.Type != r.PathValue("stepType") {
		writeError(w, http.StatusConflict, "登录步骤已失效")
		return
	}
	var fields map[string]string
	if a.step.Type == "user_input" {
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if err := json.NewDecoder(r.Body).Decode(&fields); err != nil || strings.TrimSpace(fields["email"]) == "" || fields["password"] == "" {
			writeError(w, http.StatusBadRequest, "请输入有效的 LINE 邮箱和密码")
			return
		}
	}
	// 请求中断时停止本次登录，避免客户端已离开后仍写入账号。
	stop := context.AfterFunc(r.Context(), a.cancel)
	defer stop()
	// 处理时限略短于 router 的请求超时，确保失败时可返回明确的 HTTP 响应。
	timeout := 190 * time.Second
	if a.step.Type == "user_input" {
		timeout = 110 * time.Second
	}
	timer := time.AfterFunc(timeout, a.cancel)
	defer timer.Stop()
	next, result, err := a.advance(fields)
	if err == nil {
		err = a.ctx.Err()
	}
	if err == nil && result != nil {
		var account Account
		account, err = verifiedAccount(a.ctx, a, result)
		var previous Account
		hasPrevious := false
		if err == nil {
			// 保存与主动取消使用同一把锁，账号查询和替换必须在同一临界区内完成。
			s.mu.Lock()
			err = a.ctx.Err()
			if err == nil {
				previous, err = s.store.GetAccountByLoginID(a.ctx, account.LoginID)
				if errors.Is(err, sql.ErrNoRows) {
					err = nil
				} else if err == nil {
					hasPrevious = true
				}
			}
			if err == nil && hasPrevious && s.runtime != nil {
				s.runtime.stopAccount(previous)
			}
			if err == nil {
				if hasPrevious {
					err = s.store.ReplaceAccount(a.ctx, account)
				} else {
					err = s.store.saveLogin(a.ctx, &account)
				}
			}
			if err == nil {
				delete(s.attempts, id)
				next = LoginStep{Type: "complete", Complete: &LoginCompletion{UserLoginID: account.LoginID}}
				a.cancel()
				if s.runtime != nil {
					s.runtime.start(account)
				}
			}
			s.mu.Unlock()
			if err == nil && hasPrevious {
				go s.logoutPreviousAccount(previous)
			}
		}
	}

	if err != nil {
		// 记录完成手机验证后的真实失败阶段，便于区分上游验证、账号校验和密钥导出错误。
		log.Printf("LINE 登录流程失败 process_id=%s step_id=%s: %v", id, a.step.StepID, err)
		a.cancel()
		switch {
		case errors.Is(err, ErrAccountOwner):
			writeError(w, http.StatusConflict, "该 LINE 账号已被其他绑定使用")
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusGone, "LINE 登录已取消或超时")
		default:
			writeError(w, http.StatusBadGateway, "LINE 登录失败，请重新发起")
		}
		return
	}
	next.LoginID = id
	a.step = next
	writeJSON(w, http.StatusOK, next)
}

// logoutPreviousAccount 只使用旧设备凭据注销，失败不影响新设备登录。
func (s *Server) logoutPreviousAccount(account Account) {
	ctx, cancel := context.WithTimeout(s.ctx, 60*time.Second)
	defer cancel()
	if account.Metadata.AccessToken == "" {
		return
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		err := s.logoutClient(account.Metadata.AccessToken).Logout(ctx)
		if err == nil || line.IsLoggedOut(err) || line.HTTPStatusCode(err) == http.StatusUnauthorized {
			return
		}
		log.Printf("LINE 旧设备注销重试失败 status=%d", line.HTTPStatusCode(err))
		select {
		case <-ctx.Done():
			log.Printf("LINE 旧设备注销重试超时")
			return
		case <-ticker.C:
		}
	}
}

// findAttempt 必须在持有 s.mu 时调用，结束的流程不可继续访问。
func (s *Server) findAttempt(r *http.Request) (*loginAttempt, bool) {
	a := s.attempts[r.PathValue("processID")]
	return a, a != nil && a.owner == r.URL.Query().Get("user_id") && a.ctx.Err() == nil
}

func (s *Server) cancelAttempt(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	a, ok := s.findAttempt(r)
	if ok {
		a.cancel()
		delete(s.attempts, r.PathValue("processID"))
	}
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, "登录流程不存在或已结束")
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) whoami(w http.ResponseWriter, r *http.Request) {
	accounts, err := s.store.listAccounts(r.Context(), r.URL.Query().Get("user_id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取 LINE 账号失败")
		return
	}
	logins := make([]map[string]any, 0, len(accounts))
	for _, account := range accounts {
		state := stateConnecting
		var disconnectedSince time.Time
		if s.runtime != nil {
			state, disconnectedSince = s.runtime.stateInfo(account)
		} else if account.Metadata.SessionInvalidated || account.Metadata.SessionExpired {
			state = stateBadCredentials
		}
		login := map[string]any{
			"id": account.LoginID, "name": account.DisplayName, "state_event": state,
			"profile": map[string]string{"name": account.DisplayName},
		}
		if !disconnectedSince.IsZero() {
			login["state_since"] = disconnectedSince.Format(time.RFC3339Nano)
			log.Printf("LINE 账号状态 login_id=%s state=%s state_since=%s", account.LoginID, state, disconnectedSince.Format(time.RFC3339Nano))
		}
		logins = append(logins, login)
	}
	writeJSON(w, http.StatusOK, map[string]any{"logins": logins})
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, LoginStep{Error: message, ErrCode: "M_UNKNOWN"})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
