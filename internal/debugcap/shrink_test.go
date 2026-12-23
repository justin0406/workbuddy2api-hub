package debugcap

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 超长记录必须落成**合法 JSON** 行（截短文本字段），不能写出半截 JSON。
func TestCaptureShrinksToValidJSON(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WB2API_CAPTURE_DIR", dir)
	Reset()
	big := strings.Repeat("x", maxLineBytes*2)
	Capture("big", map[string]any{"text": big, "tools": 8})
	raw, err := os.ReadFile(filepath.Join(dir, "big.jsonl"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if len(raw) > maxLineBytes+1 {
		t.Fatalf("单行 %d 字节，超过上限 %d", len(raw), maxLineBytes)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(strings.TrimRight(string(raw), "\n")), &rec); err != nil {
		t.Fatalf("截短后的行必须是合法 JSON: %v", err)
	}
	if s, _ := rec["text"].(string); !strings.Contains(s, "[truncated]") {
		t.Fatal("被截短的文本字段应带截断标记")
	}
	if rec["tools"] != float64(8) {
		t.Fatal("非字符串字段应原样保留")
	}
	if Dropped() != 0 {
		t.Fatalf("可截短时不该丢行, dropped=%d", Dropped())
	}
}

// 截不出合法行（超长的非 map 记录）→ 整行丢弃并计数，绝不写半截 JSON。
func TestCaptureDropsUnshrinkableRecord(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WB2API_CAPTURE_DIR", dir)
	Reset()
	Capture("arr", []string{strings.Repeat("y", maxLineBytes*2)})
	if Wrote() != 0 || Dropped() != 1 {
		t.Fatalf("应丢弃并计数, wrote=%d dropped=%d", Wrote(), Dropped())
	}
	if _, err := os.Stat(filepath.Join(dir, "arr.jsonl")); err == nil {
		t.Fatal("丢弃的行不该建文件")
	}
}

// 取证内容含模型输出正文：目录 0700、文件 0600。
func TestCaptureTightensPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cap")
	t.Setenv("WB2API_CAPTURE_DIR", dir)
	Reset()
	Capture("perm", map[string]any{"text": "hello"})
	di, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("目录权限应为 0700，实际 %o", di.Mode().Perm())
	}
	fi, err := os.Stat(filepath.Join(dir, "perm.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("文件权限应为 0600，实际 %o", fi.Mode().Perm())
	}
}
