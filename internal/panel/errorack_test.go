package panel

import (
	"os"
	"strings"
	"testing"
	"time"
)

// errorack 落盘统一走 safefile：第二次保存产生 .bak（上一份好内容）、文件权限 0600；
// 坏正文 / 带 BOM 文件按 safefile 口径恢复。
func TestErrorAckStoreUsesSafeFile(t *testing.T) {
	path := t.TempDir() + "/err_ack.json"
	s := NewErrorAckStore(path)
	t1 := time.Unix(1_700_000_000, 0)
	if err := s.Ack([]string{"k1"}, t1); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"k1":1700000000`) {
		t.Fatalf("落盘内容不对: %s", raw)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("权限应为 0600: %v %v", fi.Mode(), err)
	}
	// 第二次保存：safefile.WriteKeep 保留上一份好内容为 .bak。
	if err := s.Ack([]string{"k2"}, t1.Add(time.Second)); err != nil {
		t.Fatalf("Ack2: %v", err)
	}
	bak, err := os.ReadFile(path + ".bak")
	if err != nil {
		t.Fatalf("应写出 .bak: %v", err)
	}
	if !strings.Contains(string(bak), `"k1"`) || strings.Contains(string(bak), `"k2"`) {
		t.Fatalf(".bak 应是上一份内容: %s", bak)
	}

	// 重开：内容往返一致。
	s2 := NewErrorAckStore(path)
	if s2.Get("k1") != t1.Unix() || s2.Get("k2") != t1.Add(time.Second).Unix() {
		t.Fatalf("重读不匹配: k1=%d k2=%d err=%s", s2.Get("k1"), s2.Get("k2"), s2.Error())
	}

	// 正文损坏但 .bak 完好：回退 .bak 恢复（与全仓状态文件同口径）。
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	s3 := NewErrorAckStore(path)
	if s3.Get("k1") != t1.Unix() {
		t.Fatalf("坏正文应从 .bak 恢复 k1，得到 %d（err=%s）", s3.Get("k1"), s3.Error())
	}

	// 带 UTF-8 BOM 的文件也能正常读出（旧实现 json.Unmarshal 会整份丢弃）。
	bom := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"kb":1700000001}`)...)
	if err := os.WriteFile(path, bom, 0o600); err != nil {
		t.Fatal(err)
	}
	s4 := NewErrorAckStore(path)
	if s4.Get("kb") != 1_700_000_001 || s4.Error() != "" {
		t.Fatalf("BOM 文件应正常读出: got=%d err=%q", s4.Get("kb"), s4.Error())
	}
}
