package upstream

import (
	"crypto/sha256"
	"encoding/hex"
	"io"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// ProbeChat 发送一次最小化的非流式对话请求，用于判断账号是否已从风控/模型受限中恢复。
// 会消耗极少量 token；仅在用户主动「批量测活」「复测禁用」或冷却到期后的恢复检测时调用。
//
// 注意：200114（无权访问模型服务）账号的 model_catalog 接口仍返回 200（2026-12-27 实测
// 45 个 200114 账号全部 200），不能用它判断模型服务是否恢复；必须用最小 chat 请求。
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
