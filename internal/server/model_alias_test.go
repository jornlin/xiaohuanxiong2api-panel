package server

import (
	"testing"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// TestModelAliasTargetsExist 别名表的目标必须是上游目录里**真实存在**的模型。
//
// 这条是被真实故障逼出来的：2026-12-12 上游目录里已经没有 raccoon-chat-ml-5-5，
// 而别名表 6 个条目全指向它，客户端写死 gpt-4o 的请求注定 unknown_model。
// 文件头注释本来就写着「只登记目标确实存在的映射」，但没有测试兜着，就烂了。
func TestModelAliasTargetsExist(t *testing.T) {
	// 新客户端的目录里就是兜底表（models.go 的 staticModels）：这是「一定存在」的集合。
	known := map[string]bool{}
	for _, m := range upstream.New().Catalog() {
		known[m.ID] = true
		known[m.UpstreamKey] = true
	}
	if !known[upstream.DefaultConfigName] {
		t.Fatalf("默认模型 %q 不在兜底目录里，别名没有安全目标", upstream.DefaultConfigName)
	}

	for realm, table := range modelAliases {
		for from, to := range table {
			if to == "" {
				t.Errorf("[%s] %s → 空目标", realm, from)
				continue
			}
			if !known[to] {
				t.Errorf("[%s] %s → %q 不在可用的模型集合里（上游会回 unknown_model）", realm, from, to)
			}
		}
	}

	// claude-* 走前缀落到旗舰模型，同样必须存在。
	for _, realm := range []string{auth.RealmCN, auth.RealmIntl} {
		if to, ok := aliasModel(realm, "claude-sonnet-4-5"); !ok || !known[to] {
			t.Errorf("[%s] claude-* 别名目标 %q 不在可用集合里", realm, to)
		}
		// 常见客户端写死的名字都要能解析出来（解析失败会被当成未知模型直接 400）。
		for _, name := range []string{"gpt-4o", "gpt-4o-mini", "gpt-4.1", "gpt-4", "gpt-3.5-turbo", "gpt-5"} {
			if _, ok := aliasModel(realm, name); !ok {
				t.Errorf("[%s] %s 没有别名映射", realm, name)
			}
		}
	}
}
