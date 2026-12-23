package upstream

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 目录总配额：超限后不再开新文件，响应照常透传（只停写、不掐流）。
func TestDumpDirQuotaStopsNewFiles(t *testing.T) {
	dir := t.TempDir()
	// 目录里已有 4096 字节、配额 4096：首次扫描即判定超限。
	if err := os.WriteFile(filepath.Join(dir, "seed.bin"), make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New()
	c.DumpDir = dir
	c.DumpDirMaxBytes = 4096

	raw := "data: [DONE]\n\n"
	rc := c.dumpUpstream(io.NopCloser(strings.NewReader(raw)), []byte(`{"model":"m"}`), nil)
	got, err := io.ReadAll(rc)
	if err != nil || string(got) != raw {
		t.Fatalf("配额用尽不得影响透传: %q err=%v", got, err)
	}
	rc.Close()
	files, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	if len(files) != 0 {
		t.Fatalf("配额已用尽时不应开新文件，实际 %d 个", len(files))
	}
}

// 采样率 0 < rate < 1 时按概率落盘；rate=1（或 0）全落。
func TestDumpSampling(t *testing.T) {
	dir := t.TempDir()
	c := New()
	c.DumpDir = dir
	c.DumpSample = 1e-9 // 实际上不落
	for i := 0; i < 50; i++ {
		rc := c.dumpUpstream(io.NopCloser(strings.NewReader("data: [DONE]\n\n")), []byte(`{"model":"m"}`), nil)
		_, _ = io.ReadAll(rc)
		rc.Close()
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	if len(files) != 0 {
		t.Fatalf("采样率 1e-9 时不该落盘，实际 %d 个", len(files))
	}

	dir2 := t.TempDir()
	c2 := New()
	c2.DumpDir = dir2
	c2.DumpSample = 1
	for i := 0; i < 5; i++ {
		rc := c2.dumpUpstream(io.NopCloser(strings.NewReader("data: [DONE]\n\n")), []byte(`{"model":"m"}`), nil)
		_, _ = io.ReadAll(rc)
		rc.Close()
	}
	files2, _ := filepath.Glob(filepath.Join(dir2, "*.log"))
	// 文件名带毫秒时间戳，同一毫秒内的重名会被 O_EXCL 拒掉，所以只断言「落了」。
	if len(files2) == 0 {
		t.Fatal("采样率 1 应落盘")
	}
}

// 进程重启后按目录里现有文件重新求和（不重新从零开始）。
func TestDumpAccountCountsExistingFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "seed.bin"), make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	a := dumpAccountFor(dir, 64<<20)
	if a.total != 4096 {
		t.Fatalf("已有文件应计入配额，实际 %d", a.total)
	}
}
