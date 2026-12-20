package panel

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// IAM 密码续期（2026-12-19）。
//
// 小浣熊新版登录态是 IAM JWT（30 天固定有效期、无 refresh；旧 /api/web/auth/v1/refresh
// 对 IAM token 是空操作）。上游提供「手机号 + 密码」登录直接换新票
// （POST /api/iam/v1/auth/login/password/phone，不需要短信码/滑块），所以：
//   - 账号首次设密码：PUT /api/iam/v1/account/password/set —— 注意设完当前 token 立刻失效，
//     必须紧接着密码登录换新票，三步一气呵成（setPasswordAndRenew）。
//   - 已设过密码的账号：上游拒绝重设（password status cannot be changed），
//     由用户通过「填写密码」入口输入原密码（会先走一次密码登录校验有效性），
//     之后即可随时自动续期。
//   - 账号已有保存密码：直接密码登录续期（renew）。

// sameAccountIDs 判断密码登录返回的账号（/user_info 的 id + uuid）与本地账号是不是同一个人。
//
// 小浣熊一个人有两套 id：旧数字 uid（/user_info 的 data.id，如 8741899）和平台 UUID
// （pu-…，/user_info 的 data.uuid，也是 IAM JWT 的 sub）。导出 JSON 导入的账号本地 uid
// 存的是 pu-…，而密码登录后 GetUserInfo 先拿到的是数字 id——只比单个字段会把同一个人
// 误判成「不同账号」。任一组相同即同一人；本地只有一套、上游也只给一套时退回单值比较。
func sameAccountIDs(localIDs []string, fresh *auth.Auth) bool {
	if fresh == nil {
		return false
	}
	remote := make([]string, 0, 2)
	for _, s := range []string{fresh.UID, fresh.PlatformUserID} {
		if s = strings.TrimSpace(s); s != "" {
			remote = append(remote, s)
		}
	}
	if len(remote) == 0 {
		// 上游一个 id 都没给：没法判串号，按旧口径放行（与改前 fresh.UID=="" 一致）。
		return true
	}
	for _, l := range localIDs {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}
		for _, r := range remote {
			if l == r {
				return true
			}
		}
	}
	return false
}

// localAccountIDs 本地账号的两套身份：UID + 导出档案里的平台 UUID。
func localAccountIDs(a *auth.Auth) []string {
	if a == nil {
		return nil
	}
	snap := a.Snapshot()
	return []string{snap.UID, snap.PlatformUserID}
}

// passwordLoginAndSave 用密码登录换新票，写回账号并落盘；清 session dead 计数；
// 若账号此前被禁用（token 过期导致）一并启用。
func (p *Panel) passwordLoginAndSave(uid, phone, nation, password string) (*auth.Auth, error) {
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return nil, errors.New("account not found")
	}
	fresh, err := p.cfg.Upstream.LoginWithPassword(nation, phone, password)
	if err != nil {
		return nil, err
	}
	if !sameAccountIDs(localAccountIDs(a), fresh) {
		// 同一个手机号密码登录却返回了另一个账号：旧凭证不能被覆盖，但要在面板上
		// 留下来（密码列标红 + 可筛选），否则只在批量任务里一闪而过。
		// 注意：pu-… 本地 uid 与数字 id 是同一个人的两套 id，不算串号（见 sameAccountIDs）。
		got := fresh.UID
		if got == "" {
			got = fresh.PlatformUserID
		}
		a.SetPasswordMismatch("密码登录返回账号 " + got + "，与本地 uid 不一致")
		_ = a.SaveAtomic()
		return nil, errors.New("密码登录返回了不同账号，旧凭证未被覆盖")
	}
	a.SetTokens(fresh.JWT(), fresh.JWT(), fresh.ExpiresAtValue())
	a.SetPasswordValue(password)
	a.ClearPasswordMismatch()
	if err := a.SaveAtomic(); err != nil {
		return nil, errors.New("换到新票但落盘失败: " + err.Error())
	}
	p.cfg.Pool.ClearSessionDead(uid)
	if st, ok := p.cfg.Pool.Status(uid); ok && st.Disabled {
		p.cfg.Pool.Enable(uid)
	}
	log.Printf("panel: 密码登录续期 uid=%s 到期=%s", uid, time.Unix(a.ExpiresAtValue()/1000, 0).Format("2006-01-02 15:04"))
	return a, nil
}

// isPasswordMismatchErr 判断密码登录失败是不是「返回了不同账号」。
func isPasswordMismatchErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "不同账号")
}

// genPassword 生成满足上游密码策略的随机密码（8-32 位、含大小写/数字/符号）。
func genPassword() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "Xhx-" + hex.EncodeToString(b[:]) + "-Aa9", nil
}

// accountPasswordValue 返回该账号已保存的 IAM 登录密码（面板「小眼睛」查看用）。
//
// GET /panel/api/accounts/{uid}/password
func (p *Panel) accountPasswordValue(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	pw := a.PasswordValue()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "password": pw, "has_password": pw != ""})
}

// accountSetPassword 给还没有密码的账号设随机密码并立刻密码登录续期。
//
// POST /panel/api/accounts/{uid}/set-password
func (p *Panel) accountSetPassword(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if a.PasswordValue() != "" {
		writeErr(w, http.StatusConflict, "该账号已保存密码，可直接点「密码续期」")
		return
	}
	phone, nation := a.PhoneValue()
	if strings.TrimSpace(phone) == "" {
		writeErr(w, http.StatusBadRequest, "该账号缺少手机号，无法密码登录续期")
		return
	}
	if a.ExpiresAtValue() > 0 && a.ExpiresAtValue() < time.Now().UnixMilli() {
		writeErr(w, http.StatusBadRequest, "该账号 token 已过期，无法再设密码；请先用短信/扫码/授权回调重新登录")
		return
	}
	pw, err := genPassword()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "生成密码失败: "+err.Error())
		return
	}
	if err := p.cfg.Upstream.SetPassword(a, pw); err != nil {
		if errors.Is(err, upstream.ErrPasswordAlreadySet) {
			writeErr(w, http.StatusConflict, "该账号已设置过密码，无法直接重设；请用「填写密码」入口输入原密码（会校验有效性）")
			return
		}
		writeErr(w, http.StatusBadGateway, publicErr(err))
		return
	}
	// 设密码后旧 token 已立刻失效，必须马上密码登录换新票。
	if _, err := p.passwordLoginAndSave(uid, phone, nation, pw); err != nil {
		writeErr(w, http.StatusBadGateway, "已设置密码但密码登录失败（密码已生成："+pw+"）："+publicErr(err))
		return
	}
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "action": "password_set", "account": st, "expires_at": a.ExpiresAtValue()})
}

// accountPassword 手动填写该账号已有的密码（会先用密码登录校验有效性；成功即保存并续期）。
//
// POST /panel/api/accounts/{uid}/password  body {"password":"..."}
func (p *Panel) accountPassword(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	pw := strings.TrimSpace(req.Password)
	if pw == "" {
		writeErr(w, http.StatusBadRequest, "请填写密码")
		return
	}
	phone, nation := a.PhoneValue()
	if strings.TrimSpace(phone) == "" {
		writeErr(w, http.StatusBadRequest, "该账号缺少手机号，无法密码登录")
		return
	}
	if _, err := p.passwordLoginAndSave(uid, phone, nation, pw); err != nil {
		if errors.Is(err, upstream.ErrPasswordInvalid) {
			writeErr(w, http.StatusBadRequest, "密码不正确（已校验，未保存）")
			return
		}
		writeErr(w, http.StatusBadGateway, publicErr(err))
		return
	}
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "action": "password_verified", "account": st, "expires_at": a.ExpiresAtValue()})
}

// accountRenewPassword 用已保存的密码续期（密码登录换新 30 天 token）。
//
// POST /panel/api/accounts/{uid}/renew-password
func (p *Panel) accountRenewPassword(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	pw := a.PasswordValue()
	if pw == "" {
		writeErr(w, http.StatusBadRequest, "该账号未保存密码；请先用「设密码续期」或「填写密码」")
		return
	}
	phone, nation := a.PhoneValue()
	if _, err := p.passwordLoginAndSave(uid, phone, nation, pw); err != nil {
		if errors.Is(err, upstream.ErrPasswordInvalid) {
			writeErr(w, http.StatusBadRequest, "保存的密码已失效（密码不正确），请重新填写密码")
			return
		}
		writeErr(w, http.StatusBadGateway, publicErr(err))
		return
	}
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "action": "renewed", "account": st, "expires_at": a.ExpiresAtValue()})
}

// renewAllPasswords 启动「全池密码续期」后台任务（原同步 POST，点完要等几十秒没反馈）：
//   - 已保存密码的账号 → 密码登录续期；
//   - 未保存密码、token 仍有效 → 设随机密码并立即密码登录续期；
//   - 已设过密码（无法重设）/ token 已过期 / 缺手机号 → 列入 manual，等人工填写密码或重登。
//
// 逐号串行 + 号间 150ms，进度走通用进度任务(kind=renew)，可中止。
//
// POST /panel/api/accounts/renew-all
func (p *Panel) renewAllPasswords(w http.ResponseWriter, r *http.Request) {
	// 与「自动设密码」互斥：两者都会给同一批号设密码/密码登录，并发会互相顶掉新票。
	if p.batchKindRunning(batchKindAutoPw) {
		writeErr(w, http.StatusConflict, "自动设密码正在跑，等它结束再操作")
		return
	}
	uids := make([]string, 0, 16)
	for _, st := range p.cfg.Pool.List() {
		if p.cfg.Pool.AuthByUID(st.UID) != nil {
			uids = append(uids, st.UID)
		}
	}
	job := p.batchTaskStart(batchKindRenew, "全池密码续期", len(uids), 150*time.Millisecond, 150*time.Millisecond,
		func(j *batchJob, report func(uid, label string, okN, failN, skipN int, msg string), stop func() bool) error {
			now := time.Now().UnixMilli()
			for i, uid := range uids {
				if i > 0 {
					if !batchSleep(stop, 150*time.Millisecond) {
						return nil
					}
				}
				if stop() {
					return nil
				}
				a := p.cfg.Pool.AuthByUID(uid)
				label := p.batchLabel(uid)
				if a == nil {
					continue
				}
				phone, nation := a.PhoneValue()
				if strings.TrimSpace(phone) == "" {
					p.addJobManualDetail(j, uid, "缺手机号，无法密码登录")
					report(uid, label, 0, 0, 1, "缺手机号，需人工")
					continue
				}
				if pw := a.PasswordValue(); pw != "" {
					if _, err := p.passwordLoginAndSave(uid, phone, nation, pw); err != nil {
						if isPasswordMismatchErr(err) {
							p.addJobManualDetail(j, uid, "密码登录返回了不同账号，旧凭证未覆盖")
							report(uid, label, 0, 0, 1, "密码登录返回了不同账号，需人工")
						} else if errors.Is(err, upstream.ErrPasswordInvalid) {
							p.addJobManualDetail(j, uid, "保存的密码已失效，请重新填写密码")
							report(uid, label, 0, 0, 1, "保存的密码已失效，需人工")
						} else {
							report(uid, label, 0, 1, 0, publicErr(err))
						}
					} else {
						report(uid, label, 1, 0, 0, "续期成功")
					}
					continue
				}
				exp := a.ExpiresAtValue()
				if exp > 0 && exp < now {
					p.addJobManualDetail(j, uid, "token 已过期，需重新登录")
					report(uid, label, 0, 0, 1, "token 已过期，需人工")
					continue
				}
				pw, err := genPassword()
				if err != nil {
					report(uid, label, 0, 1, 0, err.Error())
					continue
				}
				if err := p.cfg.Upstream.SetPassword(a, pw); err != nil {
					if errors.Is(err, upstream.ErrPasswordAlreadySet) {
						p.addJobManualDetail(j, uid, "上游已设过密码，需人工「填写密码」")
						report(uid, label, 0, 0, 1, "上游已设过密码，需人工「填写密码」")
					} else {
						report(uid, label, 0, 1, 0, publicErr(err))
					}
					continue
				}
				if _, err := p.passwordLoginAndSave(uid, phone, nation, pw); err != nil {
					if isPasswordMismatchErr(err) {
						p.addJobManualDetail(j, uid, "设密码后密码登录返回了不同账号")
						report(uid, label, 0, 0, 1, "设密码后密码登录返回了不同账号，需人工")
					} else {
						report(uid, label, 0, 1, 0, "设密码后登录失败: "+publicErr(err))
					}
					continue
				}
				p.prog.mu.Lock()
				j.PasswordSet++
				p.prog.mu.Unlock()
				report(uid, label, 1, 0, 0, "新设密码并续期")
			}
			return nil
		})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}

// addJobManual 把 uid 记进快照的 manual 列表（跨坑：写时持 prog 锁）。
// manualDetails 是逐号原因（与 manual 同序），面板展开「需人工 N 个」时可直接看到
// 每个号为什么没成，不必翻服务端日志。
func (p *Panel) addJobManual(j *batchJob, uid string) {
	p.prog.mu.Lock()
	j.Manual = append(j.Manual, uid)
	p.prog.mu.Unlock()
}

// addJobManualDetail 同 addJobManual，但带上原因（同一 uid 重复记录时保留首个）。
func (p *Panel) addJobManualDetail(j *batchJob, uid, reason string) {
	p.prog.mu.Lock()
	j.Manual = append(j.Manual, uid)
	if j.ManualDetails == nil {
		j.ManualDetails = map[string]string{}
	}
	if _, ok := j.ManualDetails[uid]; !ok {
		j.ManualDetails[uid] = reason
	}
	p.prog.mu.Unlock()
}

// ---------------------------------------------------------------- 入池自动设密码（2026-12-19）

// autoInitAccountPassword 入池后自动给还没有保存密码的账号初始化密码：
// 随机密码 → PUT /api/iam/v1/account/password/set → **立刻**密码登录换新票 → 保存到
// auths/{uid}.json 的 password 字段（0600，明文，供后续自动续期/面板查看）。
//
// 边界（上游协议决定的，代码只能如实报错）：
//   - 账号之前已设过密码（password_status=set）→ 上游 401 AUTH_CREDENTIAL_INVALID
//     "password status cannot be changed" → 无法重设，只能人工「填写密码」；
//   - token 已过期 / 缺手机号 → 无法设密码，只能重新登录后再来。
//
// 是幂等的：已有保存密码就直接返回（重登时不会覆盖旧密码，也不会把旧 token 顶掉）。
// 返回设好的密码；已经设过/无法设时返回 ErrPasswordAlreadySet / 其它 error。
func (p *Panel) autoInitAccountPassword(uid string) (string, error) {
	p.pwInitMu.Lock()
	defer p.pwInitMu.Unlock()
	return p.autoInitAccountPasswordLocked(uid)
}

func (p *Panel) autoInitAccountPasswordLocked(uid string) (string, error) {
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return "", errors.New("account not found")
	}
	if pw := a.PasswordValue(); pw != "" {
		return pw, nil
	}
	phone, nation := a.PhoneValue()
	if strings.TrimSpace(phone) == "" {
		return "", errors.New("该账号缺少手机号，无法设密码")
	}
	if exp := a.ExpiresAtValue(); exp > 0 && exp < time.Now().UnixMilli() {
		return "", errors.New("该账号 token 已过期，无法设密码（需重新登录）")
	}
	pw, err := genPassword()
	if err != nil {
		return "", errors.New("生成密码失败: " + err.Error())
	}
	if err := p.cfg.Upstream.SetPassword(a, pw); err != nil {
		if errors.Is(err, upstream.ErrPasswordAlreadySet) {
			return "", upstream.ErrPasswordAlreadySet
		}
		return "", err
	}
	// 设密码后旧 token 立刻失效：必须马上密码登录换新票，否则账号就掉线了。
	if _, err := p.passwordLoginAndSave(uid, phone, nation, pw); err != nil {
		log.Printf("panel: 账号 %s 已设密码但密码登录失败（密码=%s，请手动「填写密码」或重试）: %v", uid, pw, err)
		return pw, err
	}
	log.Printf("panel: 账号 %s 已自动设置密码并续期（密码已保存）", uid)
	return pw, nil
}

// scheduleAutoPassword 入池后异步自动初始化密码（不阻塞入池响应，也不和紧接着的
// 礼包领取挤在同一毫秒；设密码打的是 IAM 域，跟 points/grant 不是同一端点）。
func (p *Panel) scheduleAutoPassword(uid string) {
	if p.cfg.Upstream == nil {
		return
	}
	go func() {
		time.Sleep(1200 * time.Millisecond)
		if _, err := p.autoInitAccountPassword(uid); err != nil {
			if errors.Is(err, upstream.ErrPasswordAlreadySet) {
				log.Printf("panel: 新号 %s 上游已设过密码，无法自动重设（需在面板「填写密码」）", uid)
				return
			}
			log.Printf("panel: 新号 %s 自动设置密码未完成：%v", uid, err)
		}
	}()
}

// accountAutoPassword 手动触发单号「自动设密码」：已有密码直接回已保存；
// 未保存 → 随机密码 → 设密码 → 立即密码登录续期。与入池自动设密码同一实现。
//
// POST /panel/api/accounts/{uid}/auto-password
func (p *Panel) accountAutoPassword(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	pw, err := p.autoInitAccountPassword(uid)
	if err != nil {
		if errors.Is(err, upstream.ErrPasswordAlreadySet) {
			writeErr(w, http.StatusConflict, "该账号已设置过密码，无法直接重设；请用「填写密码」入口输入原密码（会校验有效性）")
			return
		}
		writeErr(w, http.StatusBadGateway, publicErr(err))
		return
	}
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "action": "password_set", "password": pw, "account": st, "expires_at": a.ExpiresAtValue()})
}

// autoPasswordAll 启动「自动设密码（补跑）」后台任务：给所有已入池但未保存密码的账号
// 逐个补设密码（随机密码 → 设密码 → 立即密码登录 → 保存）。已保存密码的跳过；已设过
// 密码/过期的列 manual 等人工填。串行 + 号间 150ms，进度走通用进度任务(kind=autopw)。
//
// POST /panel/api/accounts/auto-password-all
func (p *Panel) autoPasswordAll(w http.ResponseWriter, r *http.Request) {
	// 与「全池密码续期」互斥（同 renewAllPasswords 的说明）。
	if p.batchKindRunning(batchKindRenew) {
		writeErr(w, http.StatusConflict, "全池密码续期正在跑，等它结束再操作")
		return
	}
	uids := make([]string, 0, 16)
	for _, st := range p.cfg.Pool.List() {
		if p.cfg.Pool.AuthByUID(st.UID) != nil {
			uids = append(uids, st.UID)
		}
	}
	job := p.batchTaskStart(batchKindAutoPw, "自动设密码", len(uids), 150*time.Millisecond, 150*time.Millisecond,
		func(j *batchJob, report func(uid, label string, okN, failN, skipN int, msg string), stop func() bool) error {
			for i, uid := range uids {
				if i > 0 {
					if !batchSleep(stop, 150*time.Millisecond) {
						return nil
					}
				}
				if stop() {
					return nil
				}
				a := p.cfg.Pool.AuthByUID(uid)
				if a == nil {
					continue
				}
				label := p.batchLabel(uid)
				if a.PasswordValue() != "" {
					report(uid, label, 0, 0, 1, "已保存密码，跳过")
					continue
				}
				_, err := p.autoInitAccountPassword(uid)
				switch {
				case err == nil:
					p.prog.mu.Lock()
					j.PasswordSet++
					p.prog.mu.Unlock()
					report(uid, label, 1, 0, 0, "已设密码并续期")
				case errors.Is(err, upstream.ErrPasswordAlreadySet):
					p.addJobManualDetail(j, uid, "上游已设过密码，需人工「填写密码」")
					report(uid, label, 0, 0, 1, "上游已设过密码，需人工「填写密码」")
				default:
					report(uid, label, 0, 1, 0, publicErr(err))
				}
			}
			return nil
		})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}
