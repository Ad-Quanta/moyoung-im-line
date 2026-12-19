package standalone

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/beeper/line/pkg/line"
)

type fakeSendClient struct {
	outboundKeyClient
	sent     *line.Message
	sequence int64
	peer     *line.E2EEPublicKey
	keyErr   error
	sendErr  error
}

func (f *fakeSendClient) NegotiateE2EEPublicKeyContext(context.Context, string) (*line.E2EEPublicKey, error) {
	return f.peer, f.keyErr
}

func (f *fakeSendClient) UploadOBSPlainContext(context.Context, []byte, string, string) error {
	return nil
}
func (f *fakeSendClient) UploadOBSWithSIDContext(context.Context, []byte, string) (string, error) {
	return "oid-test", nil
}
func (f *fakeSendClient) UploadOBSWithOID([]byte, string) error { return nil }
func (f *fakeSendClient) DownloadOBSWithSIDOptions(context.Context, string, string, string, line.OBSDownloadOptions) ([]byte, error) {
	return nil, context.Canceled
}
func (f *fakeSendClient) DownloadOBSPublicResourceWithLimit(context.Context, string, int64) ([]byte, error) {
	return nil, context.Canceled
}

func (f *fakeSendClient) SendMessageContext(_ context.Context, reqSeq int64, msg *line.Message) (*line.Message, error) {
	if f.sendErr != nil {
		return nil, f.sendErr
	}
	if reqSeq <= 0 || reqSeq >= 1_000_000_000 || msg.Text != "hello" || msg.To != "u-peer" || msg.ToType != 0 || msg.ContentType != 0 {
		return nil, context.Canceled
	}
	created, err := msg.CreatedTime.Int64()
	if err != nil || created <= 0 {
		return nil, context.Canceled
	}
	f.sent = msg
	f.sequence = reqSeq
	return &line.Message{ID: "sent-1", CreatedTime: json.Number(strconv.FormatInt(time.Now().UnixMilli(), 10))}, nil
}

// 验证只有账号所属绑定可以发送文本，其他类型不会伪装成功。
func TestInboxTextSendOwnershipAndScope(t *testing.T) {
	ctx := t.Context()
	store, err := openTestStore(t, ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	account := Account{LoginID: "u-self", OwnerID: "binding", Metadata: AccountMetadata{AccessToken: "token", NoE2EE: true}}
	if err := store.SaveAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	server := NewServer(ctx, Config{}, store)
	client := &fakeSendClient{}
	server.sendClient = func(string) sendClient { return client }
	handler := server.Handler()

	request := func(owner, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/_matrix/provision/v3/inbox/send/u-self?user_id="+owner, strings.NewReader(body))
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		return resp
	}
	if resp := request("other", `{"chat_id":"u-peer","type":"text","body":"hello"}`); resp.Code != http.StatusForbidden {
		t.Fatalf("cross owner status = %d", resp.Code)
	}
	if resp := request("binding", `{"chat_id":"u-peer","type":"image","data_base64":"YQ=="}`); resp.Code != http.StatusBadRequest {
		t.Fatalf("media status = %d", resp.Code)
	}
	resp := request("binding", `{"chat_id":"u-peer","type":"text","body":"hello"}`)
	if resp.Code != http.StatusOK || client.sent == nil {
		t.Fatalf("send status = %d, body = %s", resp.Code, resp.Body.String())
	}
	var out inboxSendResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil || !out.OK || out.MessageID != "sent-1" || out.SenderID != "u-self" || out.Timestamp == "" {
		t.Fatalf("send response = %s, err = %v", resp.Body.String(), err)
	}
	stored := ""
	if err := store.db.QueryRowContext(ctx, `SELECT message_id FROM line_send_attempts WHERE login_id = $1 AND request_sequence = $2 AND status = 'sent'`, account.LoginID, client.sequence).Scan(&stored); err != nil || stored != out.MessageID {
		t.Fatalf("stored result = %q, err = %v", stored, err)
	}
}

// 验证发送阶段收到认证错误后，会持久化账号失效状态，供 whoami 和 router 轮询读取。
func TestSendInboxUnauthorizedInvalidatesAccount(t *testing.T) {
	ctx := t.Context()
	store, err := openTestStore(t, ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	account := Account{LoginID: "u-self", OwnerID: "binding", Metadata: AccountMetadata{AccessToken: "token", NoE2EE: true}}
	if err := store.SaveAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	server := NewServer(ctx, Config{}, store)
	server.sendClient = func(string) sendClient {
		return &fakeSendClient{sendErr: errors.New("server returned error 401")}
	}
	req := httptest.NewRequest(http.MethodPost, "/_matrix/provision/v3/inbox/send/u-self?user_id=binding", strings.NewReader(`{"chat_id":"u-peer","type":"text","body":"hello"}`))
	resp := httptest.NewRecorder()
	server.Handler().ServeHTTP(resp, req)
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("unauthorized send status = %d, body = %s", resp.Code, resp.Body.String())
	}
	updated, err := store.GetAccount(ctx, account.OwnerID, account.LoginID)
	if err != nil {
		t.Fatal(err)
	}
	if !updated.Metadata.SessionInvalidated {
		t.Fatalf("account was not invalidated, metadata = %+v", updated.Metadata)
	}
}

// 验证 420 属于发送失败，不会把账号误判为认证失效。
func TestSendInboxRateLimitDoesNotInvalidateAccount(t *testing.T) {
	ctx := t.Context()
	store, err := openTestStore(t, ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	account := Account{LoginID: "u-self", OwnerID: "binding", Metadata: AccountMetadata{AccessToken: "token", NoE2EE: true}}
	if err := store.SaveAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	server := NewServer(ctx, Config{}, store)
	server.sendClient = func(string) sendClient {
		return &fakeSendClient{sendErr: errors.New("server returned error 420")}
	}
	req := httptest.NewRequest(http.MethodPost, "/_matrix/provision/v3/inbox/send/u-self?user_id=binding", strings.NewReader(`{"chat_id":"u-peer","type":"text","body":"hello"}`))
	resp := httptest.NewRecorder()
	server.Handler().ServeHTTP(resp, req)
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("rate limit send status = %d, body = %s", resp.Code, resp.Body.String())
	}
	updated, err := store.GetAccount(ctx, account.OwnerID, account.LoginID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Metadata.SessionInvalidated {
		t.Fatalf("rate limit incorrectly invalidated account, metadata = %+v", updated.Metadata)
	}
}

// 验证账号解绑重建并复用序号时，旧会话的请求不能结算新记录。
func TestSendAttemptSessionGeneration(t *testing.T) {
	ctx := t.Context()
	store, err := openTestStore(t, ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	base := Account{LoginID: "u-self", OwnerID: "binding", Metadata: AccountMetadata{AccessToken: "token", NoE2EE: true}}
	if err := store.SaveAccount(ctx, base); err != nil {
		t.Fatal(err)
	}
	oldAccount, err := store.GetAccount(ctx, base.OwnerID, base.LoginID)
	if err != nil {
		t.Fatal(err)
	}
	sequence, err := store.beginSend(ctx, oldAccount)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteAccount(ctx, base.OwnerID, base.LoginID); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveAccount(ctx, base); err != nil {
		t.Fatal(err)
	}
	newAccount, err := store.GetAccount(ctx, base.OwnerID, base.LoginID)
	if err != nil {
		t.Fatal(err)
	}
	newSequence, err := store.beginSend(ctx, newAccount)
	if err != nil || newSequence != sequence {
		t.Fatalf("重建后序号 = %d, 原序号 = %d, err = %v", newSequence, sequence, err)
	}
	if err := store.finishSend(ctx, oldAccount, sequence, "sent", inboxSendResponse{MessageID: "old"}); err != errSessionReplaced {
		t.Fatalf("旧会话结算结果 = %v", err)
	}
	if err := store.finishSend(ctx, newAccount, newSequence, "sent", inboxSendResponse{MessageID: "new"}); err != nil {
		t.Fatal(err)
	}
}

// 验证明文仅用于明确关闭 Letter Sealing 的对端，协商失败或缺私钥必须中止发送。
func TestOutboundTextEncryptionFallback(t *testing.T) {
	account := Account{LoginID: "u-self"}
	negotiationError := errors.New("协商失败")
	for _, tc := range []struct {
		name      string
		client    fakeSendClient
		wantError bool
	}{
		{name: "明确关闭", client: fakeSendClient{keyErr: line.ErrE2EEPublicKeyDisabled}},
		{name: "协商失败", client: fakeSendClient{keyErr: negotiationError}, wantError: true},
		{name: "缺少私钥", client: fakeSendClient{peer: &line.E2EEPublicKey{KeyID: "1", PublicKey: "test"}}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := newOutboundText(account.LoginID, "u-peer", "hello")
			err := encryptOutboundText(t.Context(), account, &tc.client, msg)
			if (err != nil) != tc.wantError || msg.Text != "hello" || len(msg.Chunks) != 0 {
				t.Fatalf("加密准备结果不符 err=%v chunks=%d", err, len(msg.Chunks))
			}
		})
	}
}
