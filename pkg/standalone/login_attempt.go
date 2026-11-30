package standalone

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"
)

const (
	credentialsStep  = "dev.highest.matrix.line.enter_creds"
	qrStep           = "dev.highest.matrix.line.qr"
	qrPINStep        = "dev.highest.matrix.line.qr_pin"
	verificationStep = "dev.highest.matrix.line.wait_verification"
	emailPINStep     = "dev.highest.matrix.line.enter_pin"
)

// loginAttempt 的步骤由 HTTP 层串行推进，取消信号可在等待 LINE 返回时生效。
type loginAttempt struct {
	mu              sync.Mutex
	owner           string
	ctx             context.Context
	cancel          context.CancelFunc
	step            LoginStep
	client          *line.Client
	qrSession       string
	qr              *line.QRCodeResponse
	email, password string
	emailPoll       <-chan emailVerification
}

type emailVerification struct {
	result *line.LoginResult
	err    error
}

func (a *loginAttempt) showCredentials(instructions string) LoginStep {
	return LoginStep{Type: "user_input", StepID: credentialsStep, Instructions: instructions,
		UserInput: &LoginUserInput{Fields: []LoginField{
			{ID: "email", Name: "LINE 邮箱", Type: "username", Required: true},
			{ID: "password", Name: "LINE 密码", Type: "password", Required: true},
		}}}
}

func (a *loginAttempt) startQR() (LoginStep, error) {
	a.client = line.NewClient("")
	session, qr, err := a.client.StartQRLogin(a.ctx)
	if err != nil {
		return LoginStep{}, err
	}
	a.qrSession, a.qr = session, qr
	return LoginStep{Type: "display_and_wait", StepID: qrStep, Instructions: "请使用 LINE App 扫码", DisplayAndWait: &LoginDisplay{Type: "qr", Data: qr.CallbackURL}}, nil
}

func (a *loginAttempt) waitQR() (*line.LoginResult, LoginStep, error) {
	if a.step.StepID == qrPINStep {
		if err := a.client.CheckPinCodeVerifiedContext(a.ctx, a.qrSession); err != nil {
			return nil, LoginStep{}, err
		}
		return a.finishQR()
	}
	duration := time.Duration(a.qr.LongPollingIntervalSeconds) * time.Second
	if duration <= 0 {
		duration = 150 * time.Second
	}
	count := max(1, min(a.qr.LongPollingMaxCount, 10))
	for i := 0; ; i++ {
		err := a.client.CheckQRCodeVerifiedContext(a.ctx, a.qrSession, duration)
		if err == nil {
			break
		}
		if !line.IsQRLoginPollExpired(err) || i+1 >= count {
			return nil, LoginStep{}, err
		}
		timer := time.NewTimer(min(time.Second<<i, 30*time.Second))
		select {
		case <-a.ctx.Done():
			timer.Stop()
			return nil, LoginStep{}, a.ctx.Err()
		case <-timer.C:
		}
	}
	verified, err := a.client.VerifyQRCertificate(a.ctx, a.qrSession, "")
	if err != nil {
		return nil, LoginStep{}, err
	}
	if verified {
		return a.finishQR()
	}
	pin, err := a.client.CreatePinCode(a.ctx, a.qrSession)
	if err != nil {
		return nil, LoginStep{}, err
	}
	return nil, LoginStep{Type: "display_and_wait", StepID: qrPINStep, Instructions: "请在 LINE App 输入验证码", DisplayAndWait: &LoginDisplay{Type: "code", Data: pin}}, nil
}

func (a *loginAttempt) finishQR() (*line.LoginResult, LoginStep, error) {
	result, err := a.client.QRCodeLoginV2(a.ctx, a.qrSession)
	if err != nil && strings.Contains(err.Error(), "V3_TOKEN_CLIENT_LOGGED_OUT") {
		a.client.LoginAttempt.Close()
		return nil, a.showCredentials("LINE 已结束扫码会话，请使用邮箱登录"), nil
	}
	return result, LoginStep{}, err
}

func (a *loginAttempt) submitEmail() (*line.LoginResult, LoginStep, error) {
	a.client = line.NewClient("")
	result, err := a.client.LoginContext(a.ctx, a.email, a.password, "")
	if err != nil {
		return nil, LoginStep{}, err
	}
	if result.AuthToken != "" {
		return result, LoginStep{}, nil
	}
	if (result.Type == 3 || result.Type == 0) && result.Verifier != "" {
		poll := make(chan emailVerification, 1)
		a.emailPoll = poll
		client := a.client
		go func() {
			response, err := client.WaitForLogin(result.Verifier, result.NoE2EE)
			poll <- emailVerification{result: response, err: err}
		}()
		pin := result.PinCode
		if pin == "" {
			pin = result.Pin
		}
		return nil, emailConfirmation(verificationStep, pin), nil
	}
	result.Attempt.Close()
	if result.Certificate != "" {
		return nil, emailConfirmation(emailPINStep, result.Certificate), nil
	}
	return nil, LoginStep{}, errors.New("LINE 未返回登录凭据或验证步骤")
}

func emailConfirmation(step, pin string) LoginStep {
	return LoginStep{Type: "display_and_wait", StepID: step, Instructions: "请在 LINE App 完成登录验证", DisplayAndWait: &LoginDisplay{Type: "nothing", Data: pin}}
}

func (a *loginAttempt) waitEmail() (*line.LoginResult, LoginStep, error) {
	if a.step.StepID == emailPINStep {
		return a.submitEmail()
	}
	select {
	case <-a.ctx.Done():
		return nil, LoginStep{}, a.ctx.Err()
	case poll := <-a.emailPoll:
		a.emailPoll = nil
		if poll.err != nil {
			// 保留上游错误返回，同时记录手机验证失败的具体原因。
			log.Printf("LINE 手机验证失败: %v", poll.err)
			return nil, LoginStep{}, poll.err
		}
		if poll.result == nil || poll.result.AuthToken == "" {
			return nil, LoginStep{}, errors.New("LINE 邮箱验证未完成")
		}
		return poll.result, LoginStep{}, nil
	}
}

// verifiedAccount 校验 token 所属账号，并在登录临时密钥仍有效时导出 LINE 加密状态。
func verifiedAccount(ctx context.Context, attempt *loginAttempt, result *line.LoginResult) (Account, error) {
	token := result.AuthToken
	meta := AccountMetadata{Certificate: result.Certificate, Email: attempt.email, Password: attempt.password,
		NoE2EE: result.NoE2EE, EncryptedKeyChain: result.EncryptedKeyChain, E2EEPublicKey: result.E2EEPublicKey,
		E2EEVersion: result.E2EEVersion, E2EEKeyID: result.E2EEKeyID}
	if result.TokenV3IssueResult != nil {
		if token == "" {
			token = result.TokenV3IssueResult.AccessToken
		}
		meta.RefreshToken = result.TokenV3IssueResult.RefreshToken
		if meta.RefreshToken != "" {
			meta.RefreshAt = tokenRefreshAt(result.TokenV3IssueResult.DurationUntilRefreshSec)
		}
	}
	if token == "" {
		return Account{}, errors.New("LINE 登录结果缺少 token")
	}
	client := line.NewClient(token)
	client.LoginAttempt = result.Attempt
	profile, err := client.GetProfileContext(ctx)
	if err != nil {
		return Account{}, fmt.Errorf("验证 LINE 登录: %w", err)
	}
	if profile.Mid == "" || (result.Mid != "" && profile.Mid != result.Mid) {
		return Account{}, errors.New("LINE 登录账号与 token 不匹配")
	}
	if !meta.NoE2EE {
		if result.Attempt == nil || meta.EncryptedKeyChain == "" || meta.E2EEPublicKey == "" {
			return Account{}, errors.New("LINE 登录结果缺少加密材料")
		}
		manager := e2ee.NewManagerWithRunner(result.Attempt.Runner)
		defer manager.Close()
		identity, err := client.GetEncryptedIdentityV3()
		if err != nil {
			return Account{}, fmt.Errorf("读取 LINE 加密身份: %w", err)
		}
		if err := manager.InitStorage(identity.WrappedNonce, identity.KDFParameter1, identity.KDFParameter2); err != nil {
			return Account{}, fmt.Errorf("初始化 LINE 加密状态: %w", err)
		}
		meta.WrappedNonce = identity.WrappedNonce
		meta.KDFParameter1 = identity.KDFParameter1
		meta.KDFParameter2 = identity.KDFParameter2
		meta.ExportedKeyMap, err = manager.InitFromLoginKeyChain(meta.E2EEPublicKey, meta.EncryptedKeyChain)
		if err != nil {
			return Account{}, fmt.Errorf("导出 LINE 登录密钥: %w", err)
		}
		if len(meta.ExportedKeyMap) == 0 {
			return Account{}, errors.New("LINE 未返回可恢复的登录密钥")
		}
	}
	meta.AccessToken, meta.Mid = token, profile.Mid
	return Account{LoginID: profile.Mid, OwnerID: attempt.owner, DisplayName: profile.DisplayName, Metadata: meta}, nil
}

func (a *loginAttempt) advance(fields map[string]string) (LoginStep, *line.LoginResult, error) {
	var result *line.LoginResult
	var next LoginStep
	var err error
	switch a.step.Type {
	case "user_input":
		a.email, a.password = fields["email"], fields["password"]
		result, next, err = a.submitEmail()
	case "display_and_wait":
		switch a.step.StepID {
		case qrStep, qrPINStep:
			result, next, err = a.waitQR()
		case verificationStep, emailPINStep:
			result, next, err = a.waitEmail()
		default:
			err = errors.New("未知的 LINE 登录等待步骤")
		}
	default:
		err = errors.New("未知的 LINE 登录步骤类型")
	}
	return next, result, err
}

// close 等待邮箱长轮询退出后再释放 runner，避免轮询仍在使用登录密钥。
func (a *loginAttempt) close() {
	a.cancel()
	if a.emailPoll != nil {
		<-a.emailPoll
		a.emailPoll = nil
	}
	if a.client != nil && a.client.LoginAttempt != nil {
		a.client.LoginAttempt.Close()
	}
}
