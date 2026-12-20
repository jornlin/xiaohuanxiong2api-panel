package panel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
)

// 导出 JSON 导入（2026-12-20）。
//
// 面板「添加账号 → JSON 导入」的端点：接收客户端导出的一份账号 JSON（或数组 / {"accounts":[…]} /
// 换行分隔的多份），原样落盘所有有价的字段（密码、设备、注册资料、邀请归因、积分快照、原始导出），
// 入池并把积分快照写进池状态。
//
// 与旧「导入凭证」（access_token/refresh_token 两个字段）的区别：导出里已带 uid / 昵称 / 手机号 /
// 邀请归因 / 积分，直接采信、零上游请求；缺 uid 时才会按需问一次 user_info 或密码登录。

// jsonAccountFile 客户端导出文件（2026-12-20 批次）的形状：
//
//	{"phone":"…","password":"…","password_status":"set","uid":"pu-…","user_id":"…",
//	 "nickname":"…","at":"<jwt>","rt":"<jwt>","ck":"…","token":"…","access_token":"…",
//	 "refresh_token":"…","cookie":"…","xhx_token":"…","session_id":"…","device_id":"…",
//	 "office_identity":"personal","office_org_name":"","office_org_role":"",
//	 "register_time":"…","login_at":"…","expires_at":1893456000,
//	 "points":{…},"user_info":{…},"extra":{…},"account":{…},"source":"protocol"}
type jsonAccountFile struct {
	Phone          string          `json:"phone"`
	LoginAccount   string          `json:"login_account"`
	Password       string          `json:"password"`
	PasswordStatus string          `json:"password_status"`
	UID            any             `json:"uid"` // 旧格式可能是数字，统一用 firstScalar 归一
	UserID         any             `json:"user_id"`
	UserIDCamel    any             `json:"userId"`
	Nickname       string          `json:"nickname"`
	AccessToken    string          `json:"access_token"`
	RefreshToken   string          `json:"refresh_token"`
	Token          string          `json:"token"`
	At             string          `json:"at"`
	Rt             string          `json:"rt"`
	Ck             string          `json:"ck"`
	Cookie         string          `json:"cookie"`
	XhxToken       string          `json:"xhx_token"`
	SessionID      string          `json:"session_id"`
	DeviceID       string          `json:"device_id"`
	OfficeIdentity string          `json:"office_identity"`
	OfficeOrgName  string          `json:"office_org_name"`
	OfficeOrgRole  string          `json:"office_org_role"`
	RegisterTime   string          `json:"register_time"`
	LoginAt        string          `json:"login_at"`
	ExpiresAt      any             `json:"expires_at"`
	ExpiresAtCamel any             `json:"expiresAt"`
	Source         string          `json:"source"`
	Points         *jsonPoints     `json:"points"`
	UserInfo       *jsonUserInfo   `json:"user_info"`
	Extra          *jsonExtra      `json:"extra"`
	Account        json.RawMessage `json:"account"`

	// 兼容旧的面板账号 JSON（access_token / refresh_token / token 顶层字段已在上面）。
	Email  string `json:"email"`
	Nation string `json:"nation_code"`
}

type jsonPoints struct {
	AvailablePoints       int64  `json:"available_points"`
	DailyPoints           int64  `json:"daily_points"`
	MonthlyPoints         int64  `json:"monthly_points"`
	RewardPoints          int64  `json:"reward_points"`
	TopupPoints           int64  `json:"topup_points"`
	EnterpriseTopupPoints int64  `json:"enterprise_topup_points"`
	TotalChargeablePoints int64  `json:"total_chargeable_points"`
	EnterpriseReserved    bool   `json:"enterprise_reserved"`
	TopupFrozen           bool   `json:"topup_frozen"`
	OwnerType             string `json:"owner_type"`
	OwnerID               any    `json:"owner_id"` // 导出里是数字（如 1234567），也可能被写成字符串
}

type jsonUserInfo struct {
	CreatedAt      string `json:"created_at"`
	Email          string `json:"email"`
	EmailVerified  bool   `json:"email_verified"`
	LastLoginAt    string `json:"last_login_at"`
	Name           string `json:"name"`
	NationCode     string `json:"nation_code"`
	PasswordStatus string `json:"password_status"`
	Phone          string `json:"phone"`
	PlatformUserID string `json:"platform_user_id"`
	Status         string `json:"status"`
	WechatBound    bool   `json:"wechat_bound"`
}

type jsonExtra struct {
	DesktopOnboarding *struct {
		Desktop *jsonGrant `json:"desktop"`
		Mobile  *jsonGrant `json:"mobile"`
	} `json:"desktop_onboarding"`
	ModelHealth *struct {
		Checked bool `json:"checked"`
		Healthy bool `json:"healthy"`
	} `json:"model_health"`
	Invite *struct {
		InviteCode string `json:"invite_code"`
		InvitedBy  string `json:"invited_by"`
		UsedCode   string `json:"used_code"`
	} `json:"invite"`
	Invites        []auth.ExportInvite `json:"invites"`
	ExpectedPoints int64               `json:"expected_points"`
}

type jsonGrant struct {
	Granted  bool   `json:"granted"`
	Points   int64  `json:"points"`
	Source   string `json:"source"`
	ExpireAt string `json:"expire_at"`
}

// parsedExport 是解析后、尚未入库的导出账号。
type parsedExport struct {
	UID       string
	Nickname  string
	Phone     string
	Nation    string
	Password  string
	DeviceID  string
	Access    string
	Refresh   string
	ExpiresAt int64 // 毫秒
	Archive   auth.Data
	// InvitedBy 注册时用掉的邀请码（被谁邀请）。导出里 extra.invite.used_code。
	InvitedBy string
	// DesktopGranted / MobileGranted 导出里明确说礼包已领（extra.desktop_onboarding.*.granted）。
	DesktopGranted bool
	MobileGranted  bool
	// InvitedByPhone extra.invite.invited_by 是邀请人手机号，要经同批导出的 phone→invite_code 映射
	// 换成邀请码后才写进 InvitedBy；映射不到只保留手机号。
	InvitedByPhone string
}

// parseExportJSON 解析一份导出账号（顶层字段优先，缺失回退到 account 子对象 / user_info）。
func parseExportJSON(raw []byte) (*parsedExport, error) {
	var f jsonAccountFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("解析导出 JSON 失败: %w", err)
	}
	// account 子对象是同一份账号的副本：顶层缺的字段从它取（两种导出都见过）。
	if len(f.Account) > 0 {
		var sub jsonAccountFile
		if json.Unmarshal(f.Account, &sub) == nil {
			f = mergeAccountFile(f, sub)
		}
	}
	e := &parsedExport{
		UID:      firstScalar(f.UID, f.UserID, f.UserIDCamel),
		Nickname: strings.TrimSpace(f.Nickname),
		Phone:    firstText(f.Phone, f.LoginAccount),
		Nation:   firstText(f.Nation, "86"),
		Password: strings.TrimSpace(f.Password),
		DeviceID: strings.TrimSpace(f.DeviceID),
		Access:   strings.TrimSpace(firstText(f.AccessToken, f.At, f.Token, f.XhxToken)),
		Refresh:  strings.TrimSpace(firstText(f.RefreshToken, f.Rt)),
	}
	if f.UserInfo != nil {
		ui := f.UserInfo
		if e.UID == "" {
			e.UID = strings.TrimSpace(ui.PlatformUserID)
		}
		if e.Nickname == "" {
			e.Nickname = ui.Name
		}
		if e.Phone == "" {
			e.Phone = ui.Phone
		}
		if ui.NationCode != "" {
			e.Nation = ui.NationCode
		}
		e.Archive.PlatformUserID = strings.TrimSpace(ui.PlatformUserID)
		e.Archive.UserStatus = ui.Status
		e.Archive.UserCreatedAt = ui.CreatedAt
		e.Archive.UserLastLoginAt = ui.LastLoginAt
		if ui.Email != "" {
			e.Archive.Email = ui.Email
		}
		e.Archive.EmailVerified = ui.EmailVerified
		e.Archive.WechatBound = ui.WechatBound
		if e.Archive.PasswordStatus == "" {
			e.Archive.PasswordStatus = ui.PasswordStatus
		}
	}
	if e.UID == "" {
		return nil, errors.New("导出 JSON 缺少 uid（或 user_info.platform_user_id），无法入池")
	}
	if e.Access == "" && e.Refresh == "" {
		return nil, errors.New("导出 JSON 缺少 access_token / refresh_token")
	}
	if e.Nickname == "" {
		e.Nickname = e.UID
	}
	// 过期时间：导出里 expires_at（秒或毫秒）优先，否则从 JWT exp 解。
	e.ExpiresAt = millisOfValue(f.ExpiresAt)
	if e.ExpiresAt == 0 {
		e.ExpiresAt = millisOfValue(f.ExpiresAtCamel)
	}
	if e.ExpiresAt == 0 {
		e.ExpiresAt = auth.JWTExpiry(e.Access)
	}
	if e.Refresh == "" {
		e.Refresh = e.Access
	}

	a := &e.Archive
	a.Phone = e.Phone
	if a.Email == "" {
		a.Email = f.Email
	}
	a.RegisterTime = f.RegisterTime
	a.ExportSource = f.Source
	a.SessionID = f.SessionID
	a.PasswordStatus = firstText(a.PasswordStatus, f.PasswordStatus)
	a.OfficeIdentity = f.OfficeIdentity
	a.OfficeOrgName = f.OfficeOrgName
	a.OfficeOrgRole = f.OfficeOrgRole
	a.LoginAt = f.LoginAt
	if f.Points != nil {
		p := f.Points
		a.AvailablePoints = p.AvailablePoints
		a.RewardPoints = p.RewardPoints
		a.TopupPoints = p.TopupPoints
		a.MonthlyPoints = p.MonthlyPoints
		a.EnterpriseTopupPoints = p.EnterpriseTopupPoints
		a.TopupFrozenExport = p.TopupFrozen
		a.EnterpriseReserved = p.EnterpriseReserved
		a.OwnerType = p.OwnerType
		a.OwnerID = jsonScalarString(p.OwnerID)
	}
	if f.Extra != nil {
		ex := f.Extra
		if ex.Invite != nil {
			a.InviteCode = ex.Invite.InviteCode
			if ex.Invite.InvitedBy != "" {
				e.InvitedByPhone = ex.Invite.InvitedBy
				a.InvitedByPhone = ex.Invite.InvitedBy
			}
			if ex.Invite.UsedCode != "" {
				e.InvitedBy = ex.Invite.UsedCode
			}
		}
		if len(ex.Invites) > 0 {
			a.ExportInvites = append([]auth.ExportInvite(nil), ex.Invites...)
		}
		if ex.ExpectedPoints != 0 {
			a.ExpectedPoints = ex.ExpectedPoints
		}
		if ex.DesktopOnboarding != nil {
			if ex.DesktopOnboarding.Desktop != nil && ex.DesktopOnboarding.Desktop.Granted {
				e.DesktopGranted = true
				a.DesktopGrantExpire = ex.DesktopOnboarding.Desktop.ExpireAt
			}
			if ex.DesktopOnboarding.Mobile != nil && ex.DesktopOnboarding.Mobile.Granted {
				e.MobileGranted = true
				a.MobileGrantExpire = ex.DesktopOnboarding.Mobile.ExpireAt
			}
		}
		if ex.ModelHealth != nil && ex.ModelHealth.Checked {
			h := ex.ModelHealth.Healthy
			a.ModelHealthHealthy = &h
		}
	}
	// 原始导出整份保留（无损兜底：导出格式再变也不丢信息）。
	a.ExportRaw = append(json.RawMessage(nil), raw...)
	return e, nil
}

// mergeAccountFile 用 account 子对象补齐顶层缺失字段（顶层优先）。
func mergeAccountFile(top, sub jsonAccountFile) jsonAccountFile {
	out := top
	out.Phone = firstText(out.Phone, sub.Phone)
	out.LoginAccount = firstText(out.LoginAccount, sub.LoginAccount)
	out.Password = firstText(out.Password, sub.Password)
	out.PasswordStatus = firstText(out.PasswordStatus, sub.PasswordStatus)
	out.UID = firstScalar(out.UID, sub.UID)
	out.UserID = firstScalar(out.UserID, sub.UserID)
	out.UserIDCamel = firstScalar(out.UserIDCamel, sub.UserIDCamel)
	out.Nickname = firstText(out.Nickname, sub.Nickname)
	out.AccessToken = firstText(out.AccessToken, sub.AccessToken)
	out.RefreshToken = firstText(out.RefreshToken, sub.RefreshToken)
	out.Token = firstText(out.Token, sub.Token)
	out.At = firstText(out.At, sub.At)
	out.Rt = firstText(out.Rt, sub.Rt)
	out.Ck = firstText(out.Ck, sub.Ck)
	out.Cookie = firstText(out.Cookie, sub.Cookie)
	out.XhxToken = firstText(out.XhxToken, sub.XhxToken)
	out.SessionID = firstText(out.SessionID, sub.SessionID)
	out.DeviceID = firstText(out.DeviceID, sub.DeviceID)
	if out.ExpiresAt == nil {
		out.ExpiresAt = sub.ExpiresAt
	}
	if out.Points == nil {
		out.Points = sub.Points
	}
	if out.UserInfo == nil {
		out.UserInfo = sub.UserInfo
	}
	return out
}

// firstScalar 返回第一个非空的标量（数字/字符串）的字符串形式。
func firstScalar(values ...any) string {
	for _, v := range values {
		if s := jsonScalarString(v); s != "" {
			return s
		}
	}
	return ""
}

// firstText 返回第一个非空（去空白）的字符串。
func firstText(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// millisOfValue 把数字/数字字符串/RFC3339 归一成毫秒时间戳（0 = 没有）。
func millisOfValue(v any) int64 {
	switch t := v.(type) {
	case float64:
		return normalizeMillis(int64(t))
	case int64:
		return normalizeMillis(t)
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return normalizeMillis(n)
		}
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0
		}
		if n, err := json.Number(s).Int64(); err == nil {
			return normalizeMillis(n)
		}
		if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return ts.UnixMilli()
		}
	}
	return 0
}

// jsonScalarString 把 JSON 里的数字/字符串/布尔归一成字符串（owner_id 这类可能是 123 或 "123"）。
func jsonScalarString(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	}
	return ""
}

// normalizeMillis 把十位秒换成毫秒。
func normalizeMillis(v int64) int64 {
	if v <= 0 {
		return 0
	}
	if v < 100_000_000_000 {
		return v * 1000
	}
	return v
}

// jsonImportSummary 导入结果汇总。
type jsonImportSummary struct {
	Imported int      `json:"imported"`
	Skipped  int      `json:"skipped"`
	Failed   int      `json:"failed"`
	Errors   []string `json:"errors,omitempty"`
	UIDs     []string `json:"uids,omitempty"`
}

// parseExportBundle 解析一次 JSON 导入的请求体：支持单对象、数组、包对象（accounts/items）、
// 以及换行分隔的多份 JSON（整批粘贴）。
func parseExportBundle(raw []byte) ([]*parsedExport, *parseErrors, error) {
	trim := strings.TrimSpace(string(raw))
	if trim == "" {
		return nil, nil, errors.New("请求体为空")
	}
	var list []json.RawMessage
	switch {
	case strings.HasPrefix(trim, "["):
		if err := json.Unmarshal([]byte(trim), &list); err != nil {
			return nil, nil, fmt.Errorf("JSON 数组解析失败: %w", err)
		}
	case strings.HasPrefix(trim, "{"):
		var probe struct {
			Accounts []json.RawMessage `json:"accounts"`
			Items    []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal([]byte(trim), &probe); err == nil && (len(probe.Accounts) > 0 || len(probe.Items) > 0) {
			list = append(probe.Accounts, probe.Items...)
		} else {
			list = []json.RawMessage{json.RawMessage(trim)}
		}
	default:
		// 换行分隔的多份 JSON：逐行当一份对象解析。
		for _, line := range strings.Split(trim, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if !json.Valid([]byte(line)) {
				return nil, nil, errors.New("请求体不是合法 JSON 或 JSON 数组")
			}
			list = append(list, json.RawMessage(line))
		}
	}
	if len(list) == 0 {
		return nil, nil, errors.New("没有可导入的账号 JSON")
	}
	pe := &parseErrors{}
	out := make([]*parsedExport, 0, len(list))
	for i, item := range list {
		e, err := parseExportJSON(item)
		if err != nil {
			pe.add(fmt.Sprintf("第 %d 份: %v", i+1, err))
			continue
		}
		out = append(out, e)
	}
	if len(out) == 0 {
		return nil, pe, fmt.Errorf("没有可导入的账号: %s", pe.String())
	}
	return out, pe, nil
}

// parseErrors 收集解析失败的条目（部分失败照常导入其余）。
type parseErrors struct{ list []string }

func (p *parseErrors) add(s string)    { p.list = append(p.list, s) }
func (p *parseErrors) String() string  { return strings.Join(p.list, "; ") }
func (p *parseErrors) count() int      { return len(p.list) }
func (p *parseErrors) items() []string { return p.list }

// jsonImport 导入账号导出 JSON：body 是单份对象 / 数组 / {"accounts":[…]} / 换行分隔多份。
//
// POST /panel/api/accounts/json-import
// 返回 {ok, imported, failed, skipped, uids, errors}。
func (p *Panel) jsonImport(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "读取请求体失败")
		return
	}
	items, pe, err := parseExportBundle(raw)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// 同一批导出的 phone→invite_code 映射：用来把 extra.invite.invited_by（手机号）翻成邀请码。
	phoneToCode := map[string]string{}
	for _, e := range items {
		if e.Phone != "" && e.Archive.InviteCode != "" {
			phoneToCode[e.Phone] = e.Archive.InviteCode
		}
	}
	sum := jsonImportSummary{}
	if pe.count() > 0 {
		sum.Failed += pe.count()
		sum.Errors = append(sum.Errors, pe.items()...)
	}
	for _, e := range items {
		// 邀请归因：used_code 优先；否则用邀请人手机号查同批映射。
		invitedBy := e.InvitedBy
		if invitedBy == "" && e.InvitedByPhone != "" {
			invitedBy = phoneToCode[e.InvitedByPhone]
		}
		outcome, ierr := p.importOneExport(e, invitedBy)
		if ierr != nil {
			sum.Failed++
			sum.Errors = append(sum.Errors, e.UID+"："+ierr.Error())
			log.Printf("json-import: 导入失败 uid=%s: %v", e.UID, ierr)
			continue
		}
		if outcome == "skipped" {
			sum.Skipped++
			continue
		}
		sum.Imported++
		sum.UIDs = append(sum.UIDs, e.UID)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "imported": sum.Imported, "failed": sum.Failed, "skipped": sum.Skipped,
		"uids": sum.UIDs, "errors": sum.Errors,
	})
}

// importOneExport 把一份解析好的导出账号落盘并入池：不覆盖盘中更晚到期的凭证。
// 返回 "imported" / "skipped"。
func (p *Panel) importOneExport(e *parsedExport, invitedBy string) (string, error) {
	// 盘中已有同 uid 且到期更晚（且未过期）→ 跳过，不拿旧导出覆盖新票（同 import 的口径）。
	if credentialOnDiskNewer(p.cfg.AuthDir, e.UID, e.ExpiresAt/1000) {
		log.Printf("json-import: 跳过 uid=%s（盘中已有更新的凭证）", e.UID)
		return "skipped", nil
	}
	a := &auth.Auth{Data: auth.Data{
		AccessToken:  e.Access,
		RefreshToken: e.Refresh,
		ExpiresAt:    e.ExpiresAt,
		UID:          e.UID,
		Nickname:     e.Nickname,
		Phone:        e.Phone,
		NationCode:   e.Nation,
		InvitedBy:    invitedBy,
		DeviceID:     e.DeviceID,
		Password:     e.Password,
	}}
	a.SetExportArchive(e.Archive)
	if a.PasswordStatus == "" && e.Password != "" {
		a.PasswordStatus = "set"
	}
	// 导出明确说礼包已领（extra.desktop_onboarding.*.granted）→ 写上终态，
	// 免得入池后调度器再去上游问一遍（那会多打请求，且上游已回「已领过」）。
	if g, m := exportGrantsDone(e); g || m {
		today := time.Now().In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
		if g {
			a.DesktopGranted = true
			a.DesktopGrantAt = today
		}
		if m {
			a.MobileGranted = true
			a.MobileGrantAt = today
		}
	}
	// 导出已带全部资料（密码 / 礼包终态 / 积分快照），跳过入池钩子：
	// 不再异步设密码（会顶掉导出里的原密码），不再问上游领礼包（会冲掉导出的终态）。
	uid, _, err := p.saveAccountOpts(a, saveAccountOpts{skipAutoPassword: true, skipNewcomerGrant: true})
	if err != nil {
		return "", err
	}
	if uid == "" {
		uid = a.UID
	}
	// 积分快照写进池状态：面板立刻显示「9xxx 分」而不是 0（不等每小时一轮的余额刷新）。
	p.seedBalanceFromExport(a)
	log.Printf("panel: JSON 导出入池 uid=%s phone=%s expire=%s", a.UID, a.Phone,
		time.Unix(a.ExpiresAtValue()/1000, 0).Format("2006-01-02"))
	return "imported", nil
}

// exportGrantsDone 导出里是否已确认领过桌面端/移动端新手礼包
// （extra.desktop_onboarding.desktop.granted / mobile.granted）。
func exportGrantsDone(e *parsedExport) (desktop, mobile bool) {
	return e.DesktopGranted, e.MobileGranted
}

// seedBalanceFromExport 把导出里的积分快照写进池状态（只填补「还没有任何余额快照」的号，
// 不覆盖已有快照：已有快照更完整——带每日/到期）。值来自导出 points.*。
func (p *Panel) seedBalanceFromExport(a *auth.Auth) {
	if a.AvailablePoints == 0 && a.RewardPoints == 0 && a.TopupPoints == 0 && a.MonthlyPoints == 0 {
		return
	}
	snap := a.Snapshot()
	if st, ok := p.cfg.Pool.Status(snap.UID); ok && st.CreditsKnown {
		return
	}
	remain := snap.AvailablePoints
	total := snap.AvailablePoints
	if remain == 0 {
		remain = snap.RewardPoints
		total = remain
	}
	p.cfg.Pool.SetBalance(snap.UID, pool.Balance{
		Unit: "credit", Remain: remain, Total: total,
		Monthly: snap.MonthlyPoints, Reward: snap.RewardPoints, Topup: snap.TopupPoints,
		Chargeable: remain, ChargeableKnown: true,
		BucketsExact: true,
		TopupFrozen:  snap.TopupFrozenExport, EnterpriseReserved: snap.EnterpriseReserved,
		ExtrasKnown: true,
		OwnerType:   snap.OwnerType, OwnerID: snap.OwnerID,
	}, 0)
}
