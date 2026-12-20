package auth

import (
	"encoding/json"
	"testing"
)

// TestParseKeepsProfileFields 钉住「重启不丢资料」：Parse 必须覆盖 Data 的全部字段。
//
// 踩过的坑：Parse 曾用一份手写子集解析，漏了 phone / invited_by / 礼包日期与终态；
// 每次重启 LoadDir 都把它们丢掉，随后任意一次 SaveAtomic 就把文件覆盖成没有这些字段
// （手机号补完又消失、礼包反复重问上游）。
func TestParseKeepsProfileFields(t *testing.T) {
	raw := []byte(`{
		"access_token":"tok","refresh_token":"rt","uid":"u-1","nickname":"n",
		"phone":"13800000000","nation_code":"86","invited_by":"test01",
		"credit":123,"credit_at":"2026-11-19T10:00:00Z","checked_in":"2026-11-19",
		"desktop_grant_at":"2026-11-19","mobile_grant_at":"2026-11-19",
		"desktop_granted":true,"mobile_granted":true
	}`)
	a, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if a.Phone != "13800000000" || a.NationCode != "86" || a.InvitedBy != "test01" {
		t.Fatalf("资料字段丢失: %+v", a.Data)
	}
	if a.DesktopGrantAt != "2026-11-19" || !a.DesktopGranted || !a.MobileGranted {
		t.Fatalf("礼包标记丢失: %+v", a.Data)
	}
	if a.Credit != 123 || a.CheckedIn != "2026-11-19" {
		t.Fatalf("额度/checked_in 兼容字段丢失: %+v", a.Data)
	}

	// 往返：Snapshot → JSON → Parse 仍应保留全部字段（落盘再加载的真实路径）。
	b, err := json.Marshal(a.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	a2, err := Parse(b)
	if err != nil {
		t.Fatalf("Parse(round-trip): %v", err)
	}
	if a2.Phone != a.Phone || a2.InvitedBy != a.InvitedBy || a2.DesktopGranted != a.DesktopGranted ||
		a2.MobileGranted != a.MobileGranted || a2.DesktopGrantAt != a.DesktopGrantAt {
		t.Fatalf("往返后字段丢失: %+v", a2.Data)
	}
}

// TestParseKeepsExportArchive 钉住「导出档案字段不丢」：注册资料 / 积分快照 / 邀请归因 /
// 原始导出在 Parse → Snapshot → JSON → Parse 往返后原样保留（老字段一个不少）。
func TestParseKeepsExportArchive(t *testing.T) {
	raw := []byte(`{
		"access_token":"tok","refresh_token":"rt","uid":"pu-1","nickname":"n",
		"register_time":"2026-12-20T04:29:53+08:00","login_at":"2026-12-20T04:29:56",
		"session_id":"ses-1","office_identity":"personal","invited_by_phone":"13800000003",
		"available_points":9000,"reward_points":9000,"expected_points":12500,
		"platform_user_id":"pu-1","password_status":"set","user_status":"normal",
		"invite_code":"01a00000000000000000000000test01","owner_type":"users","owner_id":"8740000",
		"export_invites":[{"phone":"13800000004","at":"2026-12-20 04:31:43","points":3500}],
		"model_health_healthy":true,
		"export_raw":{"phone":"13800000001"}
	}`)
	a, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if a.SessionID != "ses-1" || a.OfficeIdentity != "personal" || a.InvitedByPhone != "13800000003" ||
		a.AvailablePoints != 9000 || a.RewardPoints != 9000 || a.ExpectedPoints != 12500 ||
		a.InviteCode != "01a00000000000000000000000test01" || a.OwnerID != "8740000" ||
		a.ModelHealthHealthy == nil || !*a.ModelHealthHealthy || len(a.ExportInvites) != 1 ||
		len(a.ExportRaw) == 0 {
		t.Fatalf("档案字段丢失: %+v", a.Data)
	}
	b, err := json.Marshal(a.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	a2, err := Parse(b)
	if err != nil {
		t.Fatalf("Parse(round-trip): %v", err)
	}
	if a2.SessionID != a.SessionID || a2.AvailablePoints != a.AvailablePoints || a2.InviteCode != a.InviteCode ||
		a2.ModelHealthHealthy == nil || *a2.ModelHealthHealthy != *a.ModelHealthHealthy ||
		len(a2.ExportInvites) != 1 || len(a2.ExportRaw) == 0 ||
		a2.OwnerType != a.OwnerType || a2.OwnerID != a.OwnerID || a2.InvitedByPhone != a.InvitedByPhone ||
		a2.ExpectedPoints != a.ExpectedPoints || a2.DesktopGrantExpire != a.DesktopGrantExpire {
		t.Fatalf("往返后档案字段丢失: %+v", a2.Data)
	}
	// Snapshot 必须包含 owner 字段（早先漏在 snapshotLocked 里：余额刷新落盘就把它们冲掉了）。
	if a.Snapshot().OwnerID != "8740000" || a.Snapshot().OwnerType != "users" {
		t.Fatalf("Snapshot 丢 owner: %+v", a.Snapshot())
	}
}

// TestInheritKeepsExportArchive 重登（新凭证没有档案字段）时从旧凭证继承档案。
func TestInheritKeepsExportArchive(t *testing.T) {
	old := &Auth{Data: Data{InviteCode: "code-1", AvailablePoints: 9000, ExportRaw: json.RawMessage(`{"a":1}`)}}
	nw := &Auth{Data: Data{AccessToken: "new"}}
	nw.InheritCredentialsFrom(old)
	if nw.InviteCode != "code-1" || nw.AvailablePoints != 9000 || len(nw.ExportRaw) == 0 {
		t.Fatalf("继承丢档案字段: %+v", nw.Data)
	}
}

// TestParseBackfillsArchiveFromRaw 只有部分档案字段的旧文件（首次导入在旧二进制上落下），
// 只要带着 export_raw，Parse 就要把 owner_id / 礼包终态等补齐。
func TestParseBackfillsArchiveFromRaw(t *testing.T) {
	raw := []byte(`{
		"access_token":"tok","refresh_token":"rt","uid":"pu-1","nickname":"n",
		"export_raw":{
			"phone":"13800000001",
			"register_time":"2026-12-20T04:29:53+08:00","login_at":"2026-12-20T04:29:56",
			"session_id":"ses-1","office_identity":"personal","source":"protocol",
			"points":{"available_points":9000,"reward_points":9000,"monthly_points":0,"topup_points":0,
				"enterprise_topup_points":0,"enterprise_reserved":false,"topup_frozen":false,
				"owner_type":"users","owner_id":8740000},
			"extra":{
				"desktop_onboarding":{"desktop":{"granted":true,"expire_at":"2027-12-20T04:29:56+08:00"},
					"mobile":{"granted":true,"expire_at":"2027-12-20T04:29:56+08:00"}},
				"model_health":{"checked":true,"healthy":true},
				"invite":{"invite_code":"test01","invited_by":"13800000003","used_code":"test02"},
				"invites":[{"phone":"13800000004","points":3500}],"expected_points":12500
			}
		}
	}`)
	a, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if a.OwnerID != "8740000" || a.OwnerType != "users" {
		t.Fatalf("owner 未从 export_raw 回填: %q/%q", a.OwnerID, a.OwnerType)
	}
	if !a.DesktopGranted || !a.MobileGranted || a.DesktopGrantExpire == "" || a.MobileGrantExpire == "" {
		t.Fatalf("礼包终态未回填: %+v", a.Data)
	}
	if a.InviteCode != "test01" || a.InvitedByPhone != "13800000003" || a.ExpectedPoints != 12500 ||
		len(a.ExportInvites) != 1 || a.ModelHealthHealthy == nil || !*a.ModelHealthHealthy ||
		a.RegisterTime == "" || a.SessionID != "ses-1" || a.ExportSource != "protocol" {
		t.Fatalf("档案字段未回填: %+v", a.Data)
	}
	if a.AvailablePoints != 9000 {
		t.Fatalf("积分快照未回填: %d", a.AvailablePoints)
	}
}
