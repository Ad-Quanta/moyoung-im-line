package standalone

import "time"

// MessageKind 表示 LINE 收件箱支持的消息类型。
type MessageKind string

const (
	MessageKindText    MessageKind = "text"
	MessageKindImage   MessageKind = "image"
	MessageKindAudio   MessageKind = "audio"
	MessageKindCall    MessageKind = "call"
	MessageKindUnknown MessageKind = "unknown"
)

// InboxMedia 保存媒体重下所需的 LINE 原始材料，密钥字段使用标准 Base64。
type InboxMedia struct {
	MimeType    string `json:"mime_type,omitempty"`
	Size        int64  `json:"size,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	DurationMS  int    `json:"duration_ms,omitempty"`
	Filename    string `json:"filename,omitempty"`
	MediaType   string `json:"media_type,omitempty"`
	OID         string `json:"oid,omitempty"`
	SID         string `json:"sid,omitempty"`
	PublicPath  string `json:"public_path,omitempty"`
	OBSPop      string `json:"obs_pop,omitempty"`
	TID         string `json:"tid,omitempty"`
	MessageID   string `json:"message_id,omitempty"`
	KeyMaterial string `json:"key_material,omitempty"`
	EncKM       string `json:"enc_km,omitempty"`
}

// InboxMessage 是 LINE 到 router 的独立消息模型。
type InboxMessage struct {
	LoginID    string      `json:"login_id"`
	ChatID     string      `json:"chat_id"`
	ExternalID string      `json:"external_id"`
	Direction  string      `json:"direction"`
	SenderID   string      `json:"sender_id"`
	MsgKind    MessageKind `json:"msg_kind"`
	Body       string      `json:"body"`
	SentAt     time.Time   `json:"sent_at"`
	IsGroup    bool        `json:"is_group"`
	GroupName  string      `json:"group_name,omitempty"`
	ChatName   string      `json:"chat_name,omitempty"`
	SenderName string      `json:"sender_name,omitempty"`
	Media      *InboxMedia `json:"media,omitempty"`
}
