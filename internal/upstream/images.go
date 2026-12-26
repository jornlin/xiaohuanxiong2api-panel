// images.go 生图转发：小浣熊 /api/web/llm/v2/images/gen 与 /images/edits 的代理。
//
// 上游形态（2026-12 实测）：POST {llm_base}/images/gen，JSON 体 {prompt,size,quality,n}，
// 返回 OpenAI 风格 {created,data:[{b64_json,...}],size,quality,usage}。后端是 LiteLLM 的
// raccoon-image-gen 模型组（Azure OpenAI ImageGen），**不认 model 字段**——传什么模型名都
// 走同一套生图后端。因此网关对外暴露的是「一个固定模型 raccoon-image-gen」，与 chat 目录解耦。
//
// 三个必须记住的实测约束：
//   - size 有最小像素预算：512x512 直接 400（"below the current minimum pixel budget"）。
//   - 耗时 low 17–35s、high 110–260s（实测），远超短请求超时 120s，所以单独用 ImageTimeout。
//   - 上游繁忙时回 502 "The service is temporarily busy"，是可重试错误，交由 handler 换号退避。
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

const (
	// ImageGenPath 文生图；ImageEditPath 图生图（multipart：image/prompt/size）。
	ImageGenPath  = "/images/gen"
	ImageEditPath = "/images/edits"

	// ImageModel 是对外暴露的固定模型名。上游不认 model，这个名字只是给客户端与台账一个
	// 稳定标识（/v1/models 里也用它），换成别的名字不影响出图。
	ImageModel = "raccoon-image-gen"

	// ImageTimeout 生图总超时。实测 high 110–260s、low 17–35s（再加排队），
	// 留到 300s；不能沿用 chat 的 120s 短请求超时（high 必然超）。
	ImageTimeout = 300 * time.Second

	// imageBodyLimit 单次生图响应上限：1024² low 约 1.4MB、high 约 2.2MB。
	// 默认 4MiB（do 的限长）对 high 已偏紧，这里留 16MiB。
	imageBodyLimit = 16 << 20
)

// ImageGen 转发一次文生图请求，返回补齐了 model/request_id 的响应体。
//
// payload 是已由调用方校验并序列化的 JSON（prompt/size/quality/n/response_format）。
// 上游 4xx 归 ErrClient（提示词/size 非法，换号无意义），5xx/502 归 ErrGateway
// （上游繁忙，可换号退避重试）。
func (c *Client) ImageGen(ctx context.Context, a *auth.Auth, payload []byte) ([]byte, error) {
	out, _, err := c.doImageAddr(ctx, a, ImageGenPath, "application/json", bytes.NewReader(payload), len(payload))
	return out, err
}

// ImageGenAddr 与 ImageGen 相同，额外返回本次实际使用的代理地址（空 = 直连）。
func (c *Client) ImageGenAddr(ctx context.Context, a *auth.Auth, payload []byte) ([]byte, string, error) {
	return c.doImageAddr(ctx, a, ImageGenPath, "application/json", bytes.NewReader(payload), len(payload))
}

// ImageEdit 转发一次图生图请求（multipart 体由调用方拼好）。
func (c *Client) ImageEdit(ctx context.Context, a *auth.Auth, contentType string, body []byte) ([]byte, error) {
	out, _, err := c.doImageAddr(ctx, a, ImageEditPath, contentType, bytes.NewReader(body), len(body))
	return out, err
}

// ImageEditAddr 与 ImageEdit 相同，额外返回本次实际使用的代理地址（空 = 直连）。
func (c *Client) ImageEditAddr(ctx context.Context, a *auth.Auth, contentType string, body []byte) ([]byte, string, error) {
	return c.doImageAddr(ctx, a, ImageEditPath, contentType, bytes.NewReader(body), len(body))
}

// doImage 是两条生图路径的共用实现：鉴权头、客户端身份头、独立超时、错误分类、元数据补齐。
func (c *Client) doImage(ctx context.Context, a *auth.Auth, path, contentType string, body io.Reader, size int) ([]byte, error) {
	out, _, err := c.doImageAddr(ctx, a, path, contentType, body, size)
	return out, err
}

func (c *Client) doImageAddr(ctx context.Context, a *auth.Auth, path, contentType string, body io.Reader, size int) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, ImageTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.llmBase()+path, body)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+a.JWT())
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	if size > 0 {
		req.Header.Set("Content-Length", fmt.Sprintf("%d", size))
	}
	// 与 chat 同一套客户端身份头：上游按设备/版本风控，生图与对话共用一份身份才不会
	// 出现「对话能过、生图被判异常」。
	for key, value := range c.clientIDHeaders() {
		req.Header.Set(key, value)
	}
	req.Header.Set("X-Request-Id", newRequestID())
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", c.currentUA())
	}

	lease, lerr := c.acquireLease(a)
	if lerr != nil {
		return nil, "", &Error{Kind: ErrServer, Status: 503, Msg: "代理池无可用槽位，且配置为不回退直连"}
	}
	imgClient, proxyAddr := c.leaseClient(lease, true)
	if proxyAddr == "" {
		imgClient = c.imageHTTPClient()
	}
	resp, err := imgClient.Do(req)
	if err != nil {
		if r := c.ProxyRouter(); r != nil && proxyAddr != "" {
			r.RecordFailure(proxyAddr, err)
		}
		lease.Release()
		if ctx.Err() != nil {
			// 超时：生图可能已在上游开始执行（已扣积分），归 ErrGateway 让调用方决定。
			return nil, "", &Error{Kind: ErrGateway, Status: http.StatusGatewayTimeout,
				Msg: "生图请求超时（" + ImageTimeout.String() + "）"}
		}
		return nil, "", &Error{Kind: ErrServer, Status: http.StatusBadGateway,
			Msg: "无法连接小浣熊生图服务，请检查网络或代理设置"}
	}
	defer resp.Body.Close()
	defer lease.Release()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, imageBodyLimit))
	if readErr != nil {
		return nil, "", &Error{Kind: ErrServer, Status: http.StatusBadGateway, Msg: "读取生图响应失败"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		kind := Classify(resp.StatusCode, string(raw))
		if r := c.ProxyRouter(); r != nil && proxyAddr != "" {
			if kind == ErrRiskLock || kind == ErrAccountRestricted || kind == ErrAccountDisabled {
				r.RecordRisk(proxyAddr)
			} else if resp.StatusCode >= 500 {
				r.RecordFailure(proxyAddr, fmt.Errorf("upstream HTTP %d", resp.StatusCode))
			}
		}
		return nil, "", &Error{
			Kind:   kind,
			Status: resp.StatusCode,
			Msg:    fmt.Sprintf("生图上游 HTTP %d: %s", resp.StatusCode, truncate(errorText(raw), 200)),
		}
	}
	out, err := injectImageMeta(raw, resp.Header.Get("X-Raccoon-Request-Id"))
	return out, proxyAddr, err
}

// injectImageMeta 补齐上游缺失的 model / request_id。
//
// 上游响应没有这两个字段，而 gen-image 这类调用方会把它们写进 manifest 做对账：
// 缺 model 时引擎会回退到命令行传入的名字，缺 request_id 则整列是 null，事后无法
// 用请求号去上游账单里对这笔消耗。补齐成本几乎为零，收益是「每张图都能追溯」。
func injectImageMeta(raw []byte, raccoonRequestID string) ([]byte, error) {
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		// 不是 JSON（理论上不会发生）：原样返回，别把能用的响应弄坏。
		return raw, nil
	}
	if _, ok := v["model"]; !ok {
		v["model"] = ImageModel
	}
	if _, ok := v["request_id"]; !ok {
		v["request_id"] = raccoonRequestID
	}
	out, err := json.Marshal(v)
	if err != nil {
		return raw, nil
	}
	return out, nil
}

// imageHTTPClient 生图专用 HTTP client：**不复用 c.HTTP**。
//
// 必须独立：c.HTTP.Transport 的 ResponseHeaderTimeout 是 chat 的 120s，而 high
// 实测 110–260s（low 17–35s）。复用会让网关在 120s 被 Transport 掐断、永远拿不到图
// （实测：直达 258s/112s 均成功，经网关 280s 无响应）。这里把首字节超时放到与
// 总超时同一档（ImageTimeout），总超时由 ctx 兜。
//
// 独立的 http.Transport：连接池参数（MaxIdleConns 等）按生图并发度自行设定，
// 与 chat 的连接池完全隔离（生图长连接不会挤占 chat 的连接额度）。
func (c *Client) imageHTTPClient() *http.Client {
	c.imageMu.Lock()
	defer c.imageMu.Unlock()
	if c.imageHTTP != nil {
		return c.imageHTTP
	}
	tr := &http.Transport{
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: ImageTimeout,
		ForceAttemptHTTP2:     true,
	}
	c.imageHTTP = &http.Client{Transport: tr}
	return c.imageHTTP
}
