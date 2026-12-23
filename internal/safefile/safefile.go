// Package safefile 原子、掉电安全地替换状态文件，并在文件损坏时回退到上一份好副本。
//
// 为什么 tmp + rename 不够：rename 只保证读者看到的是一个完整文件，不保证内容
// 已经落盘。掉电时可能留下长度正确、内容全 0 的文件（ext4/XFS 上 rename 的日志
// 先提交、数据块后刷盘）。所以临时文件先 fsync 再 rename，并把替换前的有效内容
// 留成 <path>.bak —— 坏文件被读成「空」之后，下一次写入就会把它彻底抹掉，而这
// 份 .bak 是唯一的退路。
//
// 规则同 magpie 的 internal/steady + internal/lastgood（其 issue #1505：掉电留下
// 全 0 的 logins.json，读成「没有账号」，随即被下一次写入变成定局）：
//   - 文件不在是有人特意删的，不去 .bak 里复活它；
//   - 内容坏但 .bak 好 → 用 .bak，并打 WARN；
//   - 两边都坏 → 报错说清楚路径和坏法，绝不悄悄当成空。
package safefile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// Bak 返回 path 的上一份好副本路径。
func Bak(path string) string { return path + ".bak" }

// Write 用 b 原子替换 path：同目录临时文件写完并 fsync 后才 rename，
// 任何一步失败都删掉临时文件、path 保持原样。
func Write(path string, b []byte, perm fs.FileMode) error { return replace(path, b, perm) }

// WriteKeep 同 Write，并在替换前把 path 现有的有效内容留成 <path>.bak。
// 现有内容本身已损坏时另存 <path>.bad-<时间>，不拿坏内容污染 .bak。
func WriteKeep(path string, b []byte, perm fs.FileMode) error {
	if err := keep(path, perm); err != nil {
		return err
	}
	return replace(path, b, perm)
}

// stripBOM 去掉 UTF-8 BOM 前缀。Windows 记事本「UTF-8 带 BOM」保存的 JSON 会让
// json.Valid / json.Unmarshal 直接报 invalid character '\ufeff'——hub #62 的同款
// 触发面之一。在读取边界剥掉，比在每个调用方各自处理便宜。
func stripBOM(b []byte) []byte {
	return bytes.TrimPrefix(b, bomPrefix)
}

// Read 读 path；内容通不过 valid（nil 表示 json.Valid）时回退到 <path>.bak。
// path 不存在返回 fs.ErrNotExist（调用方据此区分「没配置」与「配置坏了」），
// 此时不看 .bak。UTF-8 BOM 在校验前剥掉（见 stripBOM）。
func Read(path string, valid func([]byte) bool) ([]byte, error) {
	if valid == nil {
		valid = json.Valid
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	b = stripBOM(b)
	if valid(b) {
		return b, nil
	}
	why := describe(b)
	if bak, bakErr := os.ReadFile(Bak(path)); bakErr == nil && valid(bak) {
		log.Printf("WARN: safefile: %s %s，已回退到 %s（原文件保持不动，下次写入前会另存 .bad）", path, why, Bak(path))
		return bak, nil
	}
	return nil, fmt.Errorf("%s %s，且没有可用的 %s", path, why, filepath.Base(Bak(path)))
}

// keep 把 path 现有的有效内容留成 .bak（与 .bak 相同则跳过）。
// BOM 正文剥掉后入库：.bak 是「上一份好副本」，留一份带 BOM 的会让下次回退
// 读到 \ufeff 前缀（下游若不再剥就真坏了）。
//
// 落盘热路径（usage/balance 每 30s、pool 每 5s）都走这里，旧实现每次要
// 「读 path + 读 .bak + 写 .bak（含 fsync）」——50MB 的 usage.json 就是每 30s
// 多两次整份读加一次整份写。现在分两条路：
//   - 正文是干净 JSON（无 BOM）：**硬链接轮换**——把 path 链成 .bak，零拷贝、
//     零写盘、path 本身不消失（随后 replace 才换新内容），也不再读旧 .bak；
//   - 带 BOM 或文件系统不支持硬链接：回落旧路径（读 .bak 比对 → 写 .bak）。
//
// 坏内容（不是合法 JSON）仍旧另存 <path>.bad-<时间>，绝不拿它污染 .bak。
func keep(path string, perm fs.FileMode) error {
	prev, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	hadBOM := bytes.HasPrefix(prev, bomPrefix)
	prev = stripBOM(prev)
	if !json.Valid(prev) {
		bad := path + ".bad-" + time.Now().Format("20060102-150405")
		if err := replace(bad, prev, perm); err != nil {
			return err
		}
		log.Printf("WARN: safefile: %s %s，已另存 %s", path, describe(prev), bad)
		return nil
	}
	if !hadBOM {
		if err := rotateByLink(path, perm); err == nil {
			return nil
		}
		// 硬链接不可用（文件系统不支持 / 跨设备 / 权限）：回落读写路径。
	}
	if old, err := os.ReadFile(Bak(path)); err == nil && bytes.Equal(old, prev) {
		return nil
	}
	return replace(Bak(path), prev, perm)
}

// bomPrefix UTF-8 BOM（见 stripBOM）。
var bomPrefix = []byte{0xEF, 0xBB, 0xBF}

// rotateByLink 用硬链接把 path 现有的内容留成 .bak：先链到同目录临时名，
// 再原子改名覆盖旧 .bak。全程不读、不写、不 fsync 任何数据块，path 也不消失。
// 失败时调用方回落「读 .bak 比对 + 写 .bak」。
func rotateByLink(path string, perm fs.FileMode) error {
	bak := Bak(path)
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".baklink.*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_ = f.Close()
	// CreateTemp 建的是空文件；Link 要求目标不存在。
	_ = os.Remove(tmp)
	defer func() { _ = os.Remove(tmp) }()
	if err := os.Link(path, tmp); err != nil {
		return err
	}
	// .bak 沿用 path 的 inode 权限；显式对齐到调用方要求的 perm（与旧实现一致）。
	_ = os.Chmod(tmp, perm)
	return os.Rename(tmp, bak)
}

// replace 写临时文件 → fsync → rename。
func replace(path string, b []byte, perm fs.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if tmp != "" {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	tmp = ""
	return nil
}

// describe 说清楚坏在哪，供日志和报错使用。
func describe(b []byte) string {
	switch {
	case len(b) == 0:
		return "是空文件"
	case len(bytes.Trim(b, "\x00")) == 0:
		return strconv.Itoa(len(b)) + " 字节全为 0"
	case len(bytes.TrimSpace(b)) == 0:
		return "只有空白字符"
	}
	return "不是合法 JSON"
}
