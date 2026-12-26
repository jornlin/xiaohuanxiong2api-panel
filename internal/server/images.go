// images.go OpenAI 兼容的生图端点：POST /v1/images/generations 与 /v1/images/edits。
//
// 与 chatCompletions 共用同一套账号池（选号 / 在途名额 / 冷却 / 轮转），只是出站换成
// upstream.ImageGen。三条与对话不同的地方：
//   - 超时：生图 low 17–35s / high 110–260s，upstream 侧用独立 300s 与独立 Transport；
//   - 失败语义：上游繁忙回 502，这是可重试错误 → 换号退避，而不是罚号；
//   - 台账：生图也计积分（上游 usage 里有 image_tokens），必须记进 usage，否则面板漏账。
package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/usage"
)

// imageRequest 入站体。只声明网关真正会读的字段：model / n / response_format
// 上游都不认（n 恒为 1 —— 上游多张无效；response_format 恒为 b64_json —— 上游
// url 字段实测恒为 null），json.Unmarshal 默认忽略未知字段，不声明也能收。
type imageRequest struct {
	Prompt  string `json:"prompt"`
	Size    string `json:"size"`
	Quality string `json:"quality"`
}

// maxImageEditsBytes 图生图请求体上限：一张 1024² PNG 约 1–2MB，多图参考按 24MB 兜底。
const maxImageEditsBytes = 24 << 20

// defaultImageSize 上游最小像素预算约等于 1024²：512x512 会被上游 400 拒绝，
// 所以缺省与非法值都回落 1024x1024，而不是把 400 甩给调用方。
const defaultImageSize = "1024x1024"

// imagesGenerations 文生图。
func (h *Handler) imagesGenerations(w http.ResponseWriter, r *http.Request) {
	body, err := readCappedBody(r)
	if errors.Is(err, errBodyTooLarge) {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 8MB limit")
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var req imageRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "bad json: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Prompt) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "prompt is required")
		return
	}
	payload, err := json.Marshal(imageUpstreamPayload(req))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	h.runImage(w, r, payload, upstream.ImageModel, "")
}

// imagesEdits 图生图：入站 multipart 原样透传给上游（字段名 image/prompt/size 两边一致），
// 只把 size 补成合法值，避免上游因尺寸过小 400。
func (h *Handler) imagesEdits(w http.ResponseWriter, r *http.Request) {
	body, err := readImageEditsBody(r)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "content-type must be multipart/form-data")
		return
	}
	prompt, size, err := peekImageEditForm(body, params["boundary"])
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if strings.TrimSpace(prompt) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "prompt is required")
		return
	}
	if size == "" || !imageSizeUsable(size) {
		// 尺寸由网关补：上游对 <1024² 的请求直接 400，而客户端常常沿用 chat 的 512。
		body = replaceImageEditField(body, params["boundary"], "size", defaultImageSize)
	}
	// 上游 edits 只认 multipart：把原始 Content-Type（含 boundary）一路带到出站。
	h.runImage(w, r, body, upstream.ImageModel, r.Header.Get("Content-Type"))
}

// runImage 是两条入口共用的轮转主体：选号 → 出站 → 分类记账 → 写响应。
func (h *Handler) runImage(w http.ResponseWriter, r *http.Request, payload []byte, model, contentType string) {
	if h.cfg.ProxyPool != nil {
		h.cfg.ProxyPool.BeginRequest()
		defer h.cfg.ProxyPool.EndRequest(0)
	}
	tried := map[string]bool{}
	var lastErr error
	// 请求记录（面板运行日志 / 请求表）与 chat 同一套 reqTrace：模型名写进 trace，
	// 否则那两页里生图请求的模型列是空的。
	if tr := traceFrom(r); tr != nil {
		tr.Model = model
	}
	for attempt := 0; ; attempt++ {
		if r.Context().Err() != nil {
			return
		}
		if attempt >= h.retryBudget(lastErr) {
			break
		}
		acct, release := h.acquireAccount(r.Context(), tried, "", "")
		if acct == nil {
			break
		}
		tried[acct.UID] = true
		tr := traceFrom(r)
		tr.noteAttempt(acct)
		started := time.Now()

		// 与 chat 一致：闸门 + 最小出站间隔。生图虽慢但同样会触发上游频率限制，
		// 高并发时不排队会成批吃 429/502（chat 早已用这两道闸门摊平并发尖峰）。
		h.cfg.Upstream.WaitSendSlot(r.Context())
		if r.Context().Err() != nil {
			release()
			return
		}

		// 出站、记账、释放都在这个闭包里完成：release 用 defer，panic 也不会漏在途名额
		// （与 chat 的 attempt 同一写法——顺序 release 遇到 panic 会把名额永久占住）。
		var out []byte
		var proxyAddr string
		var err error
		// 记录本次尝试实际出口（失败/成功都记到轨迹，便于运行日志区分代理/直连）。
		defer func() {
			if tr != nil {
				if proxyAddr != "" {
					tr.Proxy = proxyAddr
					tr.Proxied = true
				}
				if n := len(tr.Trail); n > 0 && tr.Trail[n-1].Proxy == "" {
					tr.Trail[n-1].Proxy = proxyAddr
				}
			}
		}()
		func() {
			defer release()
			// 生图与对话一样要保证 token 有效：过期号会让上游直接 401。
			if _, rerr := h.cfg.Upstream.RefreshTokenIfNeeded(acct, h.cfg.RefreshSkew); rerr != nil {
				err = rerr
				return
			}
			if contentType == "" {
				out, proxyAddr, err = h.cfg.Upstream.ImageGenAddr(r.Context(), acct, payload)
			} else {
				out, proxyAddr, err = h.cfg.Upstream.ImageEditAddr(r.Context(), acct, contentType, payload)
			}
		}()
		if err != nil {
			tr.finishAttempt(err)
			var ue *upstream.Error
			if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
				// 刷新 token 失败（ErrSessionDead）才记账号失效；出站 401 也走这里。
				h.cfg.Pool.NoteSessionDead(acct.UID)
			} else if errors.As(err, &ue) && ue.Kind != upstream.ErrClient && ue.Kind != upstream.ErrNone {
				// 非业务错误：按分类表罚号（5xx/繁忙/超时都不罚，见 noteFailure）。
				h.noteFailure(acct.UID, ue.Kind, ue.RetryAfterSecs)
			} else if !errors.As(err, &ue) {
				h.noteFailure(acct.UID, upstream.ErrServer, 0)
			}
			h.noteImageUsage(acct.UID, model, started, false, nil)
			lastErr = err
			if !retryable(err) || attempt+1 >= h.retryBudget(err) {
				break
			}
			if !h.retryBackoff(r.Context(), attempt) {
				return
			}
			continue
		}
		tr.finishAttempt(nil)
		h.cfg.Pool.NoteSuccess(acct.UID)
		h.noteProxySuccess(proxyAddr, nil)
		h.noteImageUsage(acct.UID, model, started, true, out)
		if tr != nil {
			if tr.TTFBMs == 0 {
				tr.TTFBMs = time.Since(tr.Start).Milliseconds()
			}
			if tr.UpTTFBMs == 0 {
				tr.UpTTFBMs = time.Since(started).Milliseconds()
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
		return
	}
	writeFinalUpstreamError(w, lastErr)
}

// imageUpstreamPayload 把入站体归一成上游认识的形状。
//
// 上游只认 prompt/size/quality/n/response_format，且 size 有最小像素预算；
// n 恒为 1（上游多张无效，调用方要几张就发几次），response_format 缺省 b64_json
// —— 上游 url 字段实测恒为 null，只有 b64 可用。
func imageUpstreamPayload(req imageRequest) map[string]any {
	size := req.Size
	if !imageSizeUsable(size) {
		size = defaultImageSize
	}
	out := map[string]any{
		"prompt":          req.Prompt,
		"size":            size,
		"n":               1,
		"response_format": "b64_json",
	}
	if req.Quality != "" {
		out["quality"] = req.Quality
	}
	return out
}

// imageSizeUsable 判断 size 是否可能通过上游的最小像素预算。
//
// 实测 512x512 被拒（"below the current minimum pixel budget"），1024x1024 与
// 1536x1024 通过。上游按面积算预算，这里用 1024x1024 的面积做下限；解析失败也算不可用。
func imageSizeUsable(size string) bool {
	size = strings.TrimSpace(size)
	parts := strings.Split(strings.ToLower(size), "x")
	if len(parts) != 2 {
		return false
	}
	w, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return false
	}
	return w*h >= 1024*1024
}

// readImageEditsBody 读图生图请求体（独立上限，比 chat 的 8MB 宽）。
func readImageEditsBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxImageEditsBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxImageEditsBytes {
		return nil, errors.New("request body exceeds 24MB limit")
	}
	return body, nil
}

// peekImageEditForm 从 multipart 体里取 prompt 与 size（不落盘，只读文本字段）。
func peekImageEditForm(body []byte, boundary string) (prompt, size string, err error) {
	if boundary == "" {
		return "", "", errors.New("missing multipart boundary")
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", "", err
		}
		if part.FileName() != "" {
			// 图片二进制不解析：只消费掉，避免阻塞后续文本字段。
			_, _ = io.Copy(io.Discard, part)
			continue
		}
		switch part.FormName() {
		case "prompt":
			raw, _ := io.ReadAll(io.LimitReader(part, 64<<10))
			prompt = string(raw)
		case "size":
			raw, _ := io.ReadAll(io.LimitReader(part, 64))
			size = strings.TrimSpace(string(raw))
		default:
			_, _ = io.Copy(io.Discard, part)
		}
	}
	return prompt, size, nil
}

// replaceImageEditField 在 multipart 体里替换一个文本字段（size）。
//
// 只在字段存在时替换；不存在时不动原体——上游对缺省 size 有自己的默认值，
// 网关不该凭猜测改写调用方的请求。
func replaceImageEditField(body []byte, boundary, field, value string) []byte {
	if boundary == "" {
		return body
	}
	marker := []byte("name=\"" + field + "\"")
	idx := bytes.Index(body, marker)
	if idx < 0 {
		return body
	}
	// 字段头以 \r\n\r\n 结束，值到下一个 \r\n--boundary 为止。
	headEnd := bytes.Index(body[idx:], []byte("\r\n\r\n"))
	if headEnd < 0 {
		return body
	}
	valueStart := idx + headEnd + 4
	next := bytes.Index(body[valueStart:], []byte("\r\n--"+boundary))
	if next < 0 {
		return body
	}
	valueEnd := valueStart + next
	out := make([]byte, 0, len(body)+len(value))
	out = append(out, body[:valueStart]...)
	out = append(out, value...)
	out = append(out, body[valueEnd:]...)
	return out
}

// noteImageUsage 把一次生图尝试记进用量台账。
//
// 生图上游回 usage（total/input/output + output_tokens_details.image_tokens），
// 与 chat 同口径：优先取 total，其次 pt+ct；image_tokens 单独记在 completion 侧
// （它就是这次的实际产出计量）。
func (h *Handler) noteImageUsage(uid, model string, started time.Time, ok bool, respBody []byte) {
	latencyMs := time.Since(started).Milliseconds()
	if latencyMs < 1 {
		latencyMs = 1
	}
	d := usage.Delta{LatencyMs: latencyMs, HasLatency: true}
	if len(respBody) > 0 {
		var resp map[string]any
		if json.Unmarshal(respBody, &resp) == nil {
			if u, isMap := resp["usage"].(map[string]any); isMap {
				if tt, has := numField(u, "total_tokens"); has {
					d.TotalTokens, d.HasTotal = tt, true
				}
				if it, has := numField(u, "input_tokens"); has {
					d.PromptTokens, d.HasPromptTokens = it, true
				}
				if ot, has := numField(u, "output_tokens"); has {
					d.CompletionTokens, d.HasCompletion = ot, true
					if ot > 0 {
						d.TokensPerSecond, d.HasTPS = float64(ot)*1000/float64(latencyMs), true
					}
				}
			}
		}
	}
	if h.cfg.Usage != nil {
		h.cfg.Usage.Add(time.Now(), uid, model, d, ok)
	}
}
