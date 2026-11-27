package standalone

import (
	"encoding/json"
	"testing"
	"time"
)

// 验证 router 可以用现有的收件箱字段和时间格式读取消息。
func TestInboxMessageJSONContract(t *testing.T) {
	message := InboxMessage{
		LoginID:    "login-1",
		ChatID:     "chat-1",
		ExternalID: "event-1",
		MsgKind:    MessageKindImage,
		SentAt:     time.Date(2026, 11, 26, 1, 2, 3, 0, time.UTC),
		Media:      &InboxMedia{MimeType: "image/jpeg", MessageID: "event-1"},
	}
	data, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		LoginID    string `json:"login_id"`
		ExternalID string `json:"external_id"`
		MsgKind    string `json:"msg_kind"`
		SentAt     string `json:"sent_at"`
		Media      *struct {
			MimeType  string `json:"mime_type"`
			MessageID string `json:"message_id"`
		} `json:"media"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.LoginID != "login-1" || decoded.ExternalID != "event-1" || decoded.MsgKind != "image" || decoded.SentAt != "2026-11-26T01:02:03Z" || decoded.Media == nil || decoded.Media.MimeType != "image/jpeg" || decoded.Media.MessageID != "event-1" {
		t.Fatalf("消息 JSON 与 router 契约不匹配: %s", data)
	}
}
