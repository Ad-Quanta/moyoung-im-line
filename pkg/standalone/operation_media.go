package standalone

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"strconv"
	"strings"

	"github.com/beeper/line/pkg/line"
)

// inboxMedia 提取 OBS 来源和解密材料供下游重下，避免把密钥 JSON 放进消息正文。
func inboxMedia(kind MessageKind, msg *line.Message, body string) (*InboxMedia, error) {
	metadata := msg.ContentMetadata
	var info struct {
		Category  string `json:"category"`
		Extension string `json:"extension"`
		Width     int    `json:"width"`
		Height    int    `json:"height"`
	}
	_ = json.Unmarshal([]byte(metadata["MEDIA_CONTENT_INFO"]), &info)
	var payload struct {
		OID         string `json:"OID"`
		KeyMaterial string `json:"keyMaterial"`
	}
	if strings.HasPrefix(strings.TrimSpace(body), "{") {
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			return nil, errors.New("LINE 媒体载荷格式无效")
		}
	}
	out := &InboxMedia{MediaType: string(kind), MessageID: msg.ID, OBSPop: metadata["OBS_POP"], OID: metadata["OID"]}
	out.KeyMaterial = strings.TrimSpace(payload.KeyMaterial)
	out.EncKM = strings.TrimSpace(metadata["ENC_KM"])
	for _, key := range []string{out.KeyMaterial, out.EncKM} {
		if key != "" {
			if _, err := base64.StdEncoding.DecodeString(key); err != nil {
				return nil, errors.New("LINE 媒体密钥编码无效")
			}
		}
	}
	if out.EncKM == out.KeyMaterial {
		out.EncKM = ""
	}
	if out.OID == "" {
		out.OID = payload.OID
	}
	if kind == MessageKindImage {
		out.SID, out.MimeType, out.Filename = "emi", "image/jpeg", "image.jpg"
		if ext := strings.ToLower(strings.TrimPrefix(info.Extension, ".")); ext != "" {
			if typ := mime.TypeByExtension("." + ext); strings.HasPrefix(typ, "image/") {
				out.MimeType, out.Filename = typ, "image."+ext
			}
		}
		if info.Width > 0 && info.Height > 0 {
			out.Width, out.Height = info.Width, info.Height
		}
		if out.PublicPath = metadata["DOWNLOAD_URL"]; out.PublicPath != "" {
			out.OID, out.SID = "", ""
		}
	} else {
		out.SID, out.MimeType, out.Filename = "ema", "audio/mp4", "audio.m4a"
		out.DurationMS, _ = strconv.Atoi(strings.TrimSpace(metadata["DURATION"]))
		out.DurationMS = max(out.DurationMS, 0)
	}
	encrypted := out.KeyMaterial != "" || out.EncKM != ""
	_, declared := metadata["ENC_KM"]
	if !encrypted && (declared || len(msg.Chunks) > 0) {
		return nil, errors.New("LINE 加密媒体缺少可用密钥")
	}
	if out.OID == "" && out.PublicPath == "" {
		if encrypted {
			return nil, errors.New("LINE 加密媒体缺少 OBS 来源")
		}
		out.OID, out.SID = msg.ID, "m"
		if info.Category == "original" {
			out.TID = "original"
		}
	}
	out.Size, _ = strconv.ParseInt(strings.TrimSpace(metadata["FILE_SIZE"]), 10, 64)
	out.Size = max(out.Size, 0)
	if encrypted && out.Size >= 32 {
		out.Size -= 32
	}
	return out, nil
}
