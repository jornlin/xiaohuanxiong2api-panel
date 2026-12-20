package upstream

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// IAM 登录域（2026-12-19 实测）：小浣熊新版登录态是 IAM JWT（iss=xiaohuanxiong.com/iam），
// 固定 30 天有效、**没有 refresh**。旧版 POST /api/web/auth/v1/refresh 对 IAM token 是空操作
// （有效 token 原样回显，过期 token 401）。
//
// 续期靠「密码登录」：账号设过密码后，随时可以 POST /api/iam/v1/auth/login/password/phone
// 拿一张新的 30 天 IAM token（不需要短信码、不需要滑块）。首次设密码用
// PUT /api/iam/v1/account/password/set（需当前有效的 access token）——
// 注意：**设密码会让该账号当前所有 token 立刻失效**，必须紧接着密码登录换新票。
const (
	IAMBase              = "https://xiaohuanxiong.com/api/iam/v1"
	IAMPasswordLoginPath = "/auth/login/password/phone"
	IAMPasswordSetPath   = "/account/password/set"
)

// ErrPasswordAlreadySet 表示该账号已有密码：password/set 被上游拒绝
// （401 AUTH_CREDENTIAL_INVALID "password status cannot be changed"），
// 只能由用户提供原密码走密码登录。
var ErrPasswordAlreadySet = errors.New("该账号已设置过密码，无法直接重设，请填写原密码")

// ErrPasswordInvalid 手机号或密码不正确（401 AUTH_ACCOUNT_OR_PASSWORD_INVALID）。
var ErrPasswordInvalid = errors.New("手机号或密码不正确")

// IsIAMToken 判断 token 是否为 IAM JWT（iss 以 /iam 结尾）。
func IsIAMToken(token string) bool {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return false
	}
	var claims struct {
		Iss string `json:"iss"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return false
	}
	return strings.HasSuffix(claims.Iss, "/iam")
}

func (c *Client) iamBase() string { return c.originBase() + "/api/iam/v1" }

// iamHeaders 复刻官网 IAM 请求头（Authorization + JSON + 语言）。与官网一致，不带 x-client-*。
func (c *Client) iamHeaders(a *auth.Auth) map[string]string {
	h := map[string]string{
		"Accept":             "application/json",
		"Content-Type":       "application/json",
		"X-Raccoon-Language": "zh",
	}
	if a != nil && a.JWT() != "" {
		h["Authorization"] = "Bearer " + a.JWT()
	}
	return h
}

// SetPassword 给账号首次设置密码（PUT /api/iam/v1/account/password/set）。
//
// 成功即返回 nil；该账号**当前 token 会立刻失效**，调用方必须马上 LoginWithPassword。
// 已有密码的账号上游回 401 AUTH_CREDENTIAL_INVALID "password status cannot be changed"，
// 这里翻成 ErrPasswordAlreadySet。
func (c *Client) SetPassword(a *auth.Auth, password string) error {
	if a == nil {
		return &Error{Kind: ErrClient, Status: 400, Msg: "缺少账号凭证"}
	}
	enc, err := EncryptSmsField(password)
	if err != nil {
		return err
	}
	resp, err := c.doJSON(http.MethodPut, c.iamBase()+IAMPasswordSetPath, map[string]string{"password": enc}, c.iamHeaders(a))
	if err != nil {
		return err
	}
	body := string(resp.Body)
	if resp.Status == 401 && (strings.Contains(body, "password status cannot be changed") || strings.Contains(body, "AUTH_CREDENTIAL_INVALID")) {
		return ErrPasswordAlreadySet
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return &Error{Kind: Classify(resp.Status, body), Status: resp.Status,
			Msg: fmt.Sprintf("小浣熊设置密码失败（HTTP %d）: %s", resp.Status, truncate(errorText(resp.Body), 160))}
	}
	if _, err := payloadOf(resp, "设置密码"); err != nil {
		return err
	}
	return nil
}

// LoginWithPassword 用手机号 + 密码登录，返回全新的 IAM 凭证（30 天）。
//
// 不需要短信验证码/滑块；不依赖旧 token（过期账号也能用它恢复）。
// 实测：密码登录不会顶掉该账号其它已登录会话；设密码（SetPassword）才会。
func (c *Client) LoginWithPassword(nation, phone, password string) (*auth.Auth, error) {
	phone = strings.TrimSpace(phone)
	if phone == "" {
		return nil, &Error{Kind: ErrClient, Status: 400, Msg: "账号缺少手机号，无法密码登录"}
	}
	if strings.TrimSpace(password) == "" {
		return nil, &Error{Kind: ErrClient, Status: 400, Msg: "密码不能为空"}
	}
	encPhone, err := EncryptSmsField(phone)
	if err != nil {
		return nil, err
	}
	encPw, err := EncryptSmsField(password)
	if err != nil {
		return nil, err
	}
	nation = strings.TrimSpace(nation)
	if nation == "" {
		nation = "86"
	}
	body := map[string]any{"nation_code": nation, "phone": encPhone, "password": encPw}
	resp, err := c.doJSON(http.MethodPost, c.iamBase()+IAMPasswordLoginPath, body, c.iamHeaders(nil))
	if err != nil {
		return nil, err
	}
	raw := string(resp.Body)
	if resp.Status == 401 && (strings.Contains(raw, "AUTH_ACCOUNT_OR_PASSWORD_INVALID") || strings.Contains(raw, "password invalid")) {
		return nil, ErrPasswordInvalid
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return nil, &Error{Kind: Classify(resp.Status, raw), Status: resp.Status,
			Msg: fmt.Sprintf("小浣熊密码登录失败（HTTP %d）: %s", resp.Status, truncate(errorText(resp.Body), 160))}
	}
	data, err := payloadOf(resp, "密码登录")
	if err != nil {
		return nil, err
	}
	token := text(data, "access_token", "accessToken")
	if token == "" {
		return nil, &Error{Kind: ErrServer, Status: 502, Msg: "小浣熊密码登录响应缺少 access_token"}
	}
	exp := auth.JWTExpiry(token)
	if ms := millisOf(data["expires_at"]); ms > 0 {
		exp = ms
	}
	a := &auth.Auth{Data: auth.Data{
		AccessToken:  stripBearerToken(token),
		RefreshToken: stripBearerToken(token), // IAM 无独立 refresh token；存同一个串保持既有落盘形状
		ExpiresAt:    exp,
	}}
	// GetUserInfo 拿的是 /user_info 的 data.id（旧数字 uid，如 8741899）；IAM 体系里
	// 同一个人的另一个身份是平台 UUID（pu-…），在 data.uuid 里（与 IAM JWT 的 sub 相同）。
	// 导出 JSON 导入的账号本地 uid 是 pu-…，只比 a.UID 会把同一个人误判成「不同账号」，
	// 所以两个 id 都要带出去，由调用方按「任一相同即同一账号」比较。
	if uid, nick, _, uerr := c.GetUserInfo(a); uerr == nil {
		if uid != "" {
			a.UID = uid
		}
		if nick != "" {
			a.Nickname = nick
		}
	}
	if a.UID == "" {
		return nil, &Error{Kind: ErrServer, Status: 502, Msg: "密码登录成功但取不到用户标识"}
	}
	if a.Nickname == "" {
		a.Nickname = a.UID
	}
	// 补上平台 UUID 身份：IAM JWT 的 sub 就是 pu-…（实测 18088459473：新票 sub=
	// pu-01a28ffd-…，而 /user_info 只给 id=8741899 和 uuid=u-bbba…，uuid 是另一套
	// 账号 UUID，与导出 JSON 里的 platform_user_id 并不是同一个值）。导入账号的本地
	// uid 正是 JWT sub，靠它认回同一个人。
	if sub := auth.JWTUserID(a.JWT()); strings.HasPrefix(sub, "pu-") {
		a.PlatformUserID = sub
	}
	return a, nil
}
