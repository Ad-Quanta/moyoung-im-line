package standalone

// 以下 ID 沿用 router 已使用的协议值，供 QR 和邮箱登录入口识别。
const (
	LoginFlowIDEmail = "dev.highest.matrix.line.email_login"
	LoginFlowIDQR    = "dev.highest.matrix.line.qr_login"
)

// LoginStep 是 provision 返回给 router 的步骤。进行中的 login_id 是流程 ID，完成后从 complete 读取账号 ID。
type LoginStep struct {
	LoginID        string           `json:"login_id,omitempty"`
	Type           string           `json:"type,omitempty"`
	StepID         string           `json:"step_id,omitempty"`
	Instructions   string           `json:"instructions,omitempty"`
	UserInput      *LoginUserInput  `json:"user_input,omitempty"`
	DisplayAndWait *LoginDisplay    `json:"display_and_wait,omitempty"`
	Complete       *LoginCompletion `json:"complete,omitempty"`
	Error          string           `json:"error,omitempty"`
	ErrCode        string           `json:"errcode,omitempty"`
}

// LoginUserInput 描述本步骤要求 router 提交的字段。
type LoginUserInput struct {
	Fields []LoginField `json:"fields"`
}

type LoginField struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
}

// LoginDisplay 返回供用户扫码或在 LINE App 内确认的内容。
type LoginDisplay struct {
	Type     string `json:"type"`
	Data     string `json:"data"`
	ImageURL string `json:"image_url,omitempty"`
}

type LoginCompletion struct {
	UserLoginID string `json:"user_login_id"`
}
