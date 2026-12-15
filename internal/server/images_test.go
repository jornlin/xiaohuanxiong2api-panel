package server

import (
	"strings"
	"testing"
)

// 上游对 <1024² 的 size 直接 400（实测 512x512 被拒），网关必须归一而不是透传。
func TestImageSizeUsable(t *testing.T) {
	cases := []struct {
		size string
		want bool
	}{
		{"512x512", false},
		{"768x768", false},
		{"1024x1024", true},
		{"1536x1024", true},
		{"1024x1536", true},
		{"", false},
		{"garbage", false},
		{"0x0", false},
	}
	for _, c := range cases {
		if got := imageSizeUsable(c.size); got != c.want {
			t.Errorf("imageSizeUsable(%q) = %v, want %v", c.size, got, c.want)
		}
	}
}

// 过小的 size 必须被替换成默认值，且 n 恒为 1、response_format 恒为 b64_json
// （上游 url 字段实测恒为 null，只有 b64 可用）。
func TestImageUpstreamPayloadNormalizes(t *testing.T) {
	// 入站体不带 n / response_format 这些字段（imageRequest 不声明它们，
	// 出站体恒固定为 n=1 / b64_json）。
	out := imageUpstreamPayload(imageRequest{Prompt: "a cat", Size: "512x512"})
	if out["size"] != defaultImageSize {
		t.Errorf("size = %v, want %s", out["size"], defaultImageSize)
	}
	if out["n"] != 1 {
		t.Errorf("n = %v, want 1（上游多张无效）", out["n"])
	}
	if out["response_format"] != "b64_json" {
		t.Errorf("response_format = %v, want b64_json", out["response_format"])
	}
	if out["prompt"] != "a cat" {
		t.Errorf("prompt = %v", out["prompt"])
	}
	if _, ok := out["quality"]; ok {
		t.Errorf("未指定 quality 时不应出现在出站体里")
	}
}

func TestImageUpstreamPayloadKeepsValidSize(t *testing.T) {
	out := imageUpstreamPayload(imageRequest{Prompt: "x", Size: "1536x1024", Quality: "high"})
	if out["size"] != "1536x1024" {
		t.Errorf("size = %v, want 1536x1024", out["size"])
	}
	if out["quality"] != "high" {
		t.Errorf("quality = %v, want high", out["quality"])
	}
}

// multipart 里 size 字段必须能被替换（图生图沿用 chat 的 512 会 400）。
func TestReplaceImageEditField(t *testing.T) {
	boundary := "----gen123"
	body := "--" + boundary + "\r\n" +
		"Content-Disposition: form-data; name=\"prompt\"\r\n\r\nadd a circle\r\n" +
		"--" + boundary + "\r\n" +
		"Content-Disposition: form-data; name=\"size\"\r\n\r\n512x512\r\n" +
		"--" + boundary + "--\r\n"
	out := string(replaceImageEditField([]byte(body), boundary, "size", "1024x1024"))
	if !strings.Contains(out, "1024x1024") {
		t.Errorf("size 未替换：%s", out)
	}
	if strings.Contains(out, "512x512") {
		t.Errorf("旧 size 残留：%s", out)
	}
	if !strings.Contains(out, "add a circle") {
		t.Errorf("prompt 被破坏：%s", out)
	}
}

// 字段不存在时不得改动原体（上游对缺省 size 有自己的默认值）。
func TestReplaceImageEditFieldAbsent(t *testing.T) {
	boundary := "----gen123"
	body := "--" + boundary + "\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nhi\r\n--" + boundary + "--\r\n"
	out := replaceImageEditField([]byte(body), boundary, "size", "1024x1024")
	if string(out) != body {
		t.Errorf("字段不存在时不应改写请求体")
	}
}

func TestPeekImageEditForm(t *testing.T) {
	boundary := "----gen123"
	body := "--" + boundary + "\r\n" +
		"Content-Disposition: form-data; name=\"prompt\"\r\n\r\nadd a circle\r\n" +
		"--" + boundary + "\r\n" +
		"Content-Disposition: form-data; name=\"size\"\r\n\r\n1024x1024\r\n" +
		"--" + boundary + "\r\n" +
		"Content-Disposition: form-data; name=\"image\"; filename=\"a.png\"\r\n" +
		"Content-Type: image/png\r\n\r\nPNGDATA\r\n" +
		"--" + boundary + "--\r\n"
	prompt, size, err := peekImageEditForm([]byte(body), boundary)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if prompt != "add a circle" || size != "1024x1024" {
		t.Errorf("prompt=%q size=%q", prompt, size)
	}
}
