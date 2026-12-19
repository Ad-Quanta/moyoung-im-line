package standalone

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/beeper/line/pkg/line"
)

const (
	stateConnecting     = "CONNECTING"
	stateConnected      = "CONNECTED"
	stateDisconnected   = "TRANSIENT_DISCONNECT"
	stateBadCredentials = "BAD_CREDENTIALS"
)

var (
	errReconnect = errors.New("LINE 要求重连")
	errFullSync  = errors.New("LINE 要求跳过缺口并重连")
	errRefresh   = errors.New("LINE token 到达刷新时间")
)

// accountClient 复用 LINE 原生 HTTP 协议，账号运行任务不依赖 Matrix。
type accountClient interface {
	GetLastOpRevisionContext(context.Context) (int64, error)
	ListenSSE(context.Context, int64, func(string, string)) error
	RefreshAccessTokenContext(context.Context, string) (*line.TokenV3IssueResult, error)
	GetE2EEPublicKeyContext(context.Context, string, int, int) (*line.E2EEPublicKey, error)
	GetE2EEGroupSharedKeyContext(context.Context, string, int) (*line.E2EEGroupSharedKey, error)
}

type accountRuntime struct {
	ctx     context.Context
	stop    context.CancelFunc
	store   *Store
	push    *InboxPushClient
	client  func(string) accountClient
	mu      sync.Mutex
	closed  bool
	workers map[string]*accountWorker
	wg      sync.WaitGroup

	// 名称缓存按登录账号隔离，避免每条消息重复请求 LINE。
	namesMu      sync.Mutex
	contactNames map[string]map[string]string
	groupNames   map[string]map[string]string
}

type accountWorker struct {
	generation     string
	cancel         context.CancelFunc
	done           chan struct{}
	wakeDelivery   chan struct{}
	state          atomic.Value
	disconnectedAt atomic.Int64 // 记录连续 TRANSIENT_DISCONNECT 的起始时间
}

// StartAccounts 在 HTTP 服务启动前恢复账号，并为之后完成的新登录注册运行任务。
func (s *Server) StartAccounts() error {
	push, err := NewInboxPushClient(s.cfg.Inbox.PushURL)
	if err != nil {
		return err
	}
	accounts, err := s.store.allAccounts(s.ctx)
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(s.ctx)
	s.runtime = &accountRuntime{
		ctx: ctx, stop: stop, store: s.store, push: push,
		client:       func(token string) accountClient { return line.NewClient(token) },
		workers:      make(map[string]*accountWorker),
		contactNames: make(map[string]map[string]string),
		groupNames:   make(map[string]map[string]string),
	}
	for _, account := range accounts {
		s.runtime.start(account)
	}
	return nil
}

// StopAccounts 取消所有 SSE 和投递请求，在状态库关闭前等待任务退出。
func (s *Server) StopAccounts() {
	if s.runtime == nil {
		return
	}
	r := s.runtime
	r.mu.Lock()
	r.closed = true
	r.stop()
	r.mu.Unlock()
	r.wg.Wait()
}

func (r *accountRuntime) start(account Account) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.ctx.Err() != nil {
		return
	}
	previous := r.workers[account.LoginID]
	if previous != nil {
		if previous.generation == account.generation {
			return
		}
		previous.cancel()
	}
	ctx, cancel := context.WithCancel(r.ctx)
	worker := &accountWorker{generation: account.generation, cancel: cancel, done: make(chan struct{}), wakeDelivery: make(chan struct{}, 1)}
	worker.setState(stateConnecting)
	r.workers[account.LoginID] = worker
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(worker.done)
		if previous != nil {
			// 同一 LINE 账号只能有一个活动的操作流和投递任务。
			<-previous.done
		}
		if ctx.Err() != nil {
			return
		}
		deliveryDone := make(chan struct{})
		go func(account Account) {
			defer close(deliveryDone)
			crypto := &inboundCrypto{}
			defer crypto.close()
			r.deliverOperations(ctx, account, crypto, worker.wakeDelivery)
		}(account)
		r.receive(ctx, worker, account)
		<-deliveryDone
	}()
}

// stopAccount 停止指定代际的收信和投递，等任务退出后才允许读取注销凭据。
func (r *accountRuntime) stopAccount(account Account) {
	r.mu.Lock()
	worker := r.workers[account.LoginID]
	if worker == nil || worker.generation != account.generation {
		r.mu.Unlock()
		return
	}
	worker.cancel()
	r.mu.Unlock()
	<-worker.done
	r.mu.Lock()
	if r.workers[account.LoginID] == worker {
		delete(r.workers, account.LoginID)
	}
	r.mu.Unlock()
}

// setState 更新 worker 状态，并记录临时断线的持续时间起点。
func (w *accountWorker) setState(state string) {
	if state == stateDisconnected {
		if w.disconnectedAt.Load() == 0 {
			w.disconnectedAt.Store(time.Now().UnixMilli())
		}
	} else {
		w.disconnectedAt.Store(0)
	}
	w.state.Store(state)
}

// disconnectedSince 返回当前临时断线的起始时间。
func (w *accountWorker) disconnectedSince() time.Time {
	value := w.disconnectedAt.Load()
	if value <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(value).UTC()
}

func (r *accountRuntime) stateInfo(account Account) (string, time.Time) {
	if account.Metadata.SessionInvalidated || account.Metadata.SessionExpired {
		return stateBadCredentials, time.Time{}
	}
	r.mu.Lock()
	worker := r.workers[account.LoginID]
	r.mu.Unlock()
	if worker == nil || worker.generation != account.generation {
		return stateConnecting, time.Time{}
	}
	return worker.state.Load().(string), worker.disconnectedSince()
}

func (r *accountRuntime) state(account Account) string {
	state, _ := r.stateInfo(account)
	return state
}

func (r *accountRuntime) receive(ctx context.Context, worker *accountWorker, account Account) {
	if account.Metadata.SessionInvalidated || account.Metadata.SessionExpired {
		worker.setState(stateBadCredentials)
		return
	}
	var refreshNeeded bool
	backoff := time.Second
	for ctx.Err() == nil {
		refreshNeeded = refreshNeeded || (account.Metadata.RefreshAt > 0 && time.Now().UnixMilli() >= account.Metadata.RefreshAt)
		var err error
		switch {
		case account.Metadata.AccessToken == "" || (refreshNeeded && account.Metadata.RefreshToken == ""):
			err = r.invalidate(ctx, worker, &account, 0)
			if err == nil {
				return
			}
		case refreshNeeded:
			var result *line.TokenV3IssueResult
			// 使用新 client 刷新，避免响应完成前改变仍被其他请求使用的 token。
			result, err = r.client(account.Metadata.AccessToken).RefreshAccessTokenContext(ctx, account.Metadata.RefreshToken)
			if err == nil {
				account.Metadata.AccessToken = result.AccessToken
				if result.RefreshToken != "" {
					account.Metadata.RefreshToken = result.RefreshToken
				}
				account.Metadata.RefreshAt = tokenRefreshAt(result.DurationUntilRefreshSec)
				// 即使刚收到注销取消，也先保存已轮换的凭据，供注销请求使用。
				writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				err := r.persistCredentials(writeCtx, account)
				cancel()
				if err != nil {
					return
				}
				refreshNeeded = false
				continue
			}
			if line.IsLoggedOut(err) || line.IsUnauthorizedStatus(err) {
				code, _, _ := line.LogoutReason(err)
				_ = r.invalidate(ctx, worker, &account, code)
				return
			}
		default:
			started := time.Now()
			err = r.consume(ctx, worker, account, r.client(account.Metadata.AccessToken))
			if time.Since(started) > 30*time.Second {
				backoff = time.Second
			}
			switch {
			case errors.Is(err, errFullSync):
				worker.setState(stateDisconnected)
				continue
			case errors.Is(err, errReconnect):
				worker.setState(stateDisconnected)
			case line.IsLoggedOut(err):
				code, _, _ := line.LogoutReason(err)
				_ = r.invalidate(ctx, worker, &account, code)
				return
			case errors.Is(err, errRefresh), line.IsAuthError(err):
				refreshNeeded = true
			}
		}
		if ctx.Err() != nil || errors.Is(err, errSessionReplaced) {
			return
		}
		worker.setState(stateDisconnected)
		if !waitRetry(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// invalidateAccount 持久化账号失效状态，并同步当前 worker 的状态。
// 发送接口和 SSE 接收循环都复用此逻辑，避免认证失效只停留在单条请求上。
func (r *accountRuntime) invalidateAccount(ctx context.Context, account Account, code int) error {
	account.Metadata.SessionInvalidated = true
	account.Metadata.LogoutCode = code
	if err := r.persistCredentials(ctx, account); err != nil {
		return err
	}
	r.mu.Lock()
	worker := r.workers[account.LoginID]
	if worker != nil && worker.generation == account.generation {
		worker.setState(stateBadCredentials)
	}
	r.mu.Unlock()
	return nil
}

func (r *accountRuntime) invalidate(ctx context.Context, worker *accountWorker, account *Account, code int) error {
	if err := r.invalidateAccount(ctx, *account, code); err != nil {
		return err
	}
	worker.setState(stateBadCredentials)
	return nil
}

// persistCredentials 重试写入同一份已刷新的凭据，避免本地写入失败后用旧 refresh token 再试。
func (r *accountRuntime) persistCredentials(ctx context.Context, account Account) error {
	for {
		err := r.store.writeCredentials(ctx, account)
		if err == nil || errors.Is(err, errSessionReplaced) || !waitRetry(ctx, time.Second) {
			return err
		}
	}
}

func waitRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *accountRuntime) consume(ctx context.Context, worker *accountWorker, account Account, client accountClient) error {
	cursor, err := r.store.readCursor(ctx, account.LoginID)
	if errors.Is(err, sql.ErrNoRows) {
		cursor.revision = account.Metadata.OpRevision
		if cursor.revision <= 0 {
			cursor.revision, err = client.GetLastOpRevisionContext(ctx)
			if err != nil {
				return err
			}
		}
		if err := r.store.writeOperation(ctx, account, cursor.revision, ""); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	stream, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if account.Metadata.RefreshAt > 0 {
		refreshTimer := time.AfterFunc(time.Until(time.UnixMilli(account.Metadata.RefreshAt)), func() { cancel(errRefresh) })
		defer refreshTimer.Stop()
	}
	connectTimer := time.AfterFunc(35*time.Second, func() { cancel(context.DeadlineExceeded) })
	defer connectTimer.Stop()
	err = client.ListenSSE(stream, cursor.revision, func(event, data string) {
		if stream.Err() != nil {
			return
		}
		switch event {
		case line.SSEEventOpen:
			connectTimer.Stop()
			worker.setState(stateConnected)
		case "operation":
			revision, err := r.recordOperation(ctx, worker, account, cursor.revision, data)
			if err != nil {
				cancel(err)
				return
			}
			cursor.revision = revision
		case "talkException":
			cancel(line.NewSSETalkException(data))
		case "reconnect":
			cancel(errReconnect)
		case "fullSync":
			cancel(r.recordFullSync(ctx, account, client, data))
		}
	})
	if cause := context.Cause(stream); cause != nil {
		return cause
	}
	return err
}

func (r *accountRuntime) recordOperation(ctx context.Context, worker *accountWorker, account Account, previous int64, data string) (int64, error) {
	var operation line.Operation
	if err := json.Unmarshal([]byte(data), &operation); err != nil {
		return previous, err
	}
	revision, err := operation.Revision.Int64()
	if err != nil {
		return previous, err
	}
	if revision <= previous {
		return previous, nil
	}
	if !keepInboxOperation(operation) {
		data = ""
	}
	if err := r.store.writeOperation(ctx, account, revision, data); err != nil {
		return previous, err
	}
	// 先推进 revision，再异步刷新联系人备注，避免 LINE 查询阻塞消息接收。
	if contactID := contactIDFromUpdateOperation(account, operation); contactID != "" {
		go r.syncContactName(account, contactID)
	}
	notifyDelivery(worker)
	return revision, nil
}

// notifyDelivery 唤醒账号投递协程，由 SQLite 队列保存实际工作。
func notifyDelivery(worker *accountWorker) {
	select {
	case worker.wakeDelivery <- struct{}{}:
	default:
	}
}

func (r *accountRuntime) recordFullSync(ctx context.Context, account Account, client accountClient, data string) error {
	// LINE 要求 fullSync 时直接跳过缺失历史，继续接收当前 revision 之后的新事件。
	latest, err := client.GetLastOpRevisionContext(ctx)
	if err != nil {
		return err
	}
	if err := r.store.resetFullSync(ctx, account, latest); err != nil {
		return err
	}
	return errFullSync
}

func (r *accountRuntime) deliverOperations(ctx context.Context, account Account, crypto *inboundCrypto, wake <-chan struct{}) {
	for ctx.Err() == nil {
		revision, payload, err := r.store.nextPendingOperation(ctx, account)
		if errors.Is(err, sql.ErrNoRows) {
			// 重试到期的事件无需等待下一条 SSE 消息唤醒。
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
			case <-wake:
			case <-timer.C:
			}
			timer.Stop()
			continue
		}
		if err != nil {
			waitRetry(ctx, time.Second)
			continue
		}
		var operation line.Operation
		if json.Unmarshal([]byte(payload), &operation) != nil || !keepInboxOperation(operation) {
			// 缺少消息标识的损坏记录无法安全投递，清除后继续处理后续消息。
			log.Printf("LINE 待投递记录无效 revision=%d", revision)
		} else {
			message, err := r.convertOperation(ctx, account, crypto, operation)
			if err == nil {
				r.enrichInboxNames(account, &message)
				err = r.push.pushRuntimeEvent(ctx, message)
			}
			if errors.Is(err, errSessionReplaced) {
				return
			}
			if err != nil {
				// 延迟单条失败记录，让其他消息继续投递。
				if err := r.store.deferOperation(ctx, account, revision, time.Now().Add(time.Second)); err != nil {
					waitRetry(ctx, time.Second)
				}
				continue
			}
		}
		if err := r.store.acknowledgeOperation(ctx, account, revision); err != nil {
			waitRetry(ctx, time.Second)
		}
	}
}

// nameLookupClient 是 LINE 客户端的名称查询能力。运行时保留基础 accountClient 接口，避免影响连接测试替身。
type nameLookupClient interface {
	GetContactsV2([]string) (*line.ContactsResponse, error)
	GetChats([]string, bool, bool) (*line.GetChatsResponse, error)
}

// enrichInboxNames 在消息投递前补齐联系人和群名称。名称查询失败时保留消息本身，避免影响收信链路。
func (r *accountRuntime) enrichInboxNames(account Account, message *InboxMessage) {
	if message == nil {
		return
	}
	client, ok := r.client(account.Metadata.AccessToken).(nameLookupClient)
	if !ok {
		return
	}
	if message.IsGroup {
		message.GroupName = r.lookupGroupName(account, client, message.ChatID)
	} else {
		// 私聊的会话名称就是对方联系人名称，出站消息也需要按 ChatID 查询对方名称。
		message.ChatName = r.lookupContactName(account, client, message.ChatID)
	}
	contactID := strings.TrimSpace(message.SenderID)
	if contactID == "" || contactID == account.Metadata.Mid || contactID == account.LoginID {
		return
	}
	message.SenderName = r.lookupContactName(account, client, contactID)
}

const (
	// LINE 协议中，49 表示当前登录用户自己的联系人设置发生变更。
	lineOperationUpdateContact = 49
)

// syncContactName 重新查询联系人并同步最新显示名称。失败只记录日志。
func (r *accountRuntime) syncContactName(account Account, contactID string) {
	client, ok := r.client(account.Metadata.AccessToken).(nameLookupClient)
	if !ok {
		return
	}
	name := r.refreshContactName(account, client, contactID)
	if name == "" || r.push == nil {
		return
	}
	if err := r.push.pushContactName(r.ctx, account.LoginID, contactID, name); err != nil {
		log.Printf("LINE 联系人备注同步失败 login_id=%s contact_id=%s: %v", account.LoginID, contactID, err)
	}
}

// contactIDFromUpdateOperation 只接受当前用户修改联系人设置的事件，并排除自己的资料事件。
func contactIDFromUpdateOperation(account Account, operation line.Operation) string {
	if operation.Type != lineOperationUpdateContact {
		return ""
	}
	contactID := strings.TrimSpace(operation.Param1)
	if contactID == "" || contactID == account.LoginID || contactID == account.Metadata.Mid {
		return ""
	}
	return contactID
}

// refreshContactName 绕过缓存重新查询联系人，确保备注变更后使用最新名称。
func (r *accountRuntime) refreshContactName(account Account, client nameLookupClient, contactID string) string {
	response, err := client.GetContactsV2([]string{contactID})
	if err != nil {
		log.Printf("LINE 联系人名称查询失败 login_id=%s contact_id=%s: %v", account.LoginID, contactID, err)
		return ""
	}
	wrapper, found := response.Contacts[contactID]
	if !found {
		return ""
	}
	name := strings.TrimSpace(wrapper.Contact.EffectiveDisplayName())
	r.replaceContactName(account.LoginID, contactID, name)
	return name
}

func (r *accountRuntime) lookupContactName(account Account, client nameLookupClient, contactID string) string {
	contactID = strings.TrimSpace(contactID)
	if contactID == "" {
		return ""
	}
	if name := r.cachedContactName(account.LoginID, contactID); name != "" {
		return name
	}
	response, err := client.GetContactsV2([]string{contactID})
	if err != nil {
		log.Printf("LINE 联系人名称查询失败 login_id=%s contact_id=%s: %v", account.LoginID, contactID, err)
		return ""
	}
	wrapper, found := response.Contacts[contactID]
	if !found {
		return ""
	}
	name := strings.TrimSpace(wrapper.Contact.EffectiveDisplayName())
	r.cacheContactName(account.LoginID, contactID, name)
	return name
}

func (r *accountRuntime) lookupGroupName(account Account, client nameLookupClient, chatID string) string {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return ""
	}
	if name := r.cachedGroupName(account.LoginID, chatID); name != "" {
		return name
	}
	response, err := client.GetChats([]string{chatID}, false, false)
	if err != nil {
		log.Printf("LINE 群名称查询失败 login_id=%s chat_id=%s: %v", account.LoginID, chatID, err)
		return ""
	}
	if len(response.Chats) == 0 {
		return ""
	}
	name := strings.TrimSpace(response.Chats[0].ChatName)
	r.cacheGroupName(account.LoginID, chatID, name)
	return name
}

func (r *accountRuntime) cachedContactName(loginID, contactID string) string {
	r.namesMu.Lock()
	defer r.namesMu.Unlock()
	return r.contactNames[loginID][contactID]
}

func (r *accountRuntime) cacheContactName(loginID, contactID, name string) {
	if strings.TrimSpace(name) == "" {
		return
	}
	r.replaceContactName(loginID, contactID, name)
}

// replaceContactName 更新或清除单个联系人的内存名称缓存。
func (r *accountRuntime) replaceContactName(loginID, contactID, name string) {
	r.namesMu.Lock()
	defer r.namesMu.Unlock()
	if r.contactNames[loginID] == nil {
		r.contactNames[loginID] = make(map[string]string)
	}
	if strings.TrimSpace(name) == "" {
		delete(r.contactNames[loginID], contactID)
		return
	}
	r.contactNames[loginID][contactID] = name
}

func (r *accountRuntime) cachedGroupName(loginID, chatID string) string {
	r.namesMu.Lock()
	defer r.namesMu.Unlock()
	return r.groupNames[loginID][chatID]
}

func (r *accountRuntime) cacheGroupName(loginID, chatID, name string) {
	if strings.TrimSpace(name) == "" {
		return
	}
	r.namesMu.Lock()
	defer r.namesMu.Unlock()
	if r.groupNames[loginID] == nil {
		r.groupNames[loginID] = make(map[string]string)
	}
	r.groupNames[loginID][chatID] = name
}

// convertOperation 在投递前完成 E2EE 解密和媒体重下材料提取。
func (r *accountRuntime) convertOperation(ctx context.Context, account Account, crypto *inboundCrypto, operation line.Operation) (InboxMessage, error) {
	m := *operation.Message
	if m.ContentMetadata["ORGCONTP"] == "CALL" || m.ContentMetadata["ORGCONTP"] == "POSTNOTIFICATION" {
		return basicInboxMessage(account.LoginID, operation), nil
	}
	body := strings.TrimSpace(m.Text)
	if len(m.Chunks) > 0 {
		// 使用已持久化的最新 token 查询密钥，兼容账号运行期间刷新凭据。
		current, err := r.store.GetAccount(ctx, account.OwnerID, account.LoginID)
		if err != nil {
			return InboxMessage{}, err
		}
		if current.generation != account.generation {
			return InboxMessage{}, errSessionReplaced
		}
		body, err = crypto.decrypt(ctx, current, r.client(current.Metadata.AccessToken), operation)
		if errors.Is(err, errInvalidEncryptedMessage) {
			return unavailableInboxMessage(account.LoginID, operation, "[LINE 加密消息无法解读]"), nil
		}
		if err != nil {
			return InboxMessage{}, err
		}
		body = strings.TrimSpace(body)
	}
	if m.ContentType == 1 || m.ContentType == 3 {
		kind := MessageKindImage
		if m.ContentType == 3 {
			kind = MessageKindAudio
		}
		media, err := inboxMedia(kind, &m, body)
		if err != nil {
			return unavailableInboxMessage(account.LoginID, operation, "[LINE 媒体资料无效]"), nil
		}
		message := basicInboxMessage(account.LoginID, operation)
		// 媒体信息只通过 Media 字段传递；LINE 图片和音频没有用户说明，
		// 正文置空，避免把占位文案或解密载荷写进 body。
		message.Media, message.MsgKind, message.Body = media, kind, ""
		return message, nil
	}
	m.Text = body
	operation.Message = &m
	return basicInboxMessage(account.LoginID, operation), nil
}

// unavailableInboxMessage 保留消息位置，避免把密文或媒体密钥载荷写进正文。
func unavailableInboxMessage(loginID string, operation line.Operation, body string) InboxMessage {
	message := basicInboxMessage(loginID, operation)
	message.MsgKind, message.Body = MessageKindUnknown, body
	return message
}

func tokenRefreshAt(raw string) int64 {
	seconds, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || seconds <= 0 || seconds > (1<<63-1)/int64(time.Second) {
		return 0
	}
	// 提前五分钟刷新，避免操作流刚恢复就撞上过期 token。
	if seconds > 300 {
		seconds -= 300
	}
	return time.Now().Add(time.Duration(seconds) * time.Second).UnixMilli()
}
