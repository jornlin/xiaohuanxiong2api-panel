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

// IAM 密码续期（2026-12-19）与改密码（2026-12-21）。
//
// 小浣熊新版登录态是 IAM JWT（30 天固定有效期、无 refresh；旧 /api/web/auth/v1/refresh
// 对 IAM token 是空操作）。上游提供「手机号 + 密码」登录直接换新票
// （POST /api/iam/v1/auth/login/password/phone，不需要短信码/滑块），所以：
//   - 账号首次设密码：PUT /api/iam/v1/account/password/set —— 注意设完当前 token 立刻失效，
//     必须紧接着密码登录换新票，三步一气呵成。
//   - 已设过密码的账号：上游拒绝重设（password status cannot be changed），
//     由用户通过「填写密码」入口输入原密码（会先走一次密码登录校验有效性），
//     之后即可随时自动续期。
//   - 已设过密码的账号改密码：PUT /api/iam/v1/account/password/old
//     {old_password, new_password}（需当前有效 token，成功即吊销当前 token），
//     同样必须紧接着用新密码密码登录换新票；换票失败时新密码以 password_pending 落盘兜底。
//   - 账号已有保存密码：直接密码登录续期（renew）。

// passwordLoginAndSave 用密码登录换新票，写回账号并落盘；清 session dead 计数；
// 若账号此前被禁用（token 过期导致）一并启用。
//
// 身份比对走 a.SameAccount(fresh)（见 auth.IdentityIDs）：导出 JSON 导入的账号本地 uid 是
// 平台 UUID（pu-…，IAM JWT 的 sub），而密码登录后 GetUserInfo 拿到的是旧数字 uid
// （/user_info 的 data.id）——只比单个字段会把同一个人误判成「不同账号」。
func (p *Panel) passwordLoginAndSave(uid, phone, nation, password string) (*auth.Auth, error) {
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return nil, errors.New("account not found")
	}
	fresh, err := p.cfg.Upstream.LoginWithPassword(nation, phone, password)
	if err != nil {
		return nil, err
	}
	if !a.SameAccount(fresh) {
		// 同一个手机号密码登录却返回了另一个账号：旧凭证不能被覆盖，但要在面板上
		// 留下来（密码列标红 + 可筛选），否则只在批量任务里一闪而过。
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
	// 换票成功即意味着这个密码已经生效，旧的 pending 状态一律清掉（不管值是否相同，
	// 避免「pending 残留在盘上、下次被当成有效密码」的脏状态）。
	a.ClearPasswordPending()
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

// accountLoginPassword 返回该账号「当前真实可用」的登录密码：有「改密后待换票」的
// pending 新密码时优先用它（旧 token 已被上游吊销、旧密码已作废），否则用已保存密码。
func accountLoginPassword(a *auth.Auth) string {
	if a == nil {
		return ""
	}
	if pw := a.PasswordPendingValue(); pw != "" {
		return pw
	}
	return a.PasswordValue()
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
		p.noteAuthFailureMaybe(uid, err)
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
	pw := accountLoginPassword(a)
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
				if pw := accountLoginPassword(a); pw != "" {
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
						p.noteAuthFailureMaybe(uid, err)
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

// changeAccountPassword 用旧密码改新密码并马上密码登录换新票：
//   - 调 PUT /api/iam/v1/account/password/old {old_password, new_password}；
//   - 上游成功后**当前 token 立刻失效**（access_token_revoked=true），必须紧接着
//     LoginWithPassword(新密码) 换新票，再落盘新密码；
//   - 任一步失败都不覆盖本地已保存的旧密码（旧密码仍然有效，可重试）。
//
// oldPassword 空 = 用本地已保存的密码当旧密码（面板「改密码」按钮走这条）；
// 只有本地存了密码的账号才能改 —— 没设过密码的账号上游 password_status=unset，
// 前端只会显示「设置密码」，调 /password/old 会被上游拒。
func (p *Panel) changeAccountPassword(a *auth.Auth, oldPassword string) (newPassword string, err error) {
	if a == nil {
		return "", errors.New("account not found")
	}
	uid := a.UID
	if oldPassword == "" {
		oldPassword = accountLoginPassword(a)
	}
	if oldPassword == "" {
		return "", errors.New("该账号没有保存密码，无法用旧密码改密，请先用「设密码」")
	}
	phone, nation := a.PhoneValue()
	if strings.TrimSpace(phone) == "" {
		return "", errors.New("该账号缺少手机号，无法密码登录续期")
	}
	if exp := a.ExpiresAtValue(); exp > 0 && exp < time.Now().UnixMilli() {
		return "", errors.New("该账号 token 已过期，改密码需要有效登录态；请先用「密码续期」或重新登录")
	}
	p.pwInitMu.Lock()
	defer p.pwInitMu.Unlock()
	newPassword, err = genPassword()
	if err != nil {
		return "", errors.New("生成密码失败: " + err.Error())
	}
	if err := p.cfg.Upstream.ChangePasswordWithOld(a, oldPassword, newPassword); err != nil {
		switch {
		case errors.Is(err, upstream.ErrOldPasswordInvalid):
			return "", errors.New("保存的旧密码不正确（上游拒绝），无法自动改密；请先在面板「填写密码」确认当前密码")
		case errors.Is(err, upstream.ErrPasswordChangeNeedsVerify):
			return "", errors.New("上游要求短信/微信验证才能改密码，无法自动完成")
		default:
			p.noteAuthFailureMaybe(uid, err)
			return "", err
		}
	}
	// 改密成功后旧 token 已被上游吊销：先把新密码作为「待生效密码」落盘（内存 + 磁盘），
	// 再立即用新密码登录换新票。这样无论换票成功还是失败，新密码都不会丢：
	//   - 成功：passwordLoginAndSave 会写入正式 Password 并清 pending；
	//   - 失败（网络抖动 / 登录返回不同账号）：pending 留在盘上，后续续期/改密会用它恢复。
	a.SetPasswordPending(newPassword)
	if serr := a.SaveAtomic(); serr != nil {
		log.Printf("panel: 改密成功但新密码落盘失败 uid=%s: %v", uid, serr)
	}
	if _, err := p.passwordLoginAndSave(uid, phone, nation, newPassword); err != nil {
		return newPassword, errors.New("已改密码但用新密码登录失败（新密码：" + newPassword + "）：" + err.Error())
	}
	log.Printf("panel: 密码已修改并续期 uid=%s 到期=%s", uid, time.Unix(a.ExpiresAtValue()/1000, 0).Format("2006-01-02 15:04"))
	return newPassword, nil
}

// accountChangePassword 单号「改密码」：用已保存的旧密码改成一个新随机密码并立即续期。
//
// POST /panel/api/accounts/{uid}/change-password
func (p *Panel) accountChangePassword(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if accountLoginPassword(a) == "" {
		writeErr(w, http.StatusConflict, "该账号还没有保存密码，请先用「设密码续期」或「填写密码」")
		return
	}
	newPw, err := p.changeAccountPassword(a, "")
	if err != nil {
		if newPw != "" {
			// 改密成功但换票失败：新密码已是上游真实密码，务必把新密码回给前端/提示，
			// 否则用户重试就会拿旧密码打上游。
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error(), "password": newPw})
			return
		}
		writeErr(w, http.StatusBadGateway, publicErr(err))
		return
	}
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "action": "password_changed", "password": newPw, "account": st, "expires_at": a.ExpiresAtValue()})
}

// changeAllPasswords 启动「批量改密码」后台任务：对**已保存密码**的账号逐个用旧密码改成
// 新的随机密码（PUT /account/password/old → 立即密码登录换新票）；未保存密码 / 缺手机号 /
// token 已过期 / 旧密码失效 / 需要验证码的号列入 manual 等人工处理。
//
// 逐号串行 + 号间 150ms，进度走通用进度任务(kind=change)，可中止。
//
// POST /panel/api/accounts/change-all-passwords
func (p *Panel) changeAllPasswords(w http.ResponseWriter, r *http.Request) {
	uids := make([]string, 0, 16)
	for _, st := range p.cfg.Pool.List() {
		if p.cfg.Pool.AuthByUID(st.UID) != nil {
			uids = append(uids, st.UID)
		}
	}
	job := p.batchTaskStart(batchKindChange, "批量改密码", len(uids), 150*time.Millisecond, 150*time.Millisecond,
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
				label := p.batchLabel(uid)
				if a == nil {
					continue
				}
				if accountLoginPassword(a) == "" {
					p.addJobManualDetail(j, uid, "未保存密码，无法用旧密码改密（请先设密码）")
					report(uid, label, 0, 0, 1, "未保存密码，需人工")
					continue
				}
				phone, _ := a.PhoneValue()
				if strings.TrimSpace(phone) == "" {
					p.addJobManualDetail(j, uid, "缺手机号，无法密码登录续期")
					report(uid, label, 0, 0, 1, "缺手机号，需人工")
					continue
				}
				_, err := p.changeAccountPassword(a, "")
				if err != nil {
					reason := publicErr(err)
					switch {
					case strings.Contains(err.Error(), "旧密码不正确"):
						reason = "保存的旧密码不正确，需人工「填写密码」"
					case strings.Contains(err.Error(), "验证"):
						reason = "上游要求短信/微信验证，需人工到官网改"
					case strings.Contains(err.Error(), "token 已过期"):
						reason = "token 已过期，需先续期/重登"
					case strings.Contains(err.Error(), "已改密码但"):
						reason = "已改密码但换票失败，新密码见服务端日志；请用「填写密码」录入新密码"
					}
					p.addJobManualDetail(j, uid, reason)
					report(uid, label, 0, 0, 1, reason)
					continue
				}
				p.prog.mu.Lock()
				j.PasswordSet++
				p.prog.mu.Unlock()
				report(uid, label, 1, 0, 0, "改密并续期")
			}
			return nil
		})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}

// addJobManualDetail 把 uid 记进快照的 manual 列表并带上原因（跨坑：写时持 prog 锁；
// 同一 uid 重复记录时保留首个）。manualDetails 与 manual 同序，面板展开「需人工 N 个」
// 时可直接看到每个号为什么没成，不必翻服务端日志。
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
	if pw := accountLoginPassword(a); pw != "" {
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
		p.noteAuthFailureMaybe(uid, err)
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
