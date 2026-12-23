package panel

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// 密钥门必须按状态分支：429 显示「已被限流，约 N 秒后重试」（用服务端 Retry-After），
// 其余才是「密钥不正确」。回归点：旧实现一律显示「密钥不正确，请重试。」，运维继续
// 试 → 封禁时长翻倍，把自己锁在门外。
func TestKeyErrTextBranchesOn429(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; key gate frontend test skipped")
	}
	script := `const fs=require('fs'),vm=require('vm'),assert=require('assert');
const src=fs.readFileSync(process.argv[1],'utf8');
const start=src.indexOf('function keyErrText('),end=src.indexOf("$('btnKey').onclick");
assert(start>=0&&end>start,'keyErrText 未找到');
const ctx={};vm.createContext(ctx);vm.runInContext(src.slice(start,end)+'\nthis.keyErrText=keyErrText;',ctx);
const f=ctx.keyErrText;

const throttled=f({status:429,retryAfter:900});
assert(throttled.includes('限流'),'429 必须说限流：'+throttled);
assert(throttled.includes('900'),'429 必须带上服务端 Retry-After 秒数：'+throttled);
assert(!throttled.includes('密钥不正确'),'429 不得说密钥不正确：'+throttled);

const noRA=f({status:429,retryAfter:0});
assert(noRA.includes('限流'),'没有 Retry-After 时也要说限流：'+noRA);

const wrong=f({status:401});
assert(wrong.includes('密钥不正确'),'401 才是密钥不正确：'+wrong);

// api() 必须特判 429 并把 Retry-After 挂到错误上（不弹密钥门）。
const api=src.slice(src.indexOf('async function api('),src.indexOf('function toast('));
assert(api.includes('r.status === 429'),'api() 未特判 429');
assert(api.includes("headers.get('Retry-After')"),'api() 未读取 Retry-After');
`
	cmd := exec.Command(node, "-e", script, filepath.Join("app.js"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("app.js 密钥门 429 分支不合规: %v\n%s", err, out)
	}
	if _, err := os.Stat("app.js"); err != nil {
		t.Fatal(err)
	}
}
