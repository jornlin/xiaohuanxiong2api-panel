package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
)

// proxyStatus 代理池运行快照：GET /panel/api/proxy/status
func (p *Panel) proxyStatus(w http.ResponseWriter, r *http.Request) {
	if p.cfg.ProxyPool == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "enabled": false, "message": "代理池未启用（config.proxy.enabled=false）"})
		return
	}
	snap := p.cfg.ProxyPool.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "enabled": p.cfg.ProxyPool.Config().Enabled, "snapshot": snap})
}

// proxyRefreshBalance 立即向供应商拉取余额/剩余提取量：POST /panel/api/proxy/balance
func (p *Panel) proxyRefreshBalance(w http.ResponseWriter, r *http.Request) {
	if p.cfg.ProxyPool == nil {
		writeErr(w, http.StatusBadRequest, "代理池未启用（请先在「代理设置」填写供应商凭据并启用）")
		return
	}
	if err := p.cfg.ProxyPool.RefreshBalance(); err != nil {
		// 失败也回快照，面板能同时看到上次成功值与错误原因。
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "error": err.Error(), "snapshot": p.cfg.ProxyPool.Snapshot(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "snapshot": p.cfg.ProxyPool.Snapshot()})
}

// proxyRelease 人工释放代理 IP：POST /panel/api/proxy/release body {"addr":"..."}
func (p *Panel) proxyRelease(w http.ResponseWriter, r *http.Request) {
	if p.cfg.ProxyPool == nil {
		writeErr(w, http.StatusBadRequest, "代理池未启用")
		return
	}
	var req struct {
		Addr string `json:"addr"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	if strings.TrimSpace(req.Addr) == "" {
		writeErr(w, http.StatusBadRequest, "addr 必填")
		return
	}
	ok := p.cfg.ProxyPool.ReleaseIP(strings.TrimSpace(req.Addr), "manual")
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok})
}

// proxyRestore 恢复已释放未过期的代理 IP：POST /panel/api/proxy/restore body {"addr":"..."}
func (p *Panel) proxyRestore(w http.ResponseWriter, r *http.Request) {
	if p.cfg.ProxyPool == nil {
		writeErr(w, http.StatusBadRequest, "代理池未启用")
		return
	}
	var req struct {
		Addr string `json:"addr"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	addr := strings.TrimSpace(req.Addr)
	if addr == "" {
		writeErr(w, http.StatusBadRequest, "addr 必填")
		return
	}
	ok := p.cfg.ProxyPool.RestoreIP(addr)
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok})
}

// proxyEvents 代理 IP 生命周期日志（JSONL 尾部）：GET /panel/api/proxy/events?lines=200
func (p *Panel) proxyEvents(w http.ResponseWriter, r *http.Request) {
	lines := 200
	if v := r.URL.Query().Get("lines"); v != "" {
		if n, err := atoiSafe(v); err == nil && n > 0 && n <= 2000 {
			lines = n
		}
	}
	path := p.proxyLogPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": path, "events": []string{}})
		return
	}
	all := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": path, "events": all})
}

func (p *Panel) proxyLogPath() string {
	if p.cfg.ProxyPool != nil {
		return p.cfg.ProxyPool.LogPath()
	}
	return ""
}

func atoiSafe(s string) (int, error) {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, errBadNumber
		}
		n = n*10 + int(c-'0')
	}
	if n < 0 {
		return 0, errBadNumber
	}
	return n, nil
}

type badNumberError struct{}

func (badNumberError) Error() string { return "bad number" }

var errBadNumber = badNumberError{}
