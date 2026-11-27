package standalone

import "time"

// Account 是已登录的 LINE 账号，OwnerID 对应 router 的绑定键。
type Account struct {
	LoginID     string
	OwnerID     string
	DisplayName string
	Metadata    AccountMetadata
	UpdatedAt   time.Time
	generation  string
}

// AccountMetadata 保存恢复连接、刷新凭据、解密和继续接收实时事件所需的状态。
type AccountMetadata struct {
	AccessToken        string            `json:"access_token"`
	RefreshAt          int64             `json:"refresh_at,omitempty"`
	RefreshToken       string            `json:"refresh_token,omitempty"`
	SessionInvalidated bool              `json:"session_invalidated,omitempty"`
	SessionExpired     bool              `json:"session_expired,omitempty"`
	LogoutCode         int               `json:"logout_code,omitempty"`
	LogoutReason       string            `json:"logout_reason,omitempty"`
	Email              string            `json:"email,omitempty"`
	Password           string            `json:"password,omitempty"`
	Certificate        string            `json:"certificate,omitempty"`
	Mid                string            `json:"mid,omitempty"`
	EncryptedKeyChain  string            `json:"encrypted_key_chain,omitempty"`
	E2EEPublicKey      string            `json:"e2ee_public_key,omitempty"`
	E2EEVersion        string            `json:"e2ee_version,omitempty"`
	E2EEKeyID          string            `json:"e2ee_key_id,omitempty"`
	WrappedNonce       string            `json:"wrapped_nonce,omitempty"`
	KDFParameter1      string            `json:"kdf_parameter_1,omitempty"`
	KDFParameter2      string            `json:"kdf_parameter_2,omitempty"`
	ExportedKeyMap     map[string]string `json:"exported_key_map,omitempty"`
	ForceFullE2EELogin bool              `json:"force_full_e2ee_login,omitempty"`
	NoE2EE             bool              `json:"no_e2ee,omitempty"`
	BlockedMIDs        []string          `json:"blocked_mids,omitempty"`

	BlockedRecommendationMIDs []string `json:"blocked_recommendation_mids"`
	OpRevision                int64    `json:"op_revision,omitempty"`
	LastOpRevisionAt          int64    `json:"op_revision_at,omitempty"`
}
