package standalone

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"
)

type inboxDownloadRequest struct {
	MessageID   string `json:"message_id"`
	OID         string `json:"oid"`
	SID         string `json:"sid"`
	TID         string `json:"tid"`
	OBSPop      string `json:"obs_pop"`
	PublicPath  string `json:"public_path"`
	KeyMaterial string `json:"key_material"`
	EncKM       string `json:"enc_km"`
	MediaType   string `json:"media_type"`
	MimeType    string `json:"mime_type"`
}

// downloadInbox 仅为当前绑定读取 OBS 图片或音频，密文通过认证后才返回。
func (s *Server) downloadInbox(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	account, err := s.store.GetAccount(ctx, strings.TrimSpace(r.URL.Query().Get("user_id")), strings.TrimSpace(r.PathValue("loginID")))
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusForbidden, "LINE 账号不属于当前绑定")
		return
	}
	if err != nil || account.Metadata.AccessToken == "" || account.Metadata.SessionInvalidated || account.Metadata.SessionExpired {
		writeError(w, http.StatusBadGateway, "LINE 登录不可用")
		return
	}
	var req inboxDownloadRequest
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&req); err != nil || decoder.Decode(new(any)) != io.EOF || !req.valid() {
		writeError(w, http.StatusBadRequest, "LINE 媒体下载参数无效")
		return
	}
	client := s.sendClient(account.Metadata.AccessToken)
	var data []byte
	if req.PublicPath != "" {
		data, err = client.DownloadOBSPublicResourceWithLimit(ctx, req.PublicPath, inboxMediaLimit)
	} else {
		messageID := req.MessageID
		if req.SID == "m" {
			messageID = ""
		}
		data, err = client.DownloadOBSWithSIDOptions(ctx, req.OID, messageID, req.SID, line.OBSDownloadOptions{
			TID: req.TID, OBSPop: req.OBSPop, MaxBytes: inboxMediaLimit + 32,
		})
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "LINE OBS 媒体下载失败")
		return
	}
	if req.KeyMaterial != "" || req.EncKM != "" {
		data, err = req.decrypt(data)
	}
	if err != nil || len(data) == 0 || len(data) > inboxMediaLimit {
		writeError(w, http.StatusBadGateway, "LINE 媒体不可用或完整性校验失败")
		return
	}
	w.Header().Set("Content-Type", req.contentType(data))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}

// valid 限定 OBS 服务和媒体种类。图片公开地址交给现有的公网访问策略处理。
func (req inboxDownloadRequest) valid() bool {
	if req.MediaType != "image" && req.MediaType != "audio" {
		return false
	}
	keyed := req.KeyMaterial != "" || req.EncKM != ""
	if req.PublicPath != "" {
		return req.MediaType == "image" && !keyed && req.OID == "" && req.SID == ""
	}
	if req.OID == "" || req.OID == "." || req.OID == ".." || req.TID == "." || req.TID == ".." {
		return false
	}
	switch req.SID {
	case "m":
		return !keyed
	case "emi":
		return keyed && req.MediaType == "image"
	case "ema":
		return keyed && req.MediaType == "audio"
	default:
		return false
	}
}

// decrypt 依次尝试载荷和元数据提供的不同密钥，只有认证通过的结果可以使用。
func (req inboxDownloadRequest) decrypt(data []byte) ([]byte, error) {
	for _, key := range []string{req.KeyMaterial, req.EncKM} {
		if key == "" {
			continue
		}
		if plain, err := e2ee.DecryptFileData(data, key); err == nil {
			return plain, nil
		}
	}
	return nil, errors.New("LINE 媒体密钥无效")
}

// contentType 优先使用可识别的媒体格式，拒绝把任意内容声明为主动页面。
func (req inboxDownloadRequest) contentType(data []byte) string {
	detected := http.DetectContentType(data)
	if strings.HasPrefix(detected, req.MediaType+"/") {
		return detected
	}
	if req.MediaType == "audio" && detected == "video/mp4" {
		return "audio/mp4"
	}
	mediaType, _, _ := mime.ParseMediaType(req.MimeType)
	if req.MediaType == "audio" {
		switch mediaType {
		case "audio/mp4", "audio/m4a", "audio/x-m4a", "audio/aac", "audio/mpeg", "audio/ogg", "audio/webm", "audio/wav":
			return mediaType
		}
	}
	return "application/octet-stream"
}
