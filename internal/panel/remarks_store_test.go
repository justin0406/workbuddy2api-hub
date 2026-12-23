package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
)

// TestAccountRemarkEndpoint 备注接口真的挂上了路由。
// 池层 SetRemark 有单测，但「路由没注册 / 路径写错 / body 没解」在编译与池层测试里看不见。
func TestAccountRemarkEndpoint(t *testing.T) {
	pl := pool.New("")
	pl.Add(&auth.Auth{UID: "u1"})
	p := New(Config{Version: "test", APIKey: "k", Pool: pl})

	call := func(path, body string) *httptest.ResponseRecorder {
		req := newLoopbackRequest("POST", path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer k")
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}

	rec := call("/panel/api/accounts/u1/remark", `{"remark":"主力号"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("设置备注应 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	// 返回库里实际值：超长会被池层截断，前端据此回显。
	if !strings.Contains(rec.Body.String(), `"remark":"主力号"`) {
		t.Fatalf("应回显库里实际备注, got %s", rec.Body.String())
	}
	if st, _ := pl.Status("u1"); st.Remark != "主力号" {
		t.Fatalf("池里没落备注: %q", st.Remark)
	}
	if rec := call("/panel/api/accounts/nope/remark", `{"remark":"A"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("未知账号应 404, got %d", rec.Code)
	}
	if rec := call("/panel/api/accounts/u1/remark", `not-json`); rec.Code != http.StatusBadRequest {
		t.Fatalf("坏 body 应 400, got %d", rec.Code)
	}
}

// TestAppJSRemarkMigrateMap 旧版本机备注（uid 前 8 位）映射回服务端完整 uid。
//
// 迁移只能靠前缀对齐，前缀撞车（多个账号同前 8 位）或池里没有该账号时必须跳过：
// 猜错会写到别的号上，比漏迁更糟。这里钉住三种情况。
func TestAppJSRemarkMigrateMap(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; remark migrate test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('function remarkMigrateMap(');
const e = src.indexOf('\n}\n', s);
if (s < 0 || e < 0) throw new Error('remarkMigrateMap not found');
const code = src.slice(s, e + 3) + '\nthis.migrate = remarkMigrateMap;';
const ctx = {};
vm.createContext(ctx);
vm.runInContext(code, ctx);
const accounts = [
  { uid: 'aaaaaaaa11111111' }, { uid: 'aaaaaaaa22222222' }, // 同前 8 位：撞车，跳过
  { uid: 'bbbbbbbb00000000' },                              // 唯一前缀：迁移
];
const local = { aaaaaaaa: '撞车', bbbbbbbb: '老备注', cccccccc: '账号已不在池里' };
process.stdout.write(JSON.stringify(ctx.migrate(local, accounts)));
`
	f, err := os.CreateTemp(t.TempDir(), "remark-migrate-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), panelJSBundlePath(t)).CombinedOutput()
	if err != nil {
		t.Fatalf("node failed: %v\n%s", err, out)
	}
	var got [][]string
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("bad output: %v\n%s", err, out)
	}
	want := [][]string{{"bbbbbbbb00000000", "老备注"}}
	if len(got) != len(want) || len(got[0]) != 2 || got[0][0] != want[0][0] || got[0][1] != want[0][1] {
		t.Fatalf("迁移结果 = %v, want %v（撞车 / 池外账号都不应迁移）", got, want)
	}
}

// TestAppJSAutoMigrateRemarksWiring 本机旧备注自动上云真的接在 overview 上。
//
// 备注改存服务端后，老用户浏览器里那份如果没人搬，第一次打开就「备注自己没了」——
// 不报错，也不会有人发现。上游只做了「点按钮才上传」，这里改成拿到第一份 overview
// 后自动跑一次。
//
// 钉住的四件事：① 函数存在；② loadOverview 里调用了它；③ 它只跑一次（标志位）；
// ④ 账号列表为空时不置标志（否则「还没加载」会被当成「迁完了」，永久放弃迁移）。
func TestAppJSAutoMigrateRemarksWiring(t *testing.T) {
	js, err := readPanelAsset("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(js)
	for _, want := range []string{
		"async function autoMigrateRemarks()",
		"let remarkAutoMigrated = false;",
		"if (remarkAutoMigrated) return;",
		// 空账号列表必须先 return，不能落标志位。
		"if (!accs.length) return;",
		"remarkAutoMigrated = true;",
		"localStorage.removeItem(LS_REMARKS)",
		"autoMigrateRemarks();",
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("app.js 缺少 %q", want)
		}
	}
	// 调用点必须在 overviewData 赋值之后（否则拿不到 accounts）。
	ov := strings.Index(src, "const d = await api('overview');")
	call := strings.Index(src, "autoMigrateRemarks();")
	if ov < 0 || call < 0 || call < ov {
		t.Fatalf("autoMigrateRemarks 应在 loadOverview 取到 overview 之后调用 (ov=%d call=%d)", ov, call)
	}
	// 空列表保护要在置标志之前。
	guard := strings.Index(src, "if (!accs.length) return;")
	set := strings.Index(src, "remarkAutoMigrated = true;")
	if guard < 0 || set < 0 || guard > set {
		t.Fatalf("空列表保护必须在置标志之前 (guard=%d set=%d)", guard, set)
	}
}
