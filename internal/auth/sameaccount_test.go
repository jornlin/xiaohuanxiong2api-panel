package auth

import "testing"

// TestSameAccountMatrix 本地（uid + 档案 platform_user_id）× 上游（/user_info id + JWT sub）
// 两套 id 交叉匹配：任一组相同即同一人，真串号才 false。
func TestSameAccountMatrix(t *testing.T) {
	pu := "pu-01a28ffd-6aef-769e-99b8-b43bf2a14f31"
	num := "8741899"
	cases := []struct {
		name  string
		local *Auth
		fresh *Auth
		want  bool
	}{
		{"本地 pu / 上游只给数字 id → JWT sub 匹配", &Auth{Data: Data{UID: pu}}, &Auth{Data: Data{UID: num, PlatformUserID: pu}}, true},
		{"本地 pu / 上游只给数字 id 且 sub 丢失 → 真不匹配", &Auth{Data: Data{UID: pu}}, &Auth{Data: Data{UID: num}}, false},
		{"本地数字 uid / 上游数字 id 匹配", &Auth{Data: Data{UID: num}}, &Auth{Data: Data{UID: num, PlatformUserID: pu}}, true},
		{"本地数字 uid + 档案 pu / 上游只给 pu → 匹配", &Auth{Data: Data{UID: num, PlatformUserID: pu}}, &Auth{Data: Data{UID: pu}}, true},
		{"本地 pu / 上游数字 id 是另一个人的 → 真串号", &Auth{Data: Data{UID: pu}}, &Auth{Data: Data{UID: "9999999", PlatformUserID: "pu-other"}}, false},
		{"上游什么 id 都没给 → 放行（没法判）", &Auth{Data: Data{UID: pu}}, &Auth{Data: Data{}}, true},
		{"本地没有任何 id → 放行", &Auth{Data: Data{}}, &Auth{Data: Data{UID: num}}, true},
		{"空 fresh → false", &Auth{Data: Data{UID: pu}}, nil, false},
	}
	for _, c := range cases {
		if got := c.local.SameAccount(c.fresh); got != c.want {
			t.Errorf("%s: SameAccount = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestIdentityIDs 去空、去空白，保留两套 id。
func TestIdentityIDs(t *testing.T) {
	a := &Auth{Data: Data{UID: " pu-1 ", PlatformUserID: "8741899"}}
	ids := a.IdentityIDs()
	if len(ids) != 2 || ids[0] != "pu-1" || ids[1] != "8741899" {
		t.Errorf("IdentityIDs = %v", ids)
	}
	b := &Auth{Data: Data{UID: "8741899"}}
	if ids := b.IdentityIDs(); len(ids) != 1 || ids[0] != "8741899" {
		t.Errorf("IdentityIDs = %v", ids)
	}
}
