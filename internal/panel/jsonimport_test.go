package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// newJSONImportPanel 构造一个不收请求、不会打上游的面板（JSON 导入不应触达上游）。
func newJSONImportPanel(t *testing.T) (*Panel, *pool.Pool, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("JSON 导入不应访问上游：%s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	up.SetAPIHosts(srv.URL, srv.URL)
	p := pool.New("")
	dir := t.TempDir()
	pn := New(Config{Pool: p, Upstream: up, AuthDir: dir, Version: "test"})
	return pn, p, dir
}

const sampleExport = `{
  "phone": "13800000001",
  "login_account": "13800000001",
  "password": "Test-Pass-0001",
  "password_status": "set",
  "uid": "pu-00000000-0000-0000-0000-000000000001",
  "nickname": "13800000001(TestNickA)",
  "at": "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ0ZXN0LXVpZC0wMDAxIiwiZXhwIjoxODkzNDU2MDAwfQ.sig",
  "rt": "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ0ZXN0LXVpZC0wMDAxIiwiZXhwIjoxODkzNDU2MDAwfQ.sig",
  "token": "same",
  "access_token": "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ0ZXN0LXVpZC0wMDAxIiwiZXhwIjoxODkzNDU2MDAwfQ.sig",
  "refresh_token": "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ0ZXN0LXVpZC0wMDAxIiwiZXhwIjoxODkzNDU2MDAwfQ.sig",
  "session_id": "ses-00000000-0000-0000-0000-000000000001",
  "device_id": "dev0000000000000000-00000000-0000-0000-0000-000000000001",
  "office_identity": "personal",
  "office_org_name": "",
  "office_org_role": "",
  "register_time": "2026-12-20T04:29:53.612066+08:00",
  "login_at": "2026-12-20T04:29:56",
  "expires_at": 1893456000,
  "source": "protocol",
  "points": {"available_points": 9000, "daily_points": 0, "monthly_points": 0, "reward_points": 9000, "topup_points": 0, "enterprise_topup_points": 0, "total_chargeable_points": 9000, "enterprise_reserved": false, "topup_frozen": false, "owner_type": "users", "owner_id": 8740000},
  "user_info": {"created_at": "2026-12-20T04:29:53.612066+08:00", "email": "", "email_verified": false, "last_login_at": "2026-12-20T04:29:54.352399+08:00", "name": "TestNickA", "nation_code": "86", "password_status": "set", "phone": "138****0001", "platform_user_id": "pu-00000000-0000-0000-0000-000000000001", "status": "normal", "wechat_bindings": [], "wechat_bound": false},
  "extra": {
    "desktop_onboarding": {"desktop": {"granted": true, "points": 3000, "source": "desktop_login", "expire_at": "2027-12-20T04:29:56.023034677+08:00"}, "mobile": {"granted": true, "points": 3000, "source": "mobile_login", "expire_at": "2027-12-20T04:29:56.123747736+08:00"}},
    "model_health": {"checked": true, "healthy": true},
    "invite": {"invite_code": "01a00000000000000000000000test01", "invited_by": "13800000003", "used_code": "01a00000000000000000000000test02"},
    "invites": [{"phone": "13800000004", "at": "2026-12-20 04:31:43", "points": 3500}],
    "expected_points": 12500
  },
  "account": {"phone": "13800000001", "password": "Test-Pass-0001", "uid": "pu-00000000-0000-0000-0000-000000000001"}
}`

func TestJSONImportSingle(t *testing.T) {
	pn, p, dir := newJSONImportPanel(t)
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/json-import", sampleExport)
	if code != http.StatusOK {
		t.Fatalf("status = %d body = %v", code, body)
	}
	if body["imported"].(float64) != 1 || body["failed"].(float64) != 0 {
		t.Fatalf("汇总不对: %v", body)
	}
	uid := "pu-00000000-0000-0000-0000-000000000001"
	a := p.AuthByUID(uid)
	if a == nil {
		t.Fatalf("账号未入池")
	}
	snap := a.Snapshot()
	if snap.Password != "Test-Pass-0001" || snap.Phone != "13800000001" || snap.DeviceID != "dev0000000000000000-00000000-0000-0000-0000-000000000001" {
		t.Fatalf("关键字段丢失: %+v", snap)
	}
	if snap.InvitedBy != "01a00000000000000000000000test02" || snap.InvitedByPhone != "13800000003" || snap.InviteCode != "01a00000000000000000000000test01" {
		t.Fatalf("邀请归因丢失: invited_by=%q phone=%q code=%q", snap.InvitedBy, snap.InvitedByPhone, snap.InviteCode)
	}
	if snap.AvailablePoints != 9000 || snap.RewardPoints != 9000 || snap.AvailablePoints == 0 {
		t.Fatalf("积分快照丢失: %+v", snap)
	}
	if len(snap.ExportInvites) != 1 || snap.ExportInvites[0].Phone != "13800000004" || snap.ExportInvites[0].Points != 3500 {
		t.Fatalf("被邀请人记录丢失: %+v", snap.ExportInvites)
	}
	if len(snap.ExportRaw) == 0 || !json.Valid(snap.ExportRaw) {
		t.Fatalf("原始导出未保留")
	}
	if snap.SessionID != "ses-00000000-0000-0000-0000-000000000001" || snap.RegisterTime == "" || snap.LoginAt == "" || snap.ExportSource != "protocol" {
		t.Fatalf("档案字段丢失: %+v", snap)
	}
	if snap.DesktopGrantExpire == "" || snap.MobileGrantExpire == "" || snap.ExpectedPoints != 12500 {
		t.Fatalf("礼包/预期积分字段丢失: %+v", snap)
	}
	if snap.ModelHealthHealthy == nil || !*snap.ModelHealthHealthy {
		t.Fatalf("model_health 丢失")
	}
	if snap.ExpiresAt != 1893456000*1000 {
		t.Fatalf("expires_at 未按秒转毫秒: %d", snap.ExpiresAt)
	}
	// 磁盘文件：0600、含密码/档案、可被 auth.Parse 完整回读。
	path := filepath.Join(dir, auth.FileNameFor(uid))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("凭证文件未落盘: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("凭证文件权限应为 0600，得到 %o", info.Mode().Perm())
	}
	raw, _ := os.ReadFile(path)
	back, err := auth.Parse(raw)
	if err != nil {
		t.Fatalf("落盘文件无法回读: %v", err)
	}
	if back.Password != "Test-Pass-0001" || back.InviteCode != "01a00000000000000000000000test01" || len(back.ExportRaw) == 0 {
		t.Fatalf("回读丢字段: %+v", back.Snapshot())
	}
	// 池状态：积分立刻可见（不等余额刷新），礼包终态写上。
	st, ok := p.Status(uid)
	if !ok || !st.CreditsKnown || st.Credits != 9000 {
		t.Fatalf("池积分未回填: %+v ok=%v", st, ok)
	}
	if !back.DesktopGranted || !back.MobileGranted {
		t.Fatalf("礼包终态未写: desktop=%v mobile=%v", back.DesktopGranted, back.MobileGranted)
	}
}

func TestJSONImportBundleArrayAndEnvelope(t *testing.T) {
	pn, p, _ := newJSONImportPanel(t)
	// 数组形态：两份（第二份改 uid/phone）。
	second := strings.NewReplacer(
		"pu-00000000-0000-0000-0000-000000000001", "pu-second",
		"13800000001", "13800000002",
	).Replace(sampleExport)
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/json-import", "["+sampleExport+","+second+"]")
	if code != http.StatusOK || body["imported"].(float64) != 2 {
		t.Fatalf("数组导入失败: %d %v", code, body)
	}
	if len(p.List()) != 2 {
		t.Fatalf("入池数量 = %d", len(p.List()))
	}

	// 包对象形态：{"accounts":[…]}。
	pn2, p2, _ := newJSONImportPanel(t)
	code, body = call(t, pn2, http.MethodPost, "/panel/api/accounts/json-import", `{"accounts":[`+sampleExport+`]}`)
	if code != http.StatusOK || body["imported"].(float64) != 1 {
		t.Fatalf("包对象导入失败: %d %v", code, body)
	}
	if len(p2.List()) != 1 {
		t.Fatalf("包对象入池数量 = %d", len(p2.List()))
	}
}

func TestJSONImportPartialFailureAndMissingFields(t *testing.T) {
	pn, p, _ := newJSONImportPanel(t)
	// 一份好的 + 一份缺 token 的 + 一份缺 uid 的：好的照常导入，坏的计入 failed。
	bad1 := `{"uid":"pu-bad1","phone":"13800000001","nickname":"bad"}`
	bad2 := `{"access_token":"tok","rt":"rt","nickname":"bad2"}`
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/json-import", "["+sampleExport+","+bad1+","+bad2+"]")
	if code != http.StatusOK {
		t.Fatalf("status = %d body = %v", code, body)
	}
	if body["imported"].(float64) != 1 || body["failed"].(float64) != 2 {
		t.Fatalf("部分失败汇总不对: %v", body)
	}
	errs, _ := body["errors"].([]any)
	if len(errs) != 2 || !strings.Contains(errs[0].(string), "第 2 份") || !strings.Contains(errs[1].(string), "第 3 份") {
		t.Fatalf("错误列表不对: %v", errs)
	}
	if len(p.List()) != 1 {
		t.Fatalf("好条目应入池: %d", len(p.List()))
	}
	// 完全非法请求体 → 400。
	if code, _ := call(t, pn, http.MethodPost, "/panel/api/accounts/json-import", "not json"); code != http.StatusBadRequest {
		t.Errorf("非法 JSON 应 400，得到 %d", code)
	}
	if code, _ := call(t, pn, http.MethodPost, "/panel/api/accounts/json-import", ""); code != http.StatusBadRequest {
		t.Errorf("空 body 应 400，得到 %d", code)
	}
}

func TestJSONImportInvitedByPhoneMapping(t *testing.T) {
	pn, p, _ := newJSONImportPanel(t)
	// A 号导出带 invite_code=AAA、phone=111；B 号 extra.invite.invited_by=111（手机号）、
	// used_code 为空 → 应从同批 A 的 phone→invite_code 映射补成 invited_by=AAA。
	a := `{"uid":"pu-a","phone":"111","nickname":"A","access_token":"tokA","expires_at":1893456000,
	    "extra":{"invite":{"invite_code":"AAA_1","invited_by":"999"}}}`
	b := `{"uid":"pu-b","phone":"222","nickname":"B","access_token":"tokB","expires_at":1893456000,
	    "extra":{"invite":{"invite_code":"BBB_2","invited_by":"111","used_code":""}}}`
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/json-import", "["+a+","+b+"]")
	if code != http.StatusOK || body["imported"].(float64) != 2 {
		t.Fatalf("导入失败: %d %v", code, body)
	}
	ba := p.AuthByUID("pu-b")
	if ba == nil {
		t.Fatal("B 未入池")
	}
	if got := ba.InvitedByValue(); got != "AAA_1" {
		t.Errorf("invited_by = %q，期望映射到 AAA_1", got)
	}
	if got := ba.InvitedByPhoneValue(); got != "111" {
		t.Errorf("invited_by_phone = %q", got)
	}
}

func TestJSONImportSkipsNewerOnDisk(t *testing.T) {
	pn, p, dir := newJSONImportPanel(t)
	uid := "pu-00000000-0000-0000-0000-000000000001"
	// 先放一份到期更晚的凭证在盘上（导出 expires_at=1893456000 → 2030-01-01）。
	fresh := &auth.Auth{Data: auth.Data{
		AccessToken: "fresh-token", RefreshToken: "fresh-token", ExpiresAt: time.Now().Add(365 * 24 * time.Hour).UnixMilli(),
		UID: uid, Nickname: "fresh", Phone: "13800000001",
	}}
	fresh.FilePath = filepath.Join(dir, auth.FileNameFor(uid))
	if err := fresh.SaveAtomic(); err != nil {
		t.Fatal(err)
	}
	p.SyncToDir([]*auth.Auth{fresh})
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/json-import", sampleExport)
	if code != http.StatusOK || body["skipped"].(float64) != 1 || body["imported"].(float64) != 0 {
		t.Fatalf("应跳过旧导出: %d %v", code, body)
	}
	if got := p.AuthByUID(uid).JWT(); got != "fresh-token" {
		t.Fatalf("盘上新凭证被旧导出覆盖了: %q", got)
	}
}

func TestJSONImportLegacyMinimalShape(t *testing.T) {
	pn, p, _ := newJSONImportPanel(t)
	// 旧的面板账号 JSON（顶层 access_token/refresh_token/uid/nickname/expires_at 毫秒）。
	legacy := `{"access_token":"legacy-token","refresh_token":"legacy-rt","uid":"u-legacy","nickname":"旧号","phone":"13800000002","expires_at":1893456000000}`
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/json-import", legacy)
	if code != http.StatusOK || body["imported"].(float64) != 1 {
		t.Fatalf("旧格式导入失败: %d %v", code, body)
	}
	a := p.AuthByUID("u-legacy")
	if a == nil || a.JWT() != "legacy-token" || a.Phone != "13800000002" {
		t.Fatalf("旧格式字段不对: %+v", a)
	}
	if a.Nickname != "旧号" {
		t.Errorf("nickname = %q", a.Nickname)
	}
}

// 确认 /overview 能看到导入的号（面板首屏数据源）。
func TestJSONImportVisibleInOverview(t *testing.T) {
	pn, _, _ := newJSONImportPanel(t)
	code, _ := call(t, pn, http.MethodPost, "/panel/api/accounts/json-import", sampleExport)
	if code != http.StatusOK {
		t.Fatalf("import = %d", code)
	}
	code, body := call(t, pn, http.MethodGet, "/panel/api/overview", "")
	if code != http.StatusOK {
		t.Fatalf("overview = %d", code)
	}
	if body["total"].(float64) != 1 {
		t.Fatalf("overview total = %v", body["total"])
	}
	accs := body["accounts"].([]any)
	row := accs[0].(map[string]any)
	if row["uid"] != "pu-00000000-0000-0000-0000-000000000001" || row["phone"] != "13800000001" || row["credits"].(float64) != 9000 {
		t.Fatalf("overview 行不对: %v", row)
	}
}

// TestJSONImportNumericUID 旧格式里 uid 是数字（1234567）也要能解析：不能因为 string 字段
// 反序列化数字失败而整份拒收。
func TestJSONImportNumericUID(t *testing.T) {
	pn, p, _ := newJSONImportPanel(t)
	legacy := `{"access_token":"tok-num","refresh_token":"rt-num","uid":1234567,"nickname":"数字号","phone":"13800000005","expires_at":1893456000}`
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/json-import", legacy)
	if code != http.StatusOK || body["imported"].(float64) != 1 {
		t.Fatalf("数字 uid 导入失败: %d %v", code, body)
	}
	if p.AuthByUID("1234567") == nil {
		t.Fatal("数字 uid 未入池")
	}
}
