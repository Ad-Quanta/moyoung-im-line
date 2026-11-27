package standalone

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// InboxPushClient 负责把 LINE 实时事件推到 im-router 的内网收件箱接口。
// push_url 可以配置成 http://host/internal/line 或带 /events 结尾的地址。
type InboxPushClient struct {
	baseURL    string
	secret     string
	httpClient *http.Client
}

// NewInboxPushClient 创建 LINE 到 router 的收件箱客户端。
func NewInboxPushClient(pushURL, secret string) (*InboxPushClient, error) {
	baseURL, err := normalizeInboxPushBaseURL(pushURL)
	if err != nil {
		return nil, err
	}
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return nil, fmt.Errorf("inbox_push_secret 不能为空")
	}
	return &InboxPushClient{
		baseURL:    baseURL,
		secret:     secret,
		httpClient: &http.Client{Timeout: 15 * time.Second},
	}, nil
}

func normalizeInboxPushBaseURL(raw string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		return "", fmt.Errorf("inbox_push_url 不能为空")
	}
	for _, suffix := range []string{"/events", "/chats", "/contacts"} {
		if strings.HasSuffix(base, suffix) {
			base = strings.TrimSuffix(base, suffix)
		}
	}
	return strings.TrimRight(base, "/"), nil
}

// pushRuntimeEvent 在 router 尚未绑定账号时保留待投递事件。
func (c *InboxPushClient) pushRuntimeEvent(ctx context.Context, evt InboxMessage) error {
	body, err := c.postEvent(ctx, evt)
	if err != nil {
		return err
	}
	var receipt struct {
		OK      bool   `json:"ok"`
		Ignored bool   `json:"ignored"`
		Reason  string `json:"reason"`
	}
	if json.Unmarshal(body, &receipt) != nil || !receipt.OK || (receipt.Ignored && receipt.Reason != "before_visible_after") {
		return fmt.Errorf("router did not acknowledge the LINE event")
	}
	return nil
}

// postEvent 仅向 router 的 LINE 实时事件入口提交消息。
func (c *InboxPushClient) postEvent(ctx context.Context, evt InboxMessage) ([]byte, error) {
	body, err := json.Marshal(evt)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/events", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.secret)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("inbox push HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}
