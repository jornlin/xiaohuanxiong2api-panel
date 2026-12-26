package upstream

import (
	"crypto/sha256"
	"encoding/hex"
	"io"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// ProbeChat 发送一次最小化的非流式对话请求，用于判断账号是否已从风控/模型受限中恢复。
// 会消耗极少量 token；仅在用户主动「批量测活」或冷却到期后的恢复检测时调用。
func (c *Client) ProbeChat(a *auth.Auth) error {
	body := []byte(`{"model":"` + DefaultConfigName + `","messages":[{"role":"user","content":"ping"}],"max_tokens":64,"stream":false}`)
	// 用官方形状的稳定会话头，避免探测请求因缺少会话关联被误判为异常调用。
	sum := sha256.Sum256([]byte("raccoon-probe-v1\x00" + a.UID))
	sid := "sess-0-" + hex.EncodeToString(sum[:4])
	headers := map[string]string{"X-RACCOON-Session-ID": sid, "X-RACCOON-Turn-ID": sid + "-turn-1"}
	rc, _, _, err := c.ChatStreamWithHeaders(a, body, "", headers)
	if err != nil {
		return err
	}
	defer rc.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(rc, 1<<20))
	return nil
}

// ProbeModelAccess 用模型目录接口探测账号的模型服务访问权限（不消耗积分）。
// 200114 账号级限制会让 model_catalog 返回 403；恢复后返回 200。
func (c *Client) ProbeModelAccess(a *auth.Auth) error {
	_, err := c.RefreshModels(a, true)
	return err
}
