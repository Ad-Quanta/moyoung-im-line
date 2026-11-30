package standalone

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/beeper/line/pkg/line"
)

// keepInboxOperation 只保留收件箱范围内、可以按消息 ID 幂等去重的操作。
func keepInboxOperation(op line.Operation) bool {
	m := op.Message
	if m == nil || (op.Type != 25 && op.Type != 26 && op.Type != 43) {
		return false
	}
	if strings.TrimSpace(m.ID) == "" || inboxChatID(op) == "" {
		return false
	}
	switch m.ContentMetadata["ORGCONTP"] {
	case "CALL", "POSTNOTIFICATION":
		return true
	}
	return m.ContentType != 6 && m.ContentType != 8 && m.ContentType != 18
}

func inboxChatID(op line.Operation) string {
	m := op.Message
	if op.Type == 25 || op.Type == 43 || m.ToType == 1 || m.ToType == 2 {
		return strings.TrimSpace(m.To)
	}
	return strings.TrimSpace(m.From)
}

// basicInboxMessage 转换无需解密及下载材料的消息，投递重试使用同一个 LINE message ID。
func basicInboxMessage(loginID string, op line.Operation) InboxMessage {
	m := op.Message
	chatID := inboxChatID(op)
	fromMe := op.Type == 25 || op.Type == 43
	msg := InboxMessage{LoginID: loginID, ChatID: chatID, ExternalID: m.ID, Direction: "in",
		SenderID: m.From, IsGroup: m.ToType == 1 || m.ToType == 2,
		// 名称由运行时通过 LINE 原生接口查询后补齐，这里保留消息基础字段转换.
		MsgKind: MessageKindUnknown, Body: strings.TrimSpace(m.Text)}
	if fromMe {
		msg.Direction = "out"
	}
	if msg.SenderID == "" {
		msg.SenderID = loginID
	}
	created, _ := m.CreatedTime.Int64()
	if created <= 0 {
		created, _ = op.CreatedTime.Int64()
	}
	if created <= 0 {
		created = time.Now().UnixMilli()
	}
	msg.SentAt = time.UnixMilli(created).UTC()
	switch {
	case m.ContentMetadata["ORGCONTP"] == "CALL":
		msg.MsgKind, msg.Body = MessageKindCall, inboxCallBody(m, fromMe)
	case m.ContentType == 16 || m.ContentMetadata["ORGCONTP"] == "POSTNOTIFICATION":
		msg.Body = "You received a LINE note."
		if preview := m.ContentMetadata["text"]; preview != "" {
			msg.Body += "\n\nPreview:\n" + preview
		}
	case m.ContentType == 0 || m.ContentType == 4 || m.ContentType == 13 || m.ContentType == 22:
		var wrapper struct {
			Text string `json:"text"`
		}
		if strings.HasPrefix(msg.Body, "{") && json.Unmarshal([]byte(msg.Body), &wrapper) == nil && wrapper.Text != "" {
			msg.Body = wrapper.Text
		}
		if msg.Body != "" {
			msg.MsgKind = MessageKindText
		}
	}
	if msg.Body == "" {
		msg.Body = fmt.Sprintf("[Unsupported LINE content type %d]", m.ContentType)
	}
	return msg
}

func inboxCallBody(m *line.Message, fromMe bool) string {
	kind := "Voice"
	if m.ContentMetadata["TYPE"] == "V" {
		kind = "Video"
	}
	ms, _ := strconv.Atoi(m.ContentMetadata["DURATION"])
	if seconds := ms / 1000; seconds >= 60 {
		return fmt.Sprintf("%s call (%dm%02ds)", kind, seconds/60, seconds%60)
	} else if seconds > 0 {
		return fmt.Sprintf("%s call (%ds)", kind, seconds)
	}
	if fromMe {
		return "Unanswered " + strings.ToLower(kind) + " call"
	}
	return "Missed " + strings.ToLower(kind) + " call"
}
