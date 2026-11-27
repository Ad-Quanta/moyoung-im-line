package standalone

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"
)

type outboundKeyClient interface {
	GetE2EEPublicKeyContext(context.Context, string, int, int) (*line.E2EEPublicKey, error)
	NegotiateE2EEPublicKeyContext(context.Context, string) (*line.E2EEPublicKey, error)
	GetLastE2EEGroupSharedKeyContext(context.Context, string) (*line.E2EEGroupSharedKey, error)
	GetLastE2EEPublicKeysContext(context.Context, string) (map[string]line.E2EEPeerPublicKey, error)
	RegisterE2EEGroupKeyContext(context.Context, int, string, []string, []int, []string) error
}

// encryptOutboundText 只有账号或对端明确关闭 Letter Sealing 时才保留明文。
func encryptOutboundText(ctx context.Context, account Account, client outboundKeyClient, msg *line.Message) error {
	return encryptOutboundMessage(ctx, account, client, msg, func() ([]byte, error) {
		return json.Marshal(map[string]string{"text": msg.Text})
	})
}

// encryptOutboundMessage 在确认使用 E2EE 后才准备加密载荷，供文本和媒体共用。
func encryptOutboundMessage(ctx context.Context, account Account, client outboundKeyClient, msg *line.Message, payload func() ([]byte, error)) error {
	if account.Metadata.NoE2EE {
		return nil
	}
	var peer *line.E2EEPublicKey
	var group *line.E2EEGroupSharedKey
	var err error
	if msg.ToType == 0 {
		peer, err = client.NegotiateE2EEPublicKeyContext(ctx, msg.To)
		if errors.Is(err, line.ErrE2EEPublicKeyDisabled) {
			return nil
		}
	} else {
		group, err = client.GetLastE2EEGroupSharedKeyContext(ctx, msg.To)
		if line.IsMemberSettingsOff(err) {
			return nil
		}
	}
	register := msg.ToType != 0 && line.IsGroupKeyNotFound(err)
	if err != nil && !register {
		return err
	}
	manager, err := restoreAccountCrypto(account)
	if err != nil {
		return err
	}
	defer manager.Close()
	if msg.ToType == 0 {
		if peer == nil || peer.PublicKey == "" {
			return errors.New("LINE 对端 E2EE 公钥无效")
		}
		peerID, err := strconv.ParseUint(peer.KeyID.String(), 10, 32)
		if err != nil || peerID == 0 {
			return errors.New("LINE 对端 E2EE 公钥 ID 无效")
		}
		myRaw, myKeyID, err := manager.MyKeyIDs()
		if err != nil {
			return err
		}
		data, err := payload()
		if err != nil {
			return err
		}
		msg.Chunks, err = manager.EncryptMessageV2Raw(msg.To, msg.From, myKeyID, peer.PublicKey, myRaw, int(peerID), msg.ContentType, data)
		if err != nil {
			return err
		}
	} else {
		if register {
			err := registerOutboundGroupKey(ctx, client, manager, msg)
			// LINE 明确拒绝旧成员快照时，重新查询成员并再注册一次。
			if line.IsE2EEGroupMemberMismatch(err) {
				err = registerOutboundGroupKey(ctx, client, manager, msg)
			}
			if err != nil {
				return err
			}
			group, err = client.GetLastE2EEGroupSharedKeyContext(ctx, msg.To)
			if err != nil {
				return err
			}
		}
		if err := unwrapOutboundGroupKey(ctx, client, manager, msg.To, group); err != nil {
			return err
		}
		data, err := payload()
		if err != nil {
			return err
		}
		msg.Chunks, err = manager.EncryptGroupMessageRaw(msg.To, msg.From, msg.ContentType, data)
		if err != nil {
			return err
		}
	}
	msg.Text = ""
	msg.ContentMetadata["e2eeVersion"] = strconv.Itoa(e2ee.ChunksVersion(msg.Chunks))
	return nil
}

// unwrapOutboundGroupKey 使用群密钥创建者的指定版本公钥解包，避免使用轮换后的错误密钥。
func unwrapOutboundGroupKey(ctx context.Context, client outboundKeyClient, manager *e2ee.Manager, chatID string, key *line.E2EEGroupSharedKey) error {
	if key == nil || key.Creator == "" || key.CreatorKeyID <= 0 || key.GroupKeyID <= 0 {
		return errors.New("LINE 群共享密钥无效")
	}
	if !manager.HasPeerPublicKey(key.CreatorKeyID) {
		creator, err := client.GetE2EEPublicKeyContext(ctx, key.Creator, 1, key.CreatorKeyID)
		if err != nil {
			return err
		}
		if creator == nil || creator.KeyID.String() != strconv.Itoa(key.CreatorKeyID) || creator.PublicKey == "" {
			return errors.New("LINE 群密钥创建者公钥无效")
		}
		manager.RegisterPeerPublicKey(key.CreatorKeyID, creator.PublicKey)
	}
	_, err := manager.UnwrapGroupSharedKey(chatID, key)
	return err
}

// registerOutboundGroupKey 仅在 LINE 确认群密钥缺失时按当前群成员快照注册。
func registerOutboundGroupKey(ctx context.Context, client outboundKeyClient, manager *e2ee.Manager, msg *line.Message) error {
	keys, err := client.GetLastE2EEPublicKeysContext(ctx, msg.To)
	if err != nil {
		return err
	}
	if _, ok := keys[msg.From]; !ok {
		return errors.New("LINE 群密钥快照缺少当前账号")
	}
	members := make([]string, 0, len(keys))
	for mid, key := range keys {
		if !strings.HasPrefix(strings.ToLower(mid), "u") || key.KeyID <= 0 || key.KeyData == "" {
			return errors.New("LINE 群密钥快照包含无效成员公钥")
		}
		members = append(members, mid)
	}
	slices.Sort(members)
	ids := make([]int, 0, len(members))
	publicKeys := make([]string, 0, len(members))
	for _, mid := range members {
		ids = append(ids, keys[mid].KeyID)
		publicKeys = append(publicKeys, keys[mid].KeyData)
	}
	wrapped, err := manager.WrapRegistrationGroupKey(publicKeys)
	if err != nil {
		return err
	}
	return client.RegisterE2EEGroupKeyContext(ctx, 1, msg.To, members, ids, wrapped)
}
