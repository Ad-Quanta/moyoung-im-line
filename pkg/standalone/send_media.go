package standalone

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"
)

const (
	inboxMediaLimit  = 32 << 20
	base64MediaLimit = (inboxMediaLimit+2)/3*4 + 64<<10
)

type outboundMedia struct {
	data     []byte
	mimeType string
	sid      string
	oid      string
	key      string
}

// parseOutboundMedia 校验媒体类型、大小和图片尺寸，并填充 LINE 消息元数据。
func parseOutboundMedia(req inboxSendRequest, msg *line.Message) (*outboundMedia, error) {
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.DataBase64))
	if err != nil || len(data) == 0 || len(data) > inboxMediaLimit {
		return nil, errors.New("媒体 data_base64 无效或超过大小限制")
	}
	mediaType, _, err := mime.ParseMediaType(req.MimeType)
	if err != nil || !strings.HasPrefix(mediaType, req.Type+"/") {
		return nil, errors.New("媒体 MIME 与消息类型不符")
	}
	media := &outboundMedia{data: data, mimeType: mediaType}
	msg.Text, msg.HasContent = "", true
	switch req.Type {
	case "image":
		img, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || img.Width <= 0 || img.Height <= 0 || img.Width > 100_000_000/img.Height || mediaType != "image/"+format {
			return nil, errors.New("图片格式、尺寸或 MIME 无效")
		}
		msg.ContentType, media.sid = 1, "emi"
		info, _ := json.Marshal(map[string]any{"category": "original", "extension": format, "width": img.Width, "height": img.Height, "fileSize": len(data)})
		msg.ContentMetadata["MEDIA_CONTENT_INFO"] = string(info)
		if req.Filename != "" {
			msg.ContentMetadata["FILE_NAME"] = req.Filename
		}
	case "audio":
		if req.DurationMS <= 0 {
			return nil, errors.New("音频 duration_ms 必须大于零")
		}
		msg.ContentType, media.sid = 3, "ema"
		duration := strconv.Itoa(req.DurationMS)
		msg.ContentMetadata["DURATION"], msg.ContentMetadata["AUDLEN"] = duration, duration
	}
	msg.ContentMetadata["contentType"] = strconv.Itoa(msg.ContentType)
	return media, nil
}

// prepare 先决定是否使用 E2EE，再上传密文。明文媒体等到 LINE 返回消息 ID 后上传。
func (m *outboundMedia) prepare(ctx context.Context, account Account, client sendClient, msg *line.Message) error {
	if msg.ContentType == 3 {
		if err := m.prepareAudio(ctx); err != nil {
			return err
		}
	}
	msg.ContentMetadata["FILE_SIZE"] = strconv.Itoa(len(m.data))
	var encrypted []byte
	payload := func() ([]byte, error) {
		var err error
		encrypted, m.key, err = e2ee.EncryptFileData(m.data)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]string{"keyMaterial": m.key})
	}
	if err := encryptOutboundMessage(ctx, account, client, msg, payload); err != nil {
		return errors.New("LINE 媒体加密准备失败")
	}
	if m.key == "" {
		return nil
	}
	oid, err := client.UploadOBSWithSIDContext(ctx, encrypted, m.sid)
	if err != nil || strings.TrimSpace(oid) == "" {
		return errors.New("LINE 加密媒体上传失败")
	}
	m.oid = oid
	msg.ContentMetadata["OID"], msg.ContentMetadata["SID"], msg.ContentMetadata["ENC_KM"] = oid, m.sid, m.key
	msg.ContentMetadata["FILE_SIZE"] = strconv.Itoa(len(encrypted))
	if msg.ContentType == 1 {
		// LINE 官方客户端会优先读取主图对应的加密预览图。
		if err := uploadImagePreview(ctx, client, m.data, oid, m.key, msg); err != nil {
			// 预览图是官方客户端展示图片消息的组成部分，失败时不发送不完整消息。
			return fmt.Errorf("LINE 图片预览上传失败: %w", err)
		}
	}
	return nil
}

// uploadImagePreview 生成并上传 LINE 官方约定的图片预览对象。
func uploadImagePreview(ctx context.Context, client sendClient, data []byte, oid, keyMaterial string, msg *line.Message) error {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return err
	}
	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	maxDim := 1280
	thumbWidth, thumbHeight := width, height
	if width > maxDim || height > maxDim {
		if width > height {
			thumbWidth = maxDim
			thumbHeight = max(1, height*maxDim/width)
		} else {
			thumbHeight = maxDim
			thumbWidth = max(1, width*maxDim/height)
		}
	}
	thumb := img
	if thumbWidth != width || thumbHeight != height {
		resized := image.NewRGBA(image.Rect(0, 0, thumbWidth, thumbHeight))
		draw.CatmullRom.Scale(resized, resized.Bounds(), img, bounds, draw.Over, nil)
		thumb = resized
	}
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, thumb, &jpeg.Options{Quality: 60}); err != nil {
		return err
	}
	encrypted, err := e2ee.EncryptFileDataWithKeyMaterial(plain.Bytes(), keyMaterial)
	if err != nil {
		return err
	}
	if err := client.UploadOBSWithOID(encrypted, oid+"__ud-preview"); err != nil {
		return err
	}
	info, _ := json.Marshal(map[string]int{"width": thumbWidth, "height": thumbHeight})
	msg.ContentMetadata["MEDIA_THUMB_INFO"] = string(info)
	return nil
}

// prepareAudio 将浏览器或手表录音转为 LINE 既有发送链路使用的 M4A。
func (m *outboundMedia) prepareAudio(ctx context.Context) error {
	switch m.mimeType {
	case "audio/mp4", "audio/m4a", "audio/x-m4a":
		if len(m.data) >= 12 && string(m.data[4:8]) == "ftyp" {
			m.mimeType = "audio/mp4"
			return nil
		}
	case "audio/mpeg", "audio/mp3":
		if http.DetectContentType(m.data) == "audio/mpeg" {
			m.mimeType = "audio/mpeg"
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := os.CreateTemp("", "line-inbox-*.m4a")
	if err != nil {
		return errors.New("创建 LINE 音频转换文件失败")
	}
	defer os.Remove(out.Name())
	if err := out.Close(); err != nil {
		return errors.New("关闭 LINE 音频转换文件失败")
	}
	// 输入只允许读取请求字节，避免媒体内的外部引用触发文件或网络访问。
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-y", "-protocol_whitelist", "pipe", "-i", "pipe:0",
		"-map", "0:a:0", "-c:a", "aac", "-fs", strconv.Itoa(inboxMediaLimit), out.Name())
	cmd.Stdin = bytes.NewReader(m.data)
	if err := cmd.Run(); err != nil {
		return errors.New("LINE 音频无法转换为 M4A，请检查原始音频和 ffmpeg")
	}
	data, err := os.ReadFile(out.Name())
	if err != nil || len(data) == 0 || len(data) >= inboxMediaLimit {
		return errors.New("LINE 转换后音频为空或超过大小限制")
	}
	m.data, m.mimeType = data, "audio/mp4"
	return nil
}
