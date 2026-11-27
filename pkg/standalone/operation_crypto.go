package standalone

import (
	"context"
	"errors"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"
)

var errInvalidEncryptedMessage = errors.New("LINE 加密消息格式无效")

// inboundCrypto 由单个投递协程持有，账号被替换时一并释放私钥和会话缓存。
type inboundCrypto struct {
	manager *e2ee.Manager
}

type inboundKeyClient interface {
	GetE2EEPublicKeyContext(context.Context, string, int, int) (*line.E2EEPublicKey, error)
	GetE2EEGroupSharedKeyContext(context.Context, string, int) (*line.E2EEGroupSharedKey, error)
}

func (c *inboundCrypto) close() {
	if c.manager != nil {
		c.manager.Close()
		c.manager = nil
	}
}

func (c *inboundCrypto) decrypt(ctx context.Context, account Account, api inboundKeyClient, op line.Operation) (string, error) {
	msg := op.Message
	if len(msg.Chunks) < 5 {
		return "", errInvalidEncryptedMessage
	}
	// 最后两个分片是发送方密钥 ID，以及接收方或群共享密钥 ID。
	sender, err := e2ee.DecodeKeyID(msg.Chunks[len(msg.Chunks)-2])
	if err != nil || sender <= 0 {
		return "", errInvalidEncryptedMessage
	}
	receiver, err := e2ee.DecodeKeyID(msg.Chunks[len(msg.Chunks)-1])
	if err != nil || receiver <= 0 {
		return "", errInvalidEncryptedMessage
	}
	if c.manager == nil {
		manager, err := restoreAccountCrypto(account)
		if err != nil {
			return "", err
		}
		c.manager = manager
	}
	if msg.ToType == 1 || msg.ToType == 2 {
		chat := inboxChatID(op)
		if err := c.ensurePeer(ctx, api, msg.From, sender); err != nil {
			return "", err
		}
		if !c.manager.HasGroupKey(chat, receiver) {
			key, err := api.GetE2EEGroupSharedKeyContext(ctx, chat, receiver)
			if err != nil {
				return "", err
			}
			if key.GroupKeyID != receiver {
				return "", errors.New("LINE 返回的群共享密钥 ID 与消息不符")
			}
			if err := c.ensurePeer(ctx, api, key.Creator, key.CreatorKeyID); err != nil {
				return "", err
			}
			if _, err := c.manager.UnwrapGroupSharedKey(chat, key); err != nil {
				return "", err
			}
		}
		body, _, err := c.manager.DecryptGroupMessage(msg, chat)
		return body, err
	}
	switch {
	case c.manager.IsMyKey(sender):
		err = c.ensurePeer(ctx, api, msg.To, receiver)
	case c.manager.IsMyKey(receiver):
		err = c.ensurePeer(ctx, api, msg.From, sender)
	default:
		return "", e2ee.ErrMissingOwnPrivateKey
	}
	if err != nil {
		return "", err
	}
	return c.manager.DecryptMessageV2(msg)
}

func (c *inboundCrypto) ensurePeer(ctx context.Context, api inboundKeyClient, mid string, id int) error {
	if c.manager.HasPeerPublicKey(id) || c.manager.IsMyKey(id) {
		return nil
	}
	if mid == "" || id <= 0 {
		return errors.New("LINE 消息缺少公钥查询参数")
	}
	key, err := api.GetE2EEPublicKeyContext(ctx, mid, 1, id)
	if err != nil {
		return err
	}
	actual, err := key.KeyID.Int64()
	if err != nil || actual != int64(id) || key.PublicKey == "" {
		return errors.New("LINE 返回的公钥与请求不符")
	}
	c.manager.RegisterPeerPublicKey(id, key.PublicKey)
	return nil
}

// restoreAccountCrypto 从独立账号库恢复收发共用的本地 E2EE 密钥。
func restoreAccountCrypto(account Account) (*e2ee.Manager, error) {
	meta := account.Metadata
	if len(meta.ExportedKeyMap) == 0 {
		return nil, errors.New("LINE 账号缺少可恢复的 E2EE 私钥")
	}
	manager, err := e2ee.NewManager()
	if err != nil {
		return nil, err
	}
	if meta.WrappedNonce != "" && meta.KDFParameter1 != "" && meta.KDFParameter2 != "" {
		if err := manager.InitStorage(meta.WrappedNonce, meta.KDFParameter1, meta.KDFParameter2); err != nil {
			manager.Close()
			return nil, err
		}
	}
	if err := manager.LoadMyKeyFromExportedMap(meta.ExportedKeyMap); err != nil {
		manager.Close()
		return nil, err
	}
	return manager, nil
}
