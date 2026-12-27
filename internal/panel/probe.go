package panel

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// probeOneAccount 对单个账号发一次最小探活请求并应用结果，返回 (是否通过, 提示文案)。
//   - reason=model_restricted（200114）→ 模型目录接口（不消耗积分）；
//   - 其余（risk_lock 200109 / 正常账号）→ 非流式最小 chat 请求（消耗极少量积分）。
//
// 批量测活（accountsProbe）与单号测活（accountProbe）共用这一套判定与记账。
func (p *Panel) probeOneAccount(uid string) (bool, string) {
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return false, "凭证不可用"
	}
	st, _ := p.cfg.Pool.Status(uid)
	var err error
	if st.Reason == "model_restricted" {
		err = p.cfg.Upstream.ProbeModelAccess(a)
	} else {
		err = p.cfg.Upstream.ProbeChat(a)
	}
	if err == nil {
		p.cfg.Pool.ApplyProbeResult(uid, "ok")
		if st.Cooling {
			return true, "已恢复，冷却已解除"
		}
		return true, "测活通过，账号可用"
	}
	switch probeErrKind(err) {
	case upstream.ErrRiskLock:
		p.cfg.Pool.ApplyProbeResult(uid, "risk_lock")
		return false, "仍被风控锁定（200109），继续冷却"
	case upstream.ErrAccountRestricted:
		if p.cfg.Pool.ApplyProbeResult(uid, "model_restricted") {
			return false, "仍受限（200114），已自动禁用"
		}
		return false, "仍受限（200114），继续冷却"
	case upstream.ErrAccountDisabled:
		p.cfg.Pool.ApplyProbeResult(uid, "disabled")
		return false, "上游已禁用账号，已自动禁用"
	case upstream.ErrSessionDead:
		p.cfg.Pool.ApplyProbeResult(uid, "session_dead")
		return false, "凭证失效（401），已自动禁用"
	default:
		return false, "测活失败：" + publicErr(err)
	}
}

// accountProbe 单号测活：POST /panel/api/accounts/{uid}/probe
//
// 与批量测活同一套判定与记账（见 probeOneAccount），同步返回结果文案。
// 设备异常（device_session_mismatch）账号拒绝：无自愈通道，探测只会再吃一个 200114。
func (p *Panel) accountProbe(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	st, exists := p.cfg.Pool.Status(uid)
	if !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if st.Disabled {
		writeErr(w, http.StatusConflict, "account disabled")
		return
	}
	if st.DeviceUntrusted {
		writeErr(w, http.StatusConflict, "该账号设备状态 suspicious（device_session_mismatch），需网页端重新登录后重新导入，测活无法恢复")
		return
	}
	passed, msg := p.probeOneAccount(uid)
	log.Printf("panel: 单号测活 uid=%s passed=%v（%s）", uid, passed, msg)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "passed": passed, "message": msg})
}

// accountsProbe 批量测活：POST /panel/api/accounts/probe
//
// 只针对处于风控/模型受限状态（reason=risk_lock 或 model_restricted）的账号，
// 逐个发送最小化探活请求（判定见 probeOneAccount）。
// 成功：解除冷却、清零档位；仍 200109：保持/继续冷却；仍 200114：冷却到期后第 2 次
// 自动禁用；401/账号被封禁：立即禁用。请求体可选 {"uids":[...]} 指定账号。
// 设备异常（device_session_mismatch）账号跳过：无自愈通道，探测只会再吃一个 200114。
func (p *Panel) accountsProbe(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UIDs []string `json:"uids"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req)

	targets := make([]string, 0, 16)
	skipped := 0
	if len(req.UIDs) > 0 {
		for _, uid := range req.UIDs {
			if p.cfg.Pool.AuthByUID(uid) == nil {
				skipped++
				continue
			}
			targets = append(targets, uid)
		}
	} else {
		for _, st := range p.cfg.Pool.List() {
			if st.Disabled {
				continue
			}
			if st.DeviceUntrusted {
				skipped++
				continue
			}
			if st.Reason != "risk_lock" && st.Reason != "model_restricted" {
				continue
			}
			if p.cfg.Pool.AuthByUID(st.UID) == nil {
				skipped++
				continue
			}
			targets = append(targets, st.UID)
		}
	}
	if len(targets) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": batchJob{
			Kind: batchKindProbe, Label: "批量测活", Running: false, Skipped: skipped,
		}})
		return
	}

	job := p.batchTaskStart(batchKindProbe, "批量测活", len(targets)+skipped, 1500*time.Millisecond, 2500*time.Millisecond,
		func(j *batchJob, report func(uid, label string, okN, failN, skipN int, msg string), stop func() bool) error {
			p.batchJobSkipInit(j, skipped)
			for i, uid := range targets {
				if i > 0 && !batchSleep(stop, batchGap(1500*time.Millisecond, 2500*time.Millisecond)) {
					break
				}
				if stop() {
					break
				}
				label := p.batchLabel(uid)
				if st, ok := p.cfg.Pool.Status(uid); ok && st.DeviceUntrusted {
					report(uid, label, 0, 0, 1, "设备异常（device_session_mismatch），需重新登录后重新导入，测活无法恢复")
					continue
				}
				if p.cfg.Pool.AuthByUID(uid) == nil {
					report(uid, label, 0, 0, 1, "凭证不可用")
					continue
				}
				if passed, msg := p.probeOneAccount(uid); passed {
					report(uid, label, 1, 0, 0, msg)
				} else {
					report(uid, label, 0, 1, 0, msg)
				}
			}
			return nil
		})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}

func probeErrKind(err error) upstream.ErrKind {
	var ue *upstream.Error
	if errors.As(err, &ue) {
		return ue.Kind
	}
	var se *upstream.StreamError
	if errors.As(err, &se) {
		return se.Kind()
	}
	return upstream.ErrNone
}
