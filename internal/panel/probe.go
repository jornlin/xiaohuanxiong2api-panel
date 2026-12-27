package panel

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// isRestrictedDisabled 判断账号是否是「200114 模型服务受限」自动禁用的账号。
// 这类账号可在面板「复测禁用」里用最小 chat 请求复测，恢复后自动重新启用。
func isRestrictedDisabled(st pool.Status) bool {
	return st.Disabled && (st.RestrictedStreak >= 2 || strings.HasPrefix(st.Reason, "200114"))
}

// probeOneAccount 对单个账号发一次最小探活请求并应用结果，返回 (是否通过, 提示文案)。
//
// 统一走非流式最小 chat 请求（消耗极少量积分）：200114 账号的 model_catalog 仍返回 200
// （2026-12-27 实测 45 个 200114 账号全部 200），只有 chat 才能真实反映模型服务是否可用。
//   - 正常/冷却账号：成功解除冷却；200109 保持/继续冷却；200114 连续两次自动禁用。
//   - 禁用账号（仅 200114 自动禁用，见 accountsProbe include_disabled）：成功自动重新启用；
//     失败保持禁用原状，不重复升档/写日志。
//
// 批量测活（accountsProbe）、复测禁用（accountsProbe include_disabled）与单号测活
// （accountProbe）共用这一套判定与记账。
func (p *Panel) probeOneAccount(uid string) (bool, string) {
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return false, "凭证不可用"
	}
	st, _ := p.cfg.Pool.Status(uid)
	err := p.cfg.Upstream.ProbeChat(a)
	if err == nil {
		if st.Disabled {
			p.cfg.Pool.Enable(uid)
			return true, "已恢复，已重新启用"
		}
		p.cfg.Pool.ApplyProbeResult(uid, "ok")
		if st.Cooling {
			return true, "已恢复，冷却已解除"
		}
		return true, "测活通过，账号可用"
	}
	if st.Disabled {
		switch probeErrKind(err) {
		case upstream.ErrAccountRestricted:
			return false, "仍受限（200114），保持禁用"
		case upstream.ErrRiskLock:
			return false, "仍被风控锁定（200109），保持禁用"
		case upstream.ErrAccountDisabled:
			return false, "上游已禁用账号，保持禁用"
		case upstream.ErrSessionDead:
			return false, "凭证失效（401），保持禁用"
		default:
			return false, "测活失败：" + publicErr(err)
		}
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
// 200114 自动禁用的账号也可单独复测（成功则重新启用）；其他禁用原因返回 409。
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
	if st.Disabled && !isRestrictedDisabled(st) {
		writeErr(w, http.StatusConflict, "account disabled")
		return
	}
	passed, msg := p.probeOneAccount(uid)
	log.Printf("panel: 单号测活 uid=%s passed=%v（%s）", uid, passed, msg)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "passed": passed, "message": msg})
}

// accountsProbe 批量测活：POST /panel/api/accounts/probe
//
// 默认只针对处于风控/模型受限状态（reason=risk_lock 或 model_restricted）的未禁用账号；
// 请求体 {"include_disabled":true} 时改为复测「200114 自动禁用」的账号（kind=rescue），
// 探活通过会自动重新启用。逐个发送最小化探活请求（判定见 probeOneAccount）。
// 请求体可选 {"uids":[...]} 指定账号（仅默认模式生效）。
func (p *Panel) accountsProbe(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UIDs            []string `json:"uids"`
		IncludeDisabled bool     `json:"include_disabled"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req)

	kind, label := batchKindProbe, "批量测活"
	if req.IncludeDisabled {
		kind, label = batchKindRescue, "复测禁用"
	}
	targets := make([]string, 0, 16)
	skipped := 0
	if req.IncludeDisabled {
		for _, st := range p.cfg.Pool.List() {
			if !isRestrictedDisabled(st) {
				continue
			}
			if p.cfg.Pool.AuthByUID(st.UID) == nil {
				skipped++
				continue
			}
			targets = append(targets, st.UID)
		}
	} else if len(req.UIDs) > 0 {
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
			Kind: kind, Label: label, Running: false, Skipped: skipped,
		}})
		return
	}

	job := p.batchTaskStart(kind, label, len(targets)+skipped, 1500*time.Millisecond, 2500*time.Millisecond,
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
