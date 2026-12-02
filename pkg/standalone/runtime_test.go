package standalone

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/beeper/line/pkg/line"
)

const testMessageOp = `{"revision":11,"type":26,"message":{"id":"msg-1","from":"u-peer","to":"u-self","text":"hello","createdTime":1700000000000}}`

// 验证事件和游标可跨重启恢复，并阻止旧会话修改新登录的事件进度。
func TestOperationCursorAndPendingOperationPersistence(t *testing.T) {
	ctx := t.Context()
	dsn, schema := testStoreSchema(t)
	store, err := openStore(ctx, dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	account := Account{LoginID: "u-self", OwnerID: "owner-1", Metadata: AccountMetadata{AccessToken: "token"}}
	if err := store.saveLogin(ctx, &account); err != nil {
		t.Fatal(err)
	}
	if err := store.writeOperation(ctx, account, 11, testMessageOp); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openStore(ctx, dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	revision, payload, err := store.nextPendingOperation(ctx, account)
	if err != nil || revision != 11 || payload != testMessageOp {
		t.Fatalf("pending operation = %d %q %v", revision, payload, err)
	}
	replacement := account
	replacement.Metadata.AccessToken = "new-token"
	if err := store.saveLogin(ctx, &replacement); err != nil {
		t.Fatal(err)
	}
	if err := store.writeCredentials(ctx, account); !errors.Is(err, errSessionReplaced) {
		t.Fatalf("stale credential update = %v", err)
	}
	if err := store.writeOperation(ctx, account, 12, testMessageOp); !errors.Is(err, errSessionReplaced) {
		t.Fatalf("stale operation update = %v", err)
	}
	if err := store.acknowledgeOperation(ctx, account, 11); err != nil {
		t.Fatal(err)
	}
	if got, _, err := store.nextPendingOperation(ctx, replacement); err != nil || got != 11 {
		t.Fatalf("stale worker removed operation = %d %v", got, err)
	}
	if err := store.acknowledgeOperation(ctx, replacement, 11); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.nextPendingOperation(ctx, replacement); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("after acknowledge error = %v", err)
	}
}

type fakeAccountClient struct {
	last    int64
	token   string
	listen  func(context.Context, int64, func(string, string)) error
	refresh func(context.Context, string) (*line.TokenV3IssueResult, error)
}

func (f fakeAccountClient) GetLastOpRevisionContext(context.Context) (int64, error) {
	if f.last > 0 {
		return f.last, nil
	}
	return 10, nil
}
func (f fakeAccountClient) ListenSSE(ctx context.Context, rev int64, cb func(string, string)) error {
	return f.listen(ctx, rev, cb)
}
func (f fakeAccountClient) RefreshAccessTokenContext(ctx context.Context, token string) (*line.TokenV3IssueResult, error) {
	return f.refresh(ctx, token)
}
func (f fakeAccountClient) GetE2EEPublicKeyContext(context.Context, string, int, int) (*line.E2EEPublicKey, error) {
	return nil, errors.New("unused")
}
func (f fakeAccountClient) GetE2EEGroupSharedKeyContext(context.Context, string, int) (*line.E2EEGroupSharedKey, error) {
	return nil, errors.New("unused")
}

// 模拟 LINE 过期、刷新、断线续传和强制全量同步，验证运行任务的真实持久化行为。
func TestRuntimeRefreshAndResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	store, err := openTestStore(t, ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	account := Account{LoginID: "u-self", OwnerID: "owner", Metadata: AccountMetadata{AccessToken: "expired", RefreshToken: "refresh"}}
	if err := store.saveLogin(ctx, &account); err != nil {
		t.Fatal(err)
	}
	if err := store.writeOperation(ctx, account, 10, ""); err != nil {
		t.Fatal(err)
	}
	var revisions []int64
	worker := &accountWorker{}
	worker.state.Store(stateConnecting)
	r := &accountRuntime{store: store, client: func(token string) accountClient {
		return fakeAccountClient{
			token: token,
			last:  70,
			refresh: func(_ context.Context, refreshToken string) (*line.TokenV3IssueResult, error) {
				if refreshToken != "refresh" {
					return nil, errors.New("unexpected refresh token")
				}
				return &line.TokenV3IssueResult{AccessToken: "fresh", RefreshToken: "rotated"}, nil
			},
			listen: func(_ context.Context, revision int64, emit func(string, string)) error {
				revisions = append(revisions, revision)
				if token == "expired" {
					emit("talkException", `{"code":119}`)
					return nil
				}
				emit(line.SSEEventOpen, "")
				if revision == 10 {
					emit("operation", testMessageOp)
					emit("reconnect", "")
				} else if revision == 11 {
					emit("fullSync", `{"nextRevision":70}`)
				} else {
					emit("talkException", `{"code":7}`)
				}
				return nil
			},
		}
	}}
	r.receive(ctx, worker, account)
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	if len(revisions) != 4 || revisions[0] != 10 || revisions[1] != 10 || revisions[2] != 11 || revisions[3] != 70 {
		t.Fatalf("stream cursor sequence = %v", revisions)
	}
	current, err := store.GetAccount(ctx, account.OwnerID, account.LoginID)
	if err != nil || current.Metadata.AccessToken != "fresh" || current.Metadata.RefreshToken != "rotated" {
		t.Fatalf("rotated credentials not persisted: %v", err)
	}
	cursor, err := store.readCursor(ctx, account.LoginID)
	if err != nil || cursor.needsSync || cursor.revision != 70 || worker.state.Load() != stateBadCredentials {
		t.Fatalf("cursor = %+v, state = %v, err = %v", cursor, worker.state.Load(), err)
	}
}

// Router 未绑定时保留原消息，之后的消息可先投递，重试无需 SSE 唤醒。
func TestRuntimeDeliveryWaitsForBinding(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store, err := openTestStore(t, ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	account := Account{LoginID: "u-self", OwnerID: "owner"}
	if err := store.saveLogin(ctx, &account); err != nil {
		t.Fatal(err)
	}
	if err := store.writeOperation(ctx, account, 11, testMessageOp); err != nil {
		t.Fatal(err)
	}
	const invalidMedia = `{"revision":12,"type":26,"message":{"id":"msg-2","from":"u-peer","to":"u-self","contentType":1,"contentMetadata":{"ENC_KM":"!invalid!"},"createdTime":1700000001000}}`
	if err := store.writeOperation(ctx, account, 12, invalidMedia); err != nil {
		t.Fatal(err)
	}
	received := make(chan InboxMessage, 4)
	var requests atomic.Int32
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		count := requests.Add(1)
		var msg InboxMessage
		if err := json.NewDecoder(req.Body).Decode(&msg); err != nil || req.URL.Path != "/internal/line/events" || req.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if count == 1 {
			_, _ = w.Write([]byte(`{"ok":true,"ignored":true,"reason":"unknown_login"}`))
		} else {
			_, _ = w.Write([]byte(`{"ok":true,"inserted":true}`))
		}
		received <- msg
	}))
	defer router.Close()
	push, err := NewInboxPushClient(router.URL+"/internal/line", "secret")
	if err != nil {
		t.Fatal(err)
	}
	r := &accountRuntime{store: store, push: push}
	done := make(chan struct{})
	go func() { defer close(done); r.deliverOperations(ctx, account, &inboundCrypto{}, nil) }()
	defer func() { cancel(); <-done }()
	for _, want := range []struct {
		id   string
		kind MessageKind
		body string
	}{
		{"msg-1", MessageKindText, "hello"},
		{"msg-2", MessageKindUnknown, "[LINE 媒体资料无效]"},
		{"msg-1", MessageKindText, "hello"},
	} {
		select {
		case msg := <-received:
			if msg.ExternalID != want.id || msg.ChatID != "u-peer" || msg.MsgKind != want.kind || msg.Body != want.body || msg.Media != nil {
				t.Fatalf("pushed message = %+v, want %+v", msg, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	for {
		var pending int
		err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM line_pending_operations WHERE login_id = $1`, account.LoginID).Scan(&pending)
		if err == nil && pending == 0 {
			return
		}
		if err != nil || !waitRetry(ctx, 20*time.Millisecond) {
			t.Fatalf("pending messages not acknowledged: count=%d, err=%v", pending, err)
		}
	}
}

// 验证图片和音频只写入媒体字段，正文不携带占位文案或媒体载荷。
func TestConvertOperationMediaKeepsBodyEmpty(t *testing.T) {
	r := &accountRuntime{}
	account := Account{LoginID: "u-self"}
	for _, tt := range []struct {
		name        string
		contentType int
		metadata    map[string]string
		kind        MessageKind
		mimeType    string
		filename    string
	}{
		{"图片", 1, map[string]string{"MEDIA_CONTENT_INFO": `{"category":"original","extension":"png","width":10,"height":20}`}, MessageKindImage, "image/png", "image.png"},
		{"音频", 3, map[string]string{"DURATION": "1000"}, MessageKindAudio, "audio/mp4", "audio.m4a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			message := &line.Message{
				ID: "msg-media", From: "u-peer", To: "u-self", ContentType: tt.contentType,
				ContentMetadata: tt.metadata, CreatedTime: json.Number("1700000000000"),
			}
			got, err := r.convertOperation(context.Background(), account, nil,
				line.Operation{Type: 26, Message: message})
			if err != nil {
				t.Fatal(err)
			}
			if got.MsgKind != tt.kind || got.Body != "" || got.Media == nil {
				t.Fatalf("媒体消息 = %+v", got)
			}
			if got.Media.MimeType != tt.mimeType || got.Media.Filename != tt.filename {
				t.Fatalf("媒体元数据 = %+v", got.Media)
			}
		})
	}
}

type contactLookupClient struct {
	fakeAccountClient
	contacts *line.ContactsResponse
	calls    atomic.Int32
}

func (c *contactLookupClient) GetContactsV2([]string) (*line.ContactsResponse, error) {
	c.calls.Add(1)
	return c.contacts, nil
}

func (c *contactLookupClient) GetChats([]string, bool, bool) (*line.GetChatsResponse, error) {
	return &line.GetChatsResponse{}, nil
}

// 验证本机联系人备注变更会刷新缓存并推送给 Router，其他 operation 不会触发更新。
func TestContactNameUpdateOperation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lookup := &contactLookupClient{contacts: &line.ContactsResponse{Contacts: map[string]line.ContactWrapper{
		"u-peer": {Contact: line.Contact{DisplayName: "原始名称", DisplayNameOverridden: "新备注"}},
	}}}
	var got atomic.Value
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || req.URL.Path != "/internal/line/contacts" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		got.Store(body)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer router.Close()
	push, err := NewInboxPushClient(router.URL+"/internal/line", "secret")
	if err != nil {
		t.Fatal(err)
	}
	account := Account{LoginID: "u-self", Metadata: AccountMetadata{Mid: "u-self", AccessToken: "token"}}
	r := &accountRuntime{ctx: ctx, push: push, client: func(string) accountClient { return lookup },
		contactNames: map[string]map[string]string{"u-self": {"u-peer": "旧备注"}}}
	r.syncContactName(account, "u-peer")
	body, _ := got.Load().(map[string]string)
	if body["login_id"] != "u-self" || body["contact_id"] != "u-peer" || body["display_name"] != "新备注" || lookup.calls.Load() != 1 {
		t.Fatalf("contact update = %+v, calls = %d", body, lookup.calls.Load())
	}
	if r.cachedContactName("u-self", "u-peer") != "新备注" {
		t.Fatal("contact cache was not refreshed")
	}
	for _, operation := range []line.Operation{
		{Type: 2, Param1: "u-peer"},
		{Type: 49, Param1: "u-self"},
		{Type: 49, Param1: ""},
	} {
		if contactIDFromUpdateOperation(account, operation) != "" {
			t.Fatalf("unexpected contact operation %+v", operation)
		}
	}
	if contactIDFromUpdateOperation(account, line.Operation{Type: 49, Param1: "u-peer"}) != "u-peer" {
		t.Fatal("contact update operation was not recognized")
	}
}
