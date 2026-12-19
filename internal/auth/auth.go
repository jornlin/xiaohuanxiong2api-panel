// Package auth 解析小浣熊账号凭证：磁盘形态、原子写回与目录扫描。
//
// 一个账号一个 JSON（auths/<uid>.json，0600）：
//
//	{"access_token":"eyJ…","refresh_token":"eyJ…","expires_at":1792369369000,
//	 "uid":"…","nickname":"小浣熊-1","credit":1234,"checked_in":"2026-10-20"}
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
// 并发模型：mu 保护可变字段（AccessToken/RefreshToken/ExpiresAt/Credit/CheckedIn），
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

	// 额度是最近一次查询的快照（面板展示用），随账号文件一起持久化。
	Credit    int64  `json:"credit"`
	CreditAt  string `json:"credit_at,omitempty"`
	CheckedIn string `json:"checked_in,omitempty"`

	// 积分细分快照（来自 bills 流水 + setting_info，刷新时更新并落盘）：
	// 每日积分（领取后 7 天有效）、永久积分、最早到期时刻、今日领取状态。
	DailyPoints     int64  `json:"daily_points,omitempty"`
	PermanentPoints int64  `json:"permanent_points,omitempty"`
	DailyExpireAt   int64  `json:"daily_expire_at,omitempty"`
	ClaimedToday    bool   `json:"claimed_today,omitempty"`
	Claimable       bool   `json:"claimable,omitempty"`
	ClaimKnown      bool   `json:"claim_known,omitempty"`
	PointsAt        string `json:"points_at,omitempty"`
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

// SetPasswordValue 记录 IAM 登录密码（调用方随后 SaveAtomic）。
func (a *Auth) SetPasswordValue(pw string) {
	a.mu.Lock()
	a.Password = strings.TrimSpace(pw)
	a.mu.Unlock()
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
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Password == "" && oldPw != "" {
		a.Password = oldPw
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

// MarkCheckedIn 记一次每日领取成功（保留供历史凭证读取，新流程不再写入）。
func (a *Auth) MarkCheckedIn() {
	a.mu.Lock()
	a.CheckedIn = time.Now().Format("2006-01-02")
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

// CheckedInToday 报告今天是否已签到（保留供历史凭证兼容）。
func (a *Auth) CheckedInToday() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.CheckedIn == time.Now().Format("2006-01-02")
}

// grantToday 返回东八区今天的日期串（与 CheckedIn 同口径）。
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
		AccessToken:     a.AccessToken,
		RefreshToken:    a.RefreshToken,
		ExpiresAt:       a.ExpiresAt,
		UID:             a.UID,
		Nickname:        a.Nickname,
		Email:           a.Email,
		Phone:           a.Phone,
		NationCode:      a.NationCode,
		InvitedBy:       a.InvitedBy,
		DeviceID:        a.DeviceID,
		Password:        a.Password,
		Credit:          a.Credit,
		CreditAt:        a.CreditAt,
		CheckedIn:       a.CheckedIn,
		DesktopGrantAt:  a.DesktopGrantAt,
		MobileGrantAt:   a.MobileGrantAt,
		DesktopGranted:  a.DesktopGranted,
		MobileGranted:   a.MobileGranted,
		DailyPoints:     a.DailyPoints,
		PermanentPoints: a.PermanentPoints,
		DailyExpireAt:   a.DailyExpireAt,
		ClaimedToday:    a.ClaimedToday,
		Claimable:       a.Claimable,
		ClaimKnown:      a.ClaimKnown,
		PointsAt:        a.PointsAt,
		ClaimsAt:        a.ClaimsAt,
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
		AccessToken    string `json:"access_token"`
		Token          string `json:"token"`
		RefreshToken   string `json:"refresh_token"`
		ExpiresAt      any    `json:"expires_at"`
		UID            string `json:"uid"`
		UserID         string `json:"user_id"`
		Nickname       string `json:"nickname"`
		Name           string `json:"name"`
		Email          string `json:"email"`
		Phone          string `json:"phone"`
		NationCode     string `json:"nation_code"`
		InvitedBy      string `json:"invited_by"`
		DeviceID       string `json:"device_id"`
		Password       string `json:"password"`
		Credit         int64  `json:"credit"`
		CreditAt       string `json:"credit_at"`
		CheckedIn      string `json:"checked_in"`
		DesktopGrantAt string `json:"desktop_grant_at"`
		MobileGrantAt  string `json:"mobile_grant_at"`
		DesktopGranted bool   `json:"desktop_granted"`
		MobileGranted  bool   `json:"mobile_granted"`
		// 积分细分快照（bills + setting_info 计算，刷新时落盘）
		DailyPoints     int64  `json:"daily_points"`
		PermanentPoints int64  `json:"permanent_points"`
		DailyExpireAt   int64  `json:"daily_expire_at"`
		ClaimedToday    bool   `json:"claimed_today"`
		Claimable       bool   `json:"claimable"`
		ClaimKnown      bool   `json:"claim_known"`
		PointsAt        string `json:"points_at"`
		ClaimsAt        string `json:"claims_at"`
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
		Credit:          in.Credit,
		CreditAt:        in.CreditAt,
		CheckedIn:       in.CheckedIn,
		DesktopGrantAt:  in.DesktopGrantAt,
		MobileGrantAt:   in.MobileGrantAt,
		DesktopGranted:  in.DesktopGranted,
		MobileGranted:   in.MobileGranted,
		DailyPoints:     in.DailyPoints,
		PermanentPoints: in.PermanentPoints,
		DailyExpireAt:   in.DailyExpireAt,
		ClaimedToday:    in.ClaimedToday,
		Claimable:       in.Claimable,
		ClaimKnown:      in.ClaimKnown,
		PointsAt:        in.PointsAt,
		ClaimsAt:        in.ClaimsAt,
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
	return a, nil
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
