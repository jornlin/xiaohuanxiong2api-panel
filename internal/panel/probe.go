package panel

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// accountsProbe 批量测活：POST /panel/api/accounts/probe
//
// 只针对处于风控/模型受限状态（reason=risk_lock 或 model_restricted）的账号，
// 逐个发送最小化探活请求：
//   - risk_lock（200109）→ 非流式最小 chat 请求；
//   - model_restricted（200114）→ model_catalog（不消耗积分）。
//
// 成功：解除冷却、清零档位；仍 200109：保持/继续冷却；仍 200114：冷却到期后第 2 次
// 自动禁用；401/账号被封禁：立即禁用。请求体可选 {"uids":[...]} 指定账号。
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
				a := p.cfg.Pool.AuthByUID(uid)
				label := p.batchLabel(uid)
				if a == nil {
					report(uid, label, 0, 0, 1, "凭证不可用")
					continue
				}
				st, _ := p.cfg.Pool.Status(uid)
				reason := st.Reason
				var err error
				if reason == "model_restricted" {
					err = p.cfg.Upstream.ProbeModelAccess(a)
				} else {
					err = p.cfg.Upstream.ProbeChat(a)
				}
				if err == nil {
					p.cfg.Pool.ApplyProbeResult(uid, "ok")
					report(uid, label, 1, 0, 0, "已恢复，冷却已解除")
					continue
				}
				switch probeErrKind(err) {
				case upstream.ErrRiskLock:
					p.cfg.Pool.ApplyProbeResult(uid, "risk_lock")
					report(uid, label, 0, 1, 0, "仍被风控锁定（200109），继续冷却")
				case upstream.ErrAccountRestricted:
					if p.cfg.Pool.ApplyProbeResult(uid, "model_restricted") {
						report(uid, label, 0, 1, 0, "仍受限（200114），已自动禁用")
					} else {
						report(uid, label, 0, 1, 0, "仍受限（200114），继续冷却")
					}
				case upstream.ErrAccountDisabled:
					p.cfg.Pool.ApplyProbeResult(uid, "disabled")
					report(uid, label, 0, 1, 0, "上游已禁用账号，已自动禁用")
				case upstream.ErrSessionDead:
					p.cfg.Pool.ApplyProbeResult(uid, "session_dead")
					report(uid, label, 0, 1, 0, "凭证失效（401），已自动禁用")
				default:
					report(uid, label, 0, 1, 0, "测活失败："+publicErr(err))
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
