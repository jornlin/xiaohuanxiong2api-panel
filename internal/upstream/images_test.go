package upstream

import (
	"encoding/json"
	"testing"
)

// 上游响应没有 model/request_id，网关必须补齐：gen-image 把它们写进 manifest 做对账，
// 缺 model 时引擎回退到命令行模型名，缺 request_id 则整列为 null、事后无法对上账单。
func TestInjectImageMeta(t *testing.T) {
	raw := []byte(`{"created":1,"data":[{"b64_json":"AAA"}]}`)
	out, err := injectImageMeta(raw, "req-abc")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	var v map[string]any
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if v["model"] != ImageModel {
		t.Errorf("model = %v, want %s", v["model"], ImageModel)
	}
	if v["request_id"] != "req-abc" {
		t.Errorf("request_id = %v, want req-abc", v["request_id"])
	}
	// 原有字段必须保留
	data, _ := v["data"].([]any)
	if len(data) != 1 {
		t.Errorf("data 被破坏：%v", v["data"])
	}
}

// 上游已有字段时不得覆盖。
func TestInjectImageMetaKeepsExisting(t *testing.T) {
	raw := []byte(`{"model":"upstream-x","request_id":"up-1","data":[]}`)
	out, _ := injectImageMeta(raw, "req-abc")
	var v map[string]any
	_ = json.Unmarshal(out, &v)
	if v["model"] != "upstream-x" {
		t.Errorf("model 被覆盖：%v", v["model"])
	}
	if v["request_id"] != "up-1" {
		t.Errorf("request_id 被覆盖：%v", v["request_id"])
	}
}

// 非 JSON 原样返回，不能把能用的响应弄坏。
func TestInjectImageMetaNonJSON(t *testing.T) {
	raw := []byte("not json")
	out, err := injectImageMeta(raw, "req")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if string(out) != "not json" {
		t.Errorf("非 JSON 被改写：%s", out)
	}
}
