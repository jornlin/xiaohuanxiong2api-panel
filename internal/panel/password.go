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
	if fresh.UID != "" && a.UID != "" && fresh.UID != a.UID {
		return nil, errors.New("密码登录返回了不同账号，旧凭证未被覆盖")
	}
	a.SetTokens(fresh.JWT(), fresh.JWT(), fresh.ExpiresAtValue())
	a.SetPasswordValue(password)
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

// renewAllPasswords 全池密码续期：
//   - 已保存密码的账号 → 密码登录续期；
//   - 未保存密码、token 仍有效 → 设随机密码并立即密码登录续期；
//   - 已设过密码（无法重设）/ token 已过期 → 列入 manual，等人工填写密码或重登。
//
// POST /panel/api/accounts/renew-all
func (p *Panel) renewAllPasswords(w http.ResponseWriter, r *http.Request) {
	type item struct {
		UID   string `json:"uid"`
		Error string `json:"error,omitempty"`
	}
	renewed, passwordSet := 0, 0
	manual := []string{}
	failed := []item{}
	now := time.Now().UnixMilli()
	for _, st := range p.cfg.Pool.List() {
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		phone, nation := a.PhoneValue()
		if strings.TrimSpace(phone) == "" {
			manual = append(manual, st.UID)
			continue
		}
		if pw := a.PasswordValue(); pw != "" {
			if _, err := p.passwordLoginAndSave(st.UID, phone, nation, pw); err != nil {
				failed = append(failed, item{st.UID, publicErr(err)})
			} else {
				renewed++
			}
			time.Sleep(150 * time.Millisecond)
			continue
		}
		exp := a.ExpiresAtValue()
		if exp > 0 && exp < now {
			manual = append(manual, st.UID)
			continue
		}
		pw, err := genPassword()
		if err != nil {
			failed = append(failed, item{st.UID, err.Error()})
			continue
		}
		if err := p.cfg.Upstream.SetPassword(a, pw); err != nil {
			if errors.Is(err, upstream.ErrPasswordAlreadySet) {
				manual = append(manual, st.UID)
			} else {
				failed = append(failed, item{st.UID, publicErr(err)})
			}
			time.Sleep(150 * time.Millisecond)
			continue
		}
		if _, err := p.passwordLoginAndSave(st.UID, phone, nation, pw); err != nil {
			failed = append(failed, item{st.UID, "设密码后登录失败: " + publicErr(err)})
		} else {
			passwordSet++
		}
		time.Sleep(150 * time.Millisecond)
	}
	log.Printf("panel: 全池密码续期完成：续期 %d，新设密码 %d，需人工 %d，失败 %d", renewed, passwordSet, len(manual), len(failed))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "renewed": renewed, "password_set": passwordSet,
		"manual": manual, "failed": failed,
	})
}
