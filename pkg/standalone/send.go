package standalone

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/beeper/line/pkg/line"
)

type inboxSendRequest struct {
	ChatID     string `json:"chat_id"`
	Type       string `json:"type"`
	Body       string `json:"body,omitempty"`
	MimeType   string `json:"mime_type,omitempty"`
	Filename   string `json:"filename,omitempty"`
	DataBase64 string `json:"data_base64,omitempty"`
	DurationMS int    `json:"duration_ms,omitempty"`
}

type inboxSendResponse struct {
	OK          bool   `json:"ok"`
	MessageID   string `json:"message_id,omitempty"`
	SenderID    string `json:"sender_id,omitempty"`
	Timestamp   string `json:"timestamp,omitempty"`
	Error       string `json:"error,omitempty"`
	OID         string `json:"oid,omitempty"`
	SID         string `json:"sid,omitempty"`
	KeyMaterial string `json:"key_material,omitempty"`
	EncKM       string `json:"enc_km,omitempty"`
	FileLength  int    `json:"file_length,omitempty"`
	MimeType    string `json:"mime_type,omitempty"`
	MediaType   string `json:"media_type,omitempty"`
}

type sendClient interface {
	SendMessageContext(context.Context, int64, *line.Message) (*line.Message, error)
	UploadOBSPlainContext(context.Context, []byte, string, string) error
	UploadOBSWithSIDContext(context.Context, []byte, string) (string, error)
	UploadOBSWithOID([]byte, string) error
	DownloadOBSWithSIDOptions(context.Context, string, string, string, line.OBSDownloadOptions) ([]byte, error)
	DownloadOBSPublicResourceWithLimit(context.Context, string, int64) ([]byte, error)
	outboundKeyClient
}

// invalidateSendAccount 处理发送阶段确认的认证失效，并持久化 BAD_CREDENTIALS。
// 使用独立超时，避免原请求被取消后状态写入也被一并取消。
func (s *Server) invalidateSendAccount(account Account, err error) error {
	if !line.IsAuthError(err) {
		return nil
	}
	code, _, _ := line.LogoutReason(err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s.runtime != nil {
		return s.runtime.invalidateAccount(ctx, account, code)
	}
	account.Metadata.SessionInvalidated = true
	account.Metadata.LogoutCode = code
	return s.store.writeCredentials(ctx, account)
}

// sendInbox 校验绑定归属，发送文本、图片或语音并结算发送记录。
func (s *Server) sendInbox(w http.ResponseWriter, r *http.Request) {
	loginID := strings.TrimSpace(r.PathValue("loginID"))
	owner := strings.TrimSpace(r.URL.Query().Get("user_id"))
	account, err := s.store.GetAccount(r.Context(), owner, loginID)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusForbidden, inboxSendResponse{Error: "LINE 账号不属于当前绑定"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, inboxSendResponse{Error: "读取 LINE 账号失败"})
		return
	}
	var req inboxSendRequest
	r.Body = http.MaxBytesReader(w, r.Body, int64(base64MediaLimit))
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&req); err != nil || decoder.Decode(new(any)) != io.EOF {
		writeJSON(w, http.StatusBadRequest, inboxSendResponse{Error: "请求 JSON 无效或过大"})
		return
	}
	req.ChatID = strings.TrimSpace(req.ChatID)
	if req.ChatID == "" {
		writeJSON(w, http.StatusBadRequest, inboxSendResponse{Error: "chat_id 必填"})
		return
	}
	req.Type = strings.TrimSpace(req.Type)
	switch req.Type {
	case "text":
		if strings.TrimSpace(req.Body) == "" || len(req.Body) > 64<<10 || req.DataBase64 != "" {
			writeJSON(w, http.StatusBadRequest, inboxSendResponse{Error: "文本为空、过长或包含媒体"})
			return
		}
	case "image", "audio":
	default:
		writeJSON(w, http.StatusNotImplemented, inboxSendResponse{Error: "仅支持文本、图片和音频"})
		return
	}
	if account.Metadata.AccessToken == "" || account.Metadata.SessionInvalidated || account.Metadata.SessionExpired {
		writeJSON(w, http.StatusBadGateway, inboxSendResponse{Error: "LINE 登录已失效"})
		return
	}
	client := s.sendClient(account.Metadata.AccessToken)
	message := newOutboundText(account.LoginID, req.ChatID, req.Body)
	var media *outboundMedia
	if req.Type != "text" {
		media, err = parseOutboundMedia(req, message)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, inboxSendResponse{Error: err.Error()})
			return
		}
		if err := media.prepare(r.Context(), account, client, message); err != nil {
			if line.IsAuthError(err) {
				if invalidateErr := s.invalidateSendAccount(account, err); invalidateErr != nil {
					writeJSON(w, http.StatusBadGateway, inboxSendResponse{Error: "LINE 登录已失效，且保存失效状态失败"})
					return
				}
				writeJSON(w, http.StatusBadGateway, inboxSendResponse{Error: "LINE 登录已失效，请重新绑定"})
				return
			}
			writeJSON(w, http.StatusBadGateway, inboxSendResponse{Error: err.Error()})
			return
		}
	} else if err := encryptOutboundText(r.Context(), account, client, message); err != nil {
		if line.IsAuthError(err) {
			if invalidateErr := s.invalidateSendAccount(account, err); invalidateErr != nil {
				writeJSON(w, http.StatusBadGateway, inboxSendResponse{Error: "LINE 登录已失效，且保存失效状态失败"})
				return
			}
			writeJSON(w, http.StatusBadGateway, inboxSendResponse{Error: "LINE 登录已失效，请重新绑定"})
			return
		}
		writeJSON(w, http.StatusBadGateway, inboxSendResponse{Error: "LINE 文本加密准备失败"})
		return
	}
	sequence, err := s.store.beginSend(r.Context(), account)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, inboxSendResponse{Error: "保存 LINE 发送请求失败"})
		return
	}
	sent, err := client.SendMessageContext(r.Context(), sequence, message)
	if err != nil || sent == nil || strings.TrimSpace(sent.ID) == "" {
		status := "unknown"
		publicError := "LINE 发送结果未知"
		if line.IsAuthError(err) {
			if invalidateErr := s.invalidateSendAccount(account, err); invalidateErr != nil {
				publicError = "LINE 登录已失效，且保存失效状态失败"
			} else {
				publicError = "LINE 登录已失效，请重新绑定"
			}
			status = "rejected"
		} else if line.IsE2EEReceiverKeyRejected(err) || line.IsGroupKeyNotRegisteredError(err) {
			status = "rejected"
			publicError = "LINE 拒绝发送，请检查登录或加密密钥"
		}
		if err := s.store.finishSend(r.Context(), account, sequence, status, inboxSendResponse{}); err != nil {
			publicError = "LINE 发送状态保存失败"
		}
		writeJSON(w, http.StatusBadGateway, inboxSendResponse{Error: publicError})
		return
	}
	created, _ := sent.CreatedTime.Int64()
	if created <= 0 {
		created = time.Now().UnixMilli()
	}
	result := inboxSendResponse{OK: true, MessageID: sent.ID, SenderID: account.LoginID, Timestamp: time.UnixMilli(created).UTC().Format(time.RFC3339Nano)}
	if media != nil {
		result.MediaType, result.MimeType, result.FileLength = req.Type, media.mimeType, len(media.data)
		result.OID, result.SID = media.oid, media.sid
		result.KeyMaterial, result.EncKM = media.key, media.key
		if media.key == "" {
			result.OID, result.SID = sent.ID, "m"
			// 明文媒体先产生 LINE 消息 ID。上传前保存 ID，进程中断也能识别部分完成。
			if err := s.store.finishSend(r.Context(), account, sequence, "media_pending", result); err != nil {
				result.OK, result.Error = false, "LINE 已发送消息，但上传状态保存失败"
				writeJSON(w, http.StatusBadGateway, result)
				return
			}
			if err := client.UploadOBSPlainContext(r.Context(), media.data, sent.ID, req.Type); err != nil {
				result.OK, result.Error = false, "LINE 已发送消息，但媒体上传未确认，请勿重复发送"
				writeJSON(w, http.StatusBadGateway, result)
				return
			}
		}
	}
	if err := s.store.finishSend(r.Context(), account, sequence, "sent", result); err != nil {
		writeJSON(w, http.StatusBadGateway, inboxSendResponse{Error: "LINE 已返回消息 ID，但发送状态保存失败"})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func newOutboundText(loginID, chatID, body string) *line.Message {
	toType := 0
	switch strings.ToLower(chatID[:1]) {
	case "c":
		toType = 2
	case "r":
		toType = 1
	}
	// 使用与现有 LINE 客户端一致的消息类型和毫秒时间戳。
	now := strconv.FormatInt(time.Now().UnixMilli(), 10)
	return &line.Message{ID: "local-" + now, From: loginID, To: chatID, ToType: toType, Text: body,
		CreatedTime: json.Number(now), ContentMetadata: make(map[string]string)}
}
