// Package auth 解析小浣熊账号凭证：磁盘形态、原子写回与目录扫描。
//
// 一个账号一个 JSON（auths/<uid>.json，0600）：
//
//	{"access_token":"eyJ…","refresh_token":"eyJ…","expires_at":1792369369000,
//	 "uid":"…","nickname":"小浣熊-1","credit":1234}
//
// access/refresh 都是上游直给的 JWT；上行每次续期都会轮换 refresh_token，
// 所以新票**必须**落盘才算真到手（见 SaveAtomic）。
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// tmpSeq 让同一个账号文件的临时名在进程内唯一（见 SaveAtomic）。
var tmpSeq atomic.Uint64

// 地区常量保留（面板/日志/模型表沿用），小浣熊只有国内一个站点。
const (
	RealmCN     = "cn"
	RealmGlobal = "cn"
	RealmIntl   = "cn"
)

// MaxTokenLength 是 token 字段长度上限（与上游客户端同一口径）。
const MaxTokenLength = 8192

// Auth 归一化后的账号凭证。
//
// 并发模型：mu 保护可变字段（AccessToken/RefreshToken/ExpiresAt/Credit），
// 写路径（upstream 续期）持写锁整段执行，读路径持读锁取快照。
type Auth struct {
	Data
	mu       sync.RWMutex
	FilePath string `json:"-"`
	// 一次性新手礼包的「上次问询日期」放在 Data 里持久化（DesktopGrantAt /
	// MobileGrantAt）。原来的进程内标记在每次重启后清零——36 个号 × 每次重启
	// 一轮 grant，短时间几十上百次重复请求正是上游网关风控（X-TT-System-Error: 3）
	// 的来源。按**日期**落盘：同一天不重复问，次日允许再试，不会永久锁死。
}

// Data 是可序列化字段（不含锁与路径，避免拷锁）。
type Data struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitempty"` // Unix 毫秒；0 = 未知
	UID          string `json:"uid"`
	Nickname     string `json:"nickname,omitempty"`
	Email        string `json:"email,omitempty"`
	// Phone / NationCode 来自 /auth/v1/user_info（authorization 用 access_token 即可）。
	// 授权码/浏览器授权入池的号没有 loginid，只有 7 位 uid 和上游随机昵称，靠手机号
	// 才能在面板里认出是哪个号；补全后随账号文件一起落盘。
	Phone      string `json:"phone,omitempty"`
	NationCode string `json:"nation_code,omitempty"`
	// InvitedBy 注册时绑定的邀请码（user_info 的 registration_attribution.invite_code）。
	// 只有注册那一刻有效，之后没有补绑接口；空 = 该号注册时未绑定邀请。
	InvitedBy string `json:"invited_by,omitempty"`
	// DeviceID 是该账号在小浣熊客户端里的**专属设备标识**（desktop-device-identity.json
	// 的 clientDeviceId）。上游按「设备」绑定活跃会话：同一设备 ID 同时只能有一个账号
	// 在线，用同一设备切号会把前一个账号顶下线（实测 2026-12-13 确认）。
	// 所以每个账号必须独占一个 UUID，**生成后永久固定、绝不复用**。
	// 空 = 尚未分配（首次使用时生成并回写）。
	DeviceID string `json:"device_id,omitempty"`

	// Password 是该账号的 IAM 登录密码（2026-12-19 起）。上游登录态已换成 IAM JWT
	// （30 天固定有效期、无 refresh）；旧 /refresh 对 IAM token 是空操作。上游支持
	// 「手机号 + 密码」登录直接换新票（无需短信码/滑块），所以把密码随凭证一起落盘，
	// 到期前自动密码登录续期。空 = 未保存（只能人工重登）。
	Password string `json:"password,omitempty"`

	// PasswordPending 非空 = 上游已经改过密码但还没换到新票（改密成功 → 新密码登录失败
	// 的中间态）。这时旧 token 已因改密被上游吊销，旧 Password 也失效，下一次续期/重试
	// 必须用这个新密码登录。换票成功后清空（Password 写新值）；旧密码登录成功也清空。
	PasswordPending string `json:"password_pending,omitempty"`

	// PasswordMismatch 非空 = 最近一次用保存的密码登录，上游返回的是另一个账号
	// （同一个手机号换了号/凭证串号），旧凭证未被覆盖。记录原因与时间，面板密码列
	// 据此标红提示，并引导用户重新填写密码。成功密码登录后清空。
	PasswordMismatch   string `json:"password_mismatch,omitempty"`
	PasswordMismatchAt string `json:"password_mismatch_at,omitempty"`

	// 额度是最近一次查询的快照（面板展示用），随账号文件一起持久化。
	Credit   int64  `json:"credit"`
	CreditAt string `json:"credit_at,omitempty"`

	// 今日每日积分领取状态（setting_info.daily_point_claim；claims_at 当天有效）。
	ClaimedToday bool `json:"claimed_today,omitempty"`
	Claimable    bool `json:"claimable,omitempty"`
	ClaimKnown   bool `json:"claim_known,omitempty"`
	// ClaimsAt 最近一次从 setting_info.daily_point_claim 刷新每日积分领取状态的日期（YYYY-MM-DD）。
	// 跨天后 claim_known 视为过期（面板会重新查）。
	ClaimsAt string `json:"claims_at,omitempty"`

	// 一次性新手礼包上次问询的日期（YYYY-MM-DD）与「已确认领到」标记。
	// 日期只用于自动轮次的限频；Granted 才是真的终态（只有上游 granted=true 才置位）。
	// 之前把「问过一次 false」当终态，导致上游延迟结算的号当天再也领不到。
	DesktopGrantAt string `json:"desktop_grant_at,omitempty"`
	MobileGrantAt  string `json:"mobile_grant_at,omitempty"`
	DesktopGranted bool   `json:"desktop_granted,omitempty"`
	MobileGranted  bool   `json:"mobile_granted,omitempty"`

	// ── 导出档案（2026-12-20 起）：账号 JSON 导出里的资料字段。
	// 这些字段不影响请求与续期，只是「把导出的有用信息原样留住」：注册资料、
	// 会话 ID、导出时点的积分快照、邀请归因、以及一份原样备份。
	// 全部 omitempty：老账号文件没有这些键，解析/落盘后形状不变。
	RegisterTime   string `json:"register_time,omitempty"`   // 上游注册时间（RFC3339）
	LoginAt        string `json:"login_at,omitempty"`        // 最近一次登录时间（RFC3339）
	SessionID      string `json:"session_id,omitempty"`      // 导出时的会话 ID（ses-…）
	OfficeIdentity string `json:"office_identity,omitempty"` // 导出档案里的账号身份（personal / enterprise）
	OfficeOrgName  string `json:"office_org_name,omitempty"`
	OfficeOrgRole  string `json:"office_org_role,omitempty"`
	// InvitedByPhone 邀请归因里的邀请人手机号（导出 extra.invite.invited_by）。
	// 与 InvitedBy（邀请码）不是一回事：邀请码是「谁邀请了我」，邀请人手机号是更可读的线索。
	InvitedByPhone string `json:"invited_by_phone,omitempty"`
	// 导出时点的积分快照（导出文件 points.*）。
	AvailablePoints       int64  `json:"available_points,omitempty"`
	RewardPoints          int64  `json:"reward_points,omitempty"`
	TopupPoints           int64  `json:"topup_points,omitempty"`
	MonthlyPoints         int64  `json:"monthly_points,omitempty"`
	EnterpriseTopupPoints int64  `json:"enterprise_topup_points,omitempty"`
	TopupFrozenExport     bool   `json:"topup_frozen_export,omitempty"`
	EnterpriseReserved    bool   `json:"enterprise_reserved,omitempty"`
	OwnerType             string `json:"owner_type,omitempty"`
	OwnerID               string `json:"owner_id,omitempty"`
	// 导出里账号的平台用户 ID（user_info.platform_user_id / userId，pu-…）与资格标记。
	PlatformUserID     string `json:"platform_user_id,omitempty"`
	PasswordStatus     string `json:"password_status,omitempty"`
	UserStatus         string `json:"user_status,omitempty"`
	UserCreatedAt      string `json:"user_created_at,omitempty"`
	UserLastLoginAt    string `json:"user_last_login_at,omitempty"`
	EmailVerified      bool   `json:"email_verified,omitempty"`
	WechatBound        bool   `json:"wechat_bound,omitempty"`
	ExportSource       string `json:"export_source,omitempty"`
	ExpectedPoints     int64  `json:"expected_points,omitempty"`
	DesktopGrantExpire string `json:"desktop_grant_expire,omitempty"`
	MobileGrantExpire  string `json:"mobile_grant_expire,omitempty"`
	ModelHealthHealthy *bool  `json:"model_health_healthy,omitempty"`
	// InviteCode 该账号自己的邀请码（导出 extra.invite.invite_code；与 /tasks 拉到的同义）。
	InviteCode string `json:"invite_code,omitempty"`
	// ExportInvites 导出时已有的被邀请人记录（extra.invites，原样保存）。
	ExportInvites []ExportInvite `json:"export_invites,omitempty"`
	// ExportRaw 整份导出 JSON 的原样副本（无损兜底：字段再变也不丢信息）。
	ExportRaw json.RawMessage `json:"export_raw,omitempty"`
}

// ExportInvite 导出档案里的一条被邀请人记录。
type ExportInvite struct {
	Phone  string `json:"phone,omitempty"`
	At     string `json:"at,omitempty"`
	Points int64  `json:"points,omitempty"`
}

// Lock / Unlock / RLock / RUnlock 供其他包在改写字段期间加锁。
func (a *Auth) Lock()    { a.mu.Lock() }
func (a *Auth) Unlock()  { a.mu.Unlock() }
func (a *Auth) RLock()   { a.mu.RLock() }
func (a *Auth) RUnlock() { a.mu.RUnlock() }

// JWT 返回当前 access token 的读锁快照。
func (a *Auth) JWT() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.AccessToken
}

// RefreshTokenValue 返回当前刷新串的读锁快照。
func (a *Auth) RefreshTokenValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.RefreshToken
}

// ExpiresAtValue 读 access token 到期时刻（Unix 毫秒）。
func (a *Auth) ExpiresAtValue() int64 {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.ExpiresAt
}

// SetDeviceID 写入设备标识（生成后应永久固定，调用方负责 SaveAtomic）。
func (a *Auth) SetDeviceID(id string) {
	a.mu.Lock()
	a.DeviceID = id
	a.mu.Unlock()
}

// SetDeviceIDAndSave 写入设备标识并立即落盘。
func (a *Auth) SetDeviceIDAndSave(id string) error {
	a.SetDeviceID(id)
	return a.SaveAtomic()
}

// DeviceIDValue 读该账号的小浣熊专属设备标识（空 = 未分配）。
func (a *Auth) DeviceIDValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.DeviceID
}

// PasswordValue 返回保存的 IAM 登录密码（空 = 未保存）。
func (a *Auth) PasswordValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.Password
}

// PasswordPendingValue 返回「上游已改密但未换票」的待生效新密码（空 = 无中间态）。
func (a *Auth) PasswordPendingValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.PasswordPending
}

// SetPasswordPending 记录改密成功后的新密码（调用方随后 SaveAtomic）。
func (a *Auth) SetPasswordPending(pw string) {
	a.mu.Lock()
	a.PasswordPending = strings.TrimSpace(pw)
	a.mu.Unlock()
}

// ClearPasswordPending 清空待生效密码（换票成功或旧密码登录成功）。
func (a *Auth) ClearPasswordPending() {
	a.mu.Lock()
	a.PasswordPending = ""
	a.mu.Unlock()
}

// SetPasswordValue 记录 IAM 登录密码（调用方随后 SaveAtomic）。
func (a *Auth) SetPasswordValue(pw string) {
	a.mu.Lock()
	a.Password = strings.TrimSpace(pw)
	a.mu.Unlock()
}

// PasswordMismatchInfo 返回密码登录返回不同账号的记录（原因、Unix 毫秒时间）；空 = 无异常。
func (a *Auth) PasswordMismatchInfo() (string, int64) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	var at int64
	if a.PasswordMismatchAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, a.PasswordMismatchAt); err == nil {
			at = t.UnixMilli()
		}
	}
	return a.PasswordMismatch, at
}

// SetPasswordMismatch 记录「密码登录返回了不同账号」（调用方随后 SaveAtomic）。
func (a *Auth) SetPasswordMismatch(reason string) {
	a.mu.Lock()
	a.PasswordMismatch = strings.TrimSpace(reason)
	a.PasswordMismatchAt = time.Now().UTC().Format(time.RFC3339)
	a.mu.Unlock()
}

// ClearPasswordMismatch 清空异常记录（调用方随后 SaveAtomic）。
func (a *Auth) ClearPasswordMismatch() {
	a.mu.Lock()
	a.PasswordMismatch = ""
	a.PasswordMismatchAt = ""
	a.mu.Unlock()
}

// IdentityIDs 返回该账号已知的「身份 id」集合：本地 uid + 导出档案里的平台 UUID。
// 一个人有两套 id——旧数字 uid（/user_info 的 data.id，如 8741899）与平台 UUID
// （pu-…，IAM JWT 的 sub；导出 JSON 导入的账号本地 uid 就是它）。比较「是不是同一个人」
// 必须交叉比对两套 id，不能只比一个字段。
func (a *Auth) IdentityIDs() []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return compactIDs(a.UID, a.PlatformUserID)
}

// SameAccount 判断密码登录返回的 fresh 与本地账号 a 是不是同一个人。
// 本地 id 集合 × fresh 的 id 集合（UID + PlatformUserID，来自 /user_info 的 id 与
// 新票 JWT 的 sub）任一相同即同一人；上游一个 id 都没给时放行（没法判串号，与旧口径一致）；
// 本地没有任何 id 时也放行。两套 id 都对不上 = 真串号，返回 false。
func (a *Auth) SameAccount(fresh *Auth) bool {
	local := a.IdentityIDs()
	if fresh == nil {
		return false
	}
	remote := fresh.IdentityIDs()
	if len(remote) == 0 || len(local) == 0 {
		return true
	}
	for _, l := range local {
		for _, r := range remote {
			if l == r {
				return true
			}
		}
	}
	return false
}

// compactIDs 去空白、去空串，保持顺序。
func compactIDs(ids ...string) []string {
	out := make([]string, 0, len(ids))
	for _, s := range ids {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// InheritCredentialsFrom 重新登录（同 uid 再次入池）时从旧凭证继承持久化字段：
// 新换到的票据本身不带密码/手机号/设备 ID/邀请码等，直接覆盖写盘会把它们冲掉。
// 只继承「新凭证里缺失」的字段（新凭证明确带来的值优先）。
func (a *Auth) InheritCredentialsFrom(old *Auth) {
	if old == nil {
		return
	}
	oldPw := old.PasswordValue()
	oldPhone, oldNation := old.PhoneValue()
	oldDevice := old.DeviceIDValue()
	oldInvited := old.InvitedByValue()
	oldSnap := old.Snapshot()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Password == "" && oldPw != "" {
		a.Password = oldPw
	}
	if a.PasswordMismatch == "" && oldSnap.PasswordMismatch != "" {
		a.PasswordMismatch, a.PasswordMismatchAt = oldSnap.PasswordMismatch, oldSnap.PasswordMismatchAt
	}
	if a.PasswordPending == "" && oldSnap.PasswordPending != "" {
		a.PasswordPending = oldSnap.PasswordPending
	}
	if a.Phone == "" && oldPhone != "" {
		a.Phone, a.NationCode = oldPhone, oldNation
	}
	if a.DeviceID == "" && oldDevice != "" {
		a.DeviceID = oldDevice
	}
	if a.InvitedBy == "" && oldInvited != "" {
		a.InvitedBy = oldInvited
	}
	// 导出档案字段（注册资料 / 积分快照 / 原始导出）同样从旧凭证继承，避免重登后丢失。
	if a.RegisterTime == "" {
		a.RegisterTime = oldSnap.RegisterTime
	}
	if a.LoginAt == "" {
		a.LoginAt = oldSnap.LoginAt
	}
	if a.SessionID == "" {
		a.SessionID = oldSnap.SessionID
	}
	if a.OfficeIdentity == "" {
		a.OfficeIdentity = oldSnap.OfficeIdentity
	}
	if a.OfficeOrgName == "" {
		a.OfficeOrgName = oldSnap.OfficeOrgName
	}
	if a.OfficeOrgRole == "" {
		a.OfficeOrgRole = oldSnap.OfficeOrgRole
	}
	if a.InvitedByPhone == "" {
		a.InvitedByPhone = oldSnap.InvitedByPhone
	}
	if a.AvailablePoints == 0 {
		a.AvailablePoints = oldSnap.AvailablePoints
	}
	if a.RewardPoints == 0 {
		a.RewardPoints = oldSnap.RewardPoints
	}
	if a.TopupPoints == 0 {
		a.TopupPoints = oldSnap.TopupPoints
	}
	if a.MonthlyPoints == 0 {
		a.MonthlyPoints = oldSnap.MonthlyPoints
	}
	if a.EnterpriseTopupPoints == 0 {
		a.EnterpriseTopupPoints = oldSnap.EnterpriseTopupPoints
	}
	if !a.TopupFrozenExport {
		a.TopupFrozenExport = oldSnap.TopupFrozenExport
	}
	if !a.EnterpriseReserved {
		a.EnterpriseReserved = oldSnap.EnterpriseReserved
	}
	if a.OwnerType == "" {
		a.OwnerType = oldSnap.OwnerType
	}
	if a.OwnerID == "" {
		a.OwnerID = oldSnap.OwnerID
	}
	if a.PlatformUserID == "" {
		a.PlatformUserID = oldSnap.PlatformUserID
	}
	if a.PasswordStatus == "" {
		a.PasswordStatus = oldSnap.PasswordStatus
	}
	if a.UserStatus == "" {
		a.UserStatus = oldSnap.UserStatus
	}
	if a.UserCreatedAt == "" {
		a.UserCreatedAt = oldSnap.UserCreatedAt
	}
	if a.UserLastLoginAt == "" {
		a.UserLastLoginAt = oldSnap.UserLastLoginAt
	}
	if !a.EmailVerified {
		a.EmailVerified = oldSnap.EmailVerified
	}
	if !a.WechatBound {
		a.WechatBound = oldSnap.WechatBound
	}
	if a.ExportSource == "" {
		a.ExportSource = oldSnap.ExportSource
	}
	if a.ExpectedPoints == 0 {
		a.ExpectedPoints = oldSnap.ExpectedPoints
	}
	if a.DesktopGrantExpire == "" {
		a.DesktopGrantExpire = oldSnap.DesktopGrantExpire
	}
	if a.MobileGrantExpire == "" {
		a.MobileGrantExpire = oldSnap.MobileGrantExpire
	}
	if a.ModelHealthHealthy == nil && oldSnap.ModelHealthHealthy != nil {
		v := *oldSnap.ModelHealthHealthy
		a.ModelHealthHealthy = &v
	}
	if a.InviteCode == "" {
		a.InviteCode = oldSnap.InviteCode
	}
	if len(a.ExportInvites) == 0 && len(oldSnap.ExportInvites) > 0 {
		a.ExportInvites = append([]ExportInvite(nil), oldSnap.ExportInvites...)
	}
	if len(a.ExportRaw) == 0 && len(oldSnap.ExportRaw) > 0 {
		a.ExportRaw = append(json.RawMessage(nil), oldSnap.ExportRaw...)
	}
}

// EnsureDeviceID 返回该账号的设备标识；没有就生成一个 UUID4 并落盘。
//
// 必须保证「一账号一设备、生成后永不更换」：上游按设备绑定活跃会话，
// 两个账号共用同一设备 ID 会互相顶号（实测 2026-12-13）。
// 返回 (id, changed)；changed=true 时调用方必须 SaveAtomic 持久化。
func (a *Auth) EnsureDeviceID() (string, bool, error) {
	a.mu.Lock()
	if a.DeviceID != "" {
		id := a.DeviceID
		a.mu.Unlock()
		return id, false, nil
	}
	id, err := NewDeviceID()
	if err != nil {
		a.mu.Unlock()
		return "", false, err
	}
	a.DeviceID = id
	a.mu.Unlock()
	return id, true, nil
}

// NewDeviceID 生成 UUID4（与官方客户端 desktop-device-identity.json 的
// clientDeviceId 同形）。
func NewDeviceID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// Realm 返回地区标识；小浣熊只有国内站，恒 "cn"。
func (a *Auth) Realm() string { return RealmCN }

// CanRefresh 报告是否有刷新凭证。
func (a *Auth) CanRefresh() bool { return a.RefreshTokenValue() != "" }

// NeedsRefresh 报告 token 是否将在 within 内过期（无 expiry = 不主动刷，等 401 再刷）。
func (a *Auth) NeedsRefresh(within time.Duration) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.NeedsRefreshLocked(within)
}

// NeedsRefreshLocked 是 NeedsRefresh 的持锁内部版本。
func (a *Auth) NeedsRefreshLocked(within time.Duration) bool {
	if a.ExpiresAt <= 0 || a.RefreshToken == "" {
		return false
	}
	return time.Now().Add(within).UnixMilli() >= a.ExpiresAt
}

// SetTokens 写入一组新凭证（调用方随后负责 SaveAtomic）。
func (a *Auth) SetTokens(access, refresh string, expiresAtMs int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if access != "" {
		a.AccessToken = stripBearer(access)
		a.ExpiresAt = expiresAtMs
		if a.ExpiresAt == 0 {
			a.ExpiresAt = JWTExpiry(a.AccessToken)
		}
	}
	if refresh != "" {
		a.RefreshToken = stripBearer(refresh)
	}
}

// SetCredit 记录额度快照。
func (a *Auth) SetCredit(credit int64) {
	a.mu.Lock()
	a.Credit = credit
	a.CreditAt = time.Now().Format(time.RFC3339)
	a.mu.Unlock()
}

// ClaimKnownToday 报告每日积分领取状态是否已知且为今天观测的。
func (a *Auth) ClaimKnownToday() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.ClaimKnown && a.ClaimsAt == grantToday()
}

// SetClaimState 记录一次从 setting_info.daily_point_claim 得到的领取状态（调用方随后 SaveAtomic）。
func (a *Auth) SetClaimState(claimed, claimable bool) {
	a.mu.Lock()
	a.ClaimedToday = claimed
	a.Claimable = claimable
	a.ClaimKnown = true
	a.ClaimsAt = grantToday()
	a.mu.Unlock()
}

// grantToday 返回东八区今天的日期串（与上游每日积分发放日同口径）。
func grantToday() string {
	// 与上游「今天」同口径：固定东八区（进程时区可能是 UTC，不能依赖本地 TZ）。
	return time.Now().In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
}

// PhoneValue 返回绑定手机号与区号（读锁快照）。
func (a *Auth) PhoneValue() (phone, nation string) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.Phone, a.NationCode
}

// SetPhone 写入手机号与区号（调用方负责 SaveAtomic 落盘）。
func (a *Auth) SetPhone(phone, nation string) {
	a.mu.Lock()
	a.Phone, a.NationCode = phone, nation
	a.mu.Unlock()
}

// InvitedByValue 返回注册时绑定的邀请码（空 = 未绑定）。
func (a *Auth) InvitedByValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.InvitedBy
}

// OwnerIDValue 返回导出档案里记录的余额归属 owner_id（空 = 未知）。
func (a *Auth) OwnerIDValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.OwnerID
}

// InvitedByPhoneValue 返回导出档案里记录的邀请人手机号（空 = 未知）。
func (a *Auth) InvitedByPhoneValue() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.InvitedByPhone
}

// SetInvitedBy 写入注册归因的邀请码（调用方负责 SaveAtomic 落盘）。
func (a *Auth) SetInvitedBy(code string) {
	a.mu.Lock()
	a.InvitedBy = code
	a.mu.Unlock()
}

// DesktopGrantDone 是否已经不必再问桌面端礼包：
// 真的领到过（Granted）或今天已经问过（At==今天）。
// 「今天问过但没领到」只是限频，不代表终态——手动领取会 ResetGrantMarks 后重问。
func (a *Auth) DesktopGrantDone() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.DesktopGranted || a.DesktopGrantAt == grantToday()
}

// MarkDesktopGrantDone 记下本次问询。granted=true 才是真正的终态；
// false 只记日期（当天自动轮次不再重复打，次日/手动操作仍可重试）。
func (a *Auth) MarkDesktopGrantDone(granted bool) {
	a.mu.Lock()
	a.DesktopGrantAt = grantToday()
	if granted {
		a.DesktopGranted = true
	}
	a.mu.Unlock()
}

// MobileGrantDone 手机端首登奖励是否已不必再问（同 DesktopGrantDone）。
func (a *Auth) MobileGrantDone() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.MobileGranted || a.MobileGrantAt == grantToday()
}

// MarkMobileGrantDone 记下本次问询；granted=true 才置终态。
func (a *Auth) MarkMobileGrantDone(granted bool) {
	a.mu.Lock()
	a.MobileGrantAt = grantToday()
	if granted {
		a.MobileGranted = true
	}
	a.mu.Unlock()
}

// ResetGrantMarks 抹掉两笔礼包的「已问过」记忆，让面板上的手动领取能真问一次上游。
// 给用户手动点「领新手礼包」用：进程内标记只是省一次幂等请求，不该拦下显式点击。
// ResetGrantMarks 清空礼包问询的日期与终态：供**用户显式操作**（面板领礼包、
// 手动领取）使用——点击的语义就是「现在就问上游」，不该被限频或旧终态挡住。
// 自动轮次不调用它，仍按日期/终态限频，避免把网关风控打出来。
func (a *Auth) ResetGrantMarks() {
	a.mu.Lock()
	a.DesktopGrantAt, a.MobileGrantAt = "", ""
	a.DesktopGranted, a.MobileGranted = false, false
	a.mu.Unlock()
}

// FileNameFor 给出账号文件的规范名。
func FileNameFor(uid string) string {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return "unknown.json"
	}
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		}
		return '_'
	}, uid)
	return safe + ".json"
}

// SaveAtomic 原子写回（临时文件 + rename，0600）。
//
// FilePath 为空 = 内存账号（测试/匿名凭证）：**直接跳过**，不再退到
// FileNameFor(UID) 写当前目录——那会在测试跑目录里留下 u-1.json 之类的垃圾，
// 之前就被 git add -A 误提交过。生产账号从 auths/ 加载或入池时都会设置 FilePath。
func (a *Auth) SaveAtomic() error {
	a.mu.Lock()
	path := a.FilePath
	snap := a.snapshotLocked()
	a.mu.Unlock()
	if path == "" {
		return nil
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	tmp := fmt.Sprintf("%s.%d-%d.tmp", path, os.Getpid(), tmpSeq.Add(1))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// snapshotLocked 返回可序列化副本（调用方持锁）。
func (a *Auth) snapshotLocked() Data {
	return Data{
		AccessToken:        a.AccessToken,
		RefreshToken:       a.RefreshToken,
		ExpiresAt:          a.ExpiresAt,
		UID:                a.UID,
		Nickname:           a.Nickname,
		Email:              a.Email,
		Phone:              a.Phone,
		NationCode:         a.NationCode,
		InvitedBy:          a.InvitedBy,
		DeviceID:           a.DeviceID,
		Password:           a.Password,
		PasswordPending:    a.PasswordPending,
		PasswordMismatch:   a.PasswordMismatch,
		PasswordMismatchAt: a.PasswordMismatchAt,
		Credit:             a.Credit,
		CreditAt:           a.CreditAt,
		DesktopGrantAt:     a.DesktopGrantAt,
		MobileGrantAt:      a.MobileGrantAt,
		DesktopGranted:     a.DesktopGranted,
		MobileGranted:      a.MobileGranted,
		ClaimedToday:       a.ClaimedToday,
		Claimable:          a.Claimable,
		ClaimKnown:         a.ClaimKnown,
		ClaimsAt:           a.ClaimsAt,

		RegisterTime:          a.RegisterTime,
		LoginAt:               a.LoginAt,
		SessionID:             a.SessionID,
		OfficeIdentity:        a.OfficeIdentity,
		OfficeOrgName:         a.OfficeOrgName,
		OfficeOrgRole:         a.OfficeOrgRole,
		InvitedByPhone:        a.InvitedByPhone,
		AvailablePoints:       a.AvailablePoints,
		RewardPoints:          a.RewardPoints,
		TopupPoints:           a.TopupPoints,
		MonthlyPoints:         a.MonthlyPoints,
		EnterpriseTopupPoints: a.EnterpriseTopupPoints,
		TopupFrozenExport:     a.TopupFrozenExport,
		EnterpriseReserved:    a.EnterpriseReserved,
		OwnerType:             a.OwnerType,
		OwnerID:               a.OwnerID,
		PlatformUserID:        a.PlatformUserID,
		PasswordStatus:        a.PasswordStatus,
		UserStatus:            a.UserStatus,
		UserCreatedAt:         a.UserCreatedAt,
		UserLastLoginAt:       a.UserLastLoginAt,
		EmailVerified:         a.EmailVerified,
		WechatBound:           a.WechatBound,
		ExportSource:          a.ExportSource,
		ExpectedPoints:        a.ExpectedPoints,
		DesktopGrantExpire:    a.DesktopGrantExpire,
		MobileGrantExpire:     a.MobileGrantExpire,
		ModelHealthHealthy:    a.ModelHealthHealthy,
		InviteCode:            a.InviteCode,
		ExportInvites:         a.ExportInvites,
		ExportRaw:             a.ExportRaw,
	}
}

// SetExportArchive 一次性写入导出档案字段（导入导出 JSON 时调用；调用方随后 SaveAtomic）。
// 指针字段（ModelHealthHealthy）原样拷贝，避免共享底层变量。
func (a *Auth) SetExportArchive(in Data) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if in.RegisterTime != "" {
		a.RegisterTime = in.RegisterTime
	}
	if in.LoginAt != "" {
		a.LoginAt = in.LoginAt
	}
	if in.SessionID != "" {
		a.SessionID = in.SessionID
	}
	if in.OfficeIdentity != "" {
		a.OfficeIdentity = in.OfficeIdentity
	}
	if in.OfficeOrgName != "" {
		a.OfficeOrgName = in.OfficeOrgName
	}
	if in.OfficeOrgRole != "" {
		a.OfficeOrgRole = in.OfficeOrgRole
	}
	if in.InvitedByPhone != "" {
		a.InvitedByPhone = in.InvitedByPhone
	}
	if in.AvailablePoints != 0 {
		a.AvailablePoints = in.AvailablePoints
	}
	if in.RewardPoints != 0 {
		a.RewardPoints = in.RewardPoints
	}
	if in.TopupPoints != 0 {
		a.TopupPoints = in.TopupPoints
	}
	if in.MonthlyPoints != 0 {
		a.MonthlyPoints = in.MonthlyPoints
	}
	if in.EnterpriseTopupPoints != 0 {
		a.EnterpriseTopupPoints = in.EnterpriseTopupPoints
	}
	if in.TopupFrozenExport {
		a.TopupFrozenExport = true
	}
	if in.EnterpriseReserved {
		a.EnterpriseReserved = true
	}
	if in.OwnerType != "" {
		a.OwnerType = in.OwnerType
	}
	if in.OwnerID != "" {
		a.OwnerID = in.OwnerID
	}
	if in.PlatformUserID != "" {
		a.PlatformUserID = in.PlatformUserID
	}
	if in.PasswordStatus != "" {
		a.PasswordStatus = in.PasswordStatus
	}
	if in.UserStatus != "" {
		a.UserStatus = in.UserStatus
	}
	if in.UserCreatedAt != "" {
		a.UserCreatedAt = in.UserCreatedAt
	}
	if in.UserLastLoginAt != "" {
		a.UserLastLoginAt = in.UserLastLoginAt
	}
	if in.EmailVerified {
		a.EmailVerified = true
	}
	if in.WechatBound {
		a.WechatBound = true
	}
	if in.ExportSource != "" {
		a.ExportSource = in.ExportSource
	}
	if in.ExpectedPoints != 0 {
		a.ExpectedPoints = in.ExpectedPoints
	}
	if in.DesktopGrantExpire != "" {
		a.DesktopGrantExpire = in.DesktopGrantExpire
	}
	if in.MobileGrantExpire != "" {
		a.MobileGrantExpire = in.MobileGrantExpire
	}
	if in.ModelHealthHealthy != nil {
		v := *in.ModelHealthHealthy
		a.ModelHealthHealthy = &v
	}
	if in.InviteCode != "" {
		a.InviteCode = in.InviteCode
	}
	if len(in.ExportInvites) > 0 {
		a.ExportInvites = append([]ExportInvite(nil), in.ExportInvites...)
	}
	if len(in.ExportRaw) > 0 {
		a.ExportRaw = append(json.RawMessage(nil), in.ExportRaw...)
	}
}

// Snapshot 返回读锁副本。
func (a *Auth) Snapshot() Data {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.snapshotLocked()
}

// Parse 解析一份账号 JSON（面板粘贴 / 磁盘文件 / 上游响应同形）。
// uid 优先取显式字段，其次从 access token 的 JWT 里解；都没有就用 token 哈希兜底。
func Parse(raw []byte) (*Auth, error) {
	// 这里必须覆盖 Data 的**全部**持久化字段：早先漏了 phone/invited_by/礼包标记，
	// 每次重启 LoadDir 都会把它们解析丢，随后任意一次 SaveAtomic 就把文件覆盖成没有
	// 这些字段——手机号「补完又消失」、礼包终态丢失后反复重问上游，都是这个原因。
	// ExpiresAt 仍用 any：兼容毫秒整数与字符串两种历史写法。
	var in struct {
		AccessToken     string `json:"access_token"`
		Token           string `json:"token"`
		RefreshToken    string `json:"refresh_token"`
		ExpiresAt       any    `json:"expires_at"`
		UID             string `json:"uid"`
		UserID          string `json:"user_id"`
		Nickname        string `json:"nickname"`
		Name            string `json:"name"`
		Email           string `json:"email"`
		Phone           string `json:"phone"`
		NationCode      string `json:"nation_code"`
		InvitedBy       string `json:"invited_by"`
		DeviceID        string `json:"device_id"`
		Password        string `json:"password"`
		PasswordPending string `json:"password_pending"`
		Credit          int64  `json:"credit"`
		CreditAt        string `json:"credit_at"`
		DesktopGrantAt  string `json:"desktop_grant_at"`
		MobileGrantAt   string `json:"mobile_grant_at"`
		DesktopGranted  bool   `json:"desktop_granted"`
		MobileGranted   bool   `json:"mobile_granted"`
		// 今日每日积分领取状态（setting_info.daily_point_claim，刷新时落盘）
		ClaimedToday bool   `json:"claimed_today"`
		Claimable    bool   `json:"claimable"`
		ClaimKnown   bool   `json:"claim_known"`
		ClaimsAt     string `json:"claims_at"`

		// 导出档案字段（见 Data 同名注释）。
		RegisterTime          string          `json:"register_time"`
		LoginAt               string          `json:"login_at"`
		SessionID             string          `json:"session_id"`
		OfficeIdentity        string          `json:"office_identity"`
		OfficeOrgName         string          `json:"office_org_name"`
		OfficeOrgRole         string          `json:"office_org_role"`
		InvitedByPhone        string          `json:"invited_by_phone"`
		AvailablePoints       int64           `json:"available_points"`
		RewardPoints          int64           `json:"reward_points"`
		TopupPoints           int64           `json:"topup_points"`
		MonthlyPoints         int64           `json:"monthly_points"`
		EnterpriseTopupPoints int64           `json:"enterprise_topup_points"`
		TopupFrozenExport     bool            `json:"topup_frozen_export"`
		EnterpriseReserved    bool            `json:"enterprise_reserved"`
		OwnerType             string          `json:"owner_type"`
		OwnerID               string          `json:"owner_id"`
		PlatformUserID        string          `json:"platform_user_id"`
		PasswordStatus        string          `json:"password_status"`
		UserStatus            string          `json:"user_status"`
		UserCreatedAt         string          `json:"user_created_at"`
		UserLastLoginAt       string          `json:"user_last_login_at"`
		EmailVerified         bool            `json:"email_verified"`
		WechatBound           bool            `json:"wechat_bound"`
		ExportSource          string          `json:"export_source"`
		ExpectedPoints        int64           `json:"expected_points"`
		DesktopGrantExpire    string          `json:"desktop_grant_expire"`
		MobileGrantExpire     string          `json:"mobile_grant_expire"`
		ModelHealthHealthy    *bool           `json:"model_health_healthy"`
		InviteCode            string          `json:"invite_code"`
		ExportInvites         []ExportInvite  `json:"export_invites"`
		ExportRaw             json.RawMessage `json:"export_raw"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("解析账号 JSON: %w", err)
	}
	access := stripBearer(firstNonEmpty(in.AccessToken, in.Token))
	if access == "" {
		return nil, errors.New("缺少 access_token")
	}
	if len(access) > MaxTokenLength {
		return nil, errors.New("access_token 过长")
	}
	a := &Auth{Data: Data{
		AccessToken:     access,
		RefreshToken:    stripBearer(in.RefreshToken),
		ExpiresAt:       millisOf(in.ExpiresAt),
		UID:             firstNonEmpty(in.UID, in.UserID),
		Nickname:        firstNonEmpty(in.Nickname, in.Name),
		Email:           in.Email,
		Phone:           in.Phone,
		NationCode:      in.NationCode,
		InvitedBy:       in.InvitedBy,
		DeviceID:        in.DeviceID,
		Password:        in.Password,
		PasswordPending: in.PasswordPending,
		Credit:          in.Credit,
		CreditAt:        in.CreditAt,
		DesktopGrantAt:  in.DesktopGrantAt,
		MobileGrantAt:   in.MobileGrantAt,
		DesktopGranted:  in.DesktopGranted,
		MobileGranted:   in.MobileGranted,
		ClaimedToday:    in.ClaimedToday,
		Claimable:       in.Claimable,
		ClaimKnown:      in.ClaimKnown,
		ClaimsAt:        in.ClaimsAt,

		RegisterTime:          in.RegisterTime,
		LoginAt:               in.LoginAt,
		SessionID:             in.SessionID,
		OfficeIdentity:        in.OfficeIdentity,
		OfficeOrgName:         in.OfficeOrgName,
		OfficeOrgRole:         in.OfficeOrgRole,
		InvitedByPhone:        in.InvitedByPhone,
		AvailablePoints:       in.AvailablePoints,
		RewardPoints:          in.RewardPoints,
		TopupPoints:           in.TopupPoints,
		MonthlyPoints:         in.MonthlyPoints,
		EnterpriseTopupPoints: in.EnterpriseTopupPoints,
		TopupFrozenExport:     in.TopupFrozenExport,
		EnterpriseReserved:    in.EnterpriseReserved,
		OwnerType:             in.OwnerType,
		OwnerID:               in.OwnerID,
		PlatformUserID:        in.PlatformUserID,
		PasswordStatus:        in.PasswordStatus,
		UserStatus:            in.UserStatus,
		UserCreatedAt:         in.UserCreatedAt,
		UserLastLoginAt:       in.UserLastLoginAt,
		EmailVerified:         in.EmailVerified,
		WechatBound:           in.WechatBound,
		ExportSource:          in.ExportSource,
		ExpectedPoints:        in.ExpectedPoints,
		DesktopGrantExpire:    in.DesktopGrantExpire,
		MobileGrantExpire:     in.MobileGrantExpire,
		ModelHealthHealthy:    in.ModelHealthHealthy,
		InviteCode:            in.InviteCode,
		ExportInvites:         in.ExportInvites,
		ExportRaw:             in.ExportRaw,
	}}
	if a.ExpiresAt == 0 {
		a.ExpiresAt = JWTExpiry(access)
	}
	if a.UID == "" {
		a.UID = JWTUserID(access)
	}
	if a.UID == "" {
		a.UID = "t" + hashTail(firstNonEmpty(a.RefreshToken, access))
	}
	if a.Nickname == "" {
		a.Nickname = a.UID
	}
	a.backfillArchiveFromRaw()
	return a, nil
}

// backfillArchiveFromRaw 用 export_raw（导入时原样留存的整份导出 JSON）回填当前缺失的
// 档案字段与礼包终态。跑在每次 Parse：即便某个老文件是「只有部分档案字段」的版本落下
// （例如首次导入在旧二进制上跑过），下次加载也能从 raw 里补齐，不丢信息。
func (a *Auth) backfillArchiveFromRaw() {
	if len(a.ExportRaw) == 0 {
		return
	}
	var raw struct {
		Points *struct {
			AvailablePoints       int64  `json:"available_points"`
			MonthlyPoints         int64  `json:"monthly_points"`
			RewardPoints          int64  `json:"reward_points"`
			TopupPoints           int64  `json:"topup_points"`
			EnterpriseTopupPoints int64  `json:"enterprise_topup_points"`
			EnterpriseReserved    bool   `json:"enterprise_reserved"`
			TopupFrozen           bool   `json:"topup_frozen"`
			OwnerType             string `json:"owner_type"`
			OwnerID               any    `json:"owner_id"`
		} `json:"points"`
		Extra *struct {
			DesktopOnboarding *struct {
				Desktop *struct {
					Granted bool   `json:"granted"`
					Expire  string `json:"expire_at"`
				} `json:"desktop"`
				Mobile *struct {
					Granted bool   `json:"granted"`
					Expire  string `json:"expire_at"`
				} `json:"mobile"`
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
			Invites        []ExportInvite `json:"invites"`
			ExpectedPoints int64          `json:"expected_points"`
		} `json:"extra"`
		RegisterTime   string `json:"register_time"`
		LoginAt        string `json:"login_at"`
		SessionID      string `json:"session_id"`
		OfficeIdentity string `json:"office_identity"`
		Source         string `json:"source"`
	}
	if json.Unmarshal(a.ExportRaw, &raw) != nil {
		return
	}
	if raw.Points != nil {
		p := raw.Points
		if a.AvailablePoints == 0 {
			a.AvailablePoints = p.AvailablePoints
		}
		if a.RewardPoints == 0 {
			a.RewardPoints = p.RewardPoints
		}
		if a.TopupPoints == 0 {
			a.TopupPoints = p.TopupPoints
		}
		if a.MonthlyPoints == 0 {
			a.MonthlyPoints = p.MonthlyPoints
		}
		if a.EnterpriseTopupPoints == 0 {
			a.EnterpriseTopupPoints = p.EnterpriseTopupPoints
		}
		if p.EnterpriseReserved {
			a.EnterpriseReserved = true
		}
		if p.TopupFrozen {
			a.TopupFrozenExport = true
		}
		if a.OwnerType == "" {
			a.OwnerType = p.OwnerType
		}
		if a.OwnerID == "" {
			a.OwnerID = scalarString(p.OwnerID)
		}
	}
	if raw.Extra != nil {
		ex := raw.Extra
		if ex.Invite != nil {
			if a.InviteCode == "" {
				a.InviteCode = ex.Invite.InviteCode
			}
			if a.InvitedByPhone == "" {
				a.InvitedByPhone = ex.Invite.InvitedBy
			}
		}
		if len(a.ExportInvites) == 0 && len(ex.Invites) > 0 {
			a.ExportInvites = append([]ExportInvite(nil), ex.Invites...)
		}
		if a.ExpectedPoints == 0 {
			a.ExpectedPoints = ex.ExpectedPoints
		}
		if ex.DesktopOnboarding != nil {
			if ex.DesktopOnboarding.Desktop != nil && ex.DesktopOnboarding.Desktop.Granted {
				if a.DesktopGrantExpire == "" {
					a.DesktopGrantExpire = ex.DesktopOnboarding.Desktop.Expire
				}
				// 导出确认已领 → 终态（旧版本导入被入池钩子冲掉过，这里恢复）。
				a.DesktopGranted = true
				if a.DesktopGrantAt == "" {
					a.DesktopGrantAt = grantToday()
				}
			}
			if ex.DesktopOnboarding.Mobile != nil && ex.DesktopOnboarding.Mobile.Granted {
				if a.MobileGrantExpire == "" {
					a.MobileGrantExpire = ex.DesktopOnboarding.Mobile.Expire
				}
				a.MobileGranted = true
				if a.MobileGrantAt == "" {
					a.MobileGrantAt = grantToday()
				}
			}
		}
		if ex.ModelHealth != nil && ex.ModelHealth.Checked && a.ModelHealthHealthy == nil {
			h := ex.ModelHealth.Healthy
			a.ModelHealthHealthy = &h
		}
	}
	if a.RegisterTime == "" {
		a.RegisterTime = raw.RegisterTime
	}
	if a.LoginAt == "" {
		a.LoginAt = raw.LoginAt
	}
	if a.SessionID == "" {
		a.SessionID = raw.SessionID
	}
	if a.OfficeIdentity == "" {
		a.OfficeIdentity = raw.OfficeIdentity
	}
	if a.ExportSource == "" {
		a.ExportSource = raw.Source
	}
}

// scalarString 把 JSON 数字/字符串/布尔归一成字符串（owner_id 可能是 123 或 "123"）。
func scalarString(v any) string {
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

// LoadDir 读目录下所有 *.json 账号（单个坏文件只跳过，不阻塞启动）。
func LoadDir(dir string) ([]*Auth, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]*Auth, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		a, err := Parse(raw)
		if err != nil {
			continue
		}
		a.FilePath = path
		out = append(out, a)
	}
	return out, nil
}

// CompleteIdentity 用 JWT 补齐 uid/昵称（解析时可能缺，续期后就到齐了），
// 并在设备标识为空时写入分配的设备 ID（deviceID 非空才写；已分配则不覆盖）。
func (a *Auth) CompleteIdentity(deviceID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.DeviceID == "" && deviceID != "" {
		a.DeviceID = deviceID
	}
	if a.UID == "" {
		a.UID = JWTUserID(a.AccessToken)
	}
	if a.UID == "" {
		return errors.New("无法从 token 解析用户标识，请粘贴含 uid 的完整账号记录")
	}
	if a.Nickname == "" {
		a.Nickname = a.UID
	}
	return nil
}

func stripBearer(v string) string {
	v = strings.TrimSpace(v)
	return strings.TrimSpace(strings.TrimPrefix(v, "Bearer "))
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func hashTail(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])[:10]
}

// JWTExpiry 读 JWT payload 的 exp（毫秒）；解不出返回 0。不验签。
func JWTExpiry(token string) int64 {
	claims := jwtClaims(token)
	if claims == nil {
		return 0
	}
	raw, ok := claims["exp"]
	if !ok {
		return 0
	}
	var sec float64
	if json.Unmarshal(raw, &sec) != nil || sec <= 0 {
		return 0
	}
	return int64(sec * 1000)
}

// JWTUserID 读 JWT payload 里的用户 id；解不出返回空串。
func JWTUserID(token string) string {
	claims := jwtClaims(token)
	if claims == nil {
		return ""
	}
	for _, key := range []string{"user_id", "userId", "uid", "userID", "sub"} {
		raw, ok := claims[key]
		if !ok {
			continue
		}
		var text string
		if json.Unmarshal(raw, &text) == nil && text != "" {
			return text
		}
		var num json.Number
		if json.Unmarshal(raw, &num) == nil && num.String() != "" && num.String() != "0" {
			return num.String()
		}
	}
	return ""
}

// jwtClaims 解出 JWT payload 的字段表（base64url，不验签）。
func jwtClaims(token string) map[string]json.RawMessage {
	parts := strings.Split(stripBearer(token), ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		if payload, err = base64.URLEncoding.DecodeString(parts[1]); err != nil {
			return nil
		}
	}
	var claims map[string]json.RawMessage
	if json.Unmarshal(payload, &claims) != nil {
		return nil
	}
	return claims
}

// millisOf 把数字/数字字符串/RFC3339 归一成毫秒时间戳（0 = 没有）。
func millisOf(value any) int64 {
	switch v := value.(type) {
	case float64:
		return normalizeMillis(int64(v))
	case int64:
		return normalizeMillis(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return normalizeMillis(n)
		}
	case string:
		trimmed := strings.TrimSpace(v)
		if n, err := json.Number(trimmed).Int64(); err == nil {
			return normalizeMillis(n)
		}
		if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

func normalizeMillis(v int64) int64 {
	if v <= 0 {
		return 0
	}
	if v < 100_000_000_000 {
		return v * 1000
	}
	return v
}

// MaskToken 只回末 4 位（面板展示用）。
func MaskToken(token string) string {
	r := []rune(stripBearer(token))
	if len(r) <= 8 {
		return "«" + fmt.Sprint(len(r)) + " 字符»"
	}
	return "…" + string(r[len(r)-4:])
}
