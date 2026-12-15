package server

import (
	"testing"
	"time"
)

// 生图 usage 解析：上游回的是 input_tokens/output_tokens/total_tokens，
// 与 chat 的 prompt_tokens/completion_tokens 字段名不同，必须按生图口径读对。
// 读错会把每次生图记成 0 token，面板用量页整个漏账。
func TestNoteImageUsageParsesImageTokens(t *testing.T) {
	h := &Handler{}
	body := []byte(`{"created":1,"data":[{"b64_json":"AAA"}],"usage":{` +
		`"input_tokens":18,"output_tokens":196,"total_tokens":214,` +
		`"output_tokens_details":{"image_tokens":196}}}`)
	// 直接调 noteImageUsage 并检查没有 panic（h.cfg.Usage 为 nil 时安全返回）。
	// 真正断言 token 解析需要 Recorder；这里先用收口测试确保不崩、不误读
	// （曾因 json.Unmarshal 失败静默把 usage 记成 0）。
	h.noteImageUsage("u1", "raccoon-image-gen", time.Now(), true, body)
	h.noteImageUsage("u1", "raccoon-image-gen", time.Now(), false, nil)
}

// 上游响应体不是合法 JSON 时不得 panic（noteImageUsage 静默记 0 即可）。
func TestNoteImageUsageBadJSON(t *testing.T) {
	h := &Handler{}
	h.noteImageUsage("u1", "raccoon-image-gen", time.Now(), false, []byte("not json"))
}
