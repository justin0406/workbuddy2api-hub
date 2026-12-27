// transfer_archive.go 账号迁移包（ZIP/JSON）读写、限额与打包（WB-C-20 自 import.go 拆出，逻辑未改）。
package panel

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"strings"

	"github.com/justin0406/workbuddy2api-hub/internal/cst"
)

// ---------------------------------------------------------------------------
// 账号搬运：ZIP 编解码 / 限额 / 批次备份与回滚
// ---------------------------------------------------------------------------

// 与上游 WB_TRANSFER_LIMITS 同口径。超限在解码阶段就拒绝，不先解到内存再判——
// ZIP 的 UncompressedSize64 可以是谎报值，所以每条读取还要再过 io.LimitReader。
const (
	wbTransferInputBytes  = 4 << 20
	wbTransferExpandedMax = 16 << 20
	wbTransferJSONBytes   = 256 << 10
	wbTransferEntriesMax  = 256
	wbTransferAccountsMax = 128
	wbTransferFilesMax    = 32

	transferBackupListMax = 20
)

// wbTransferLimitsView 把限额透出给前端：超限提示要能说出是哪一道闸。
func wbTransferLimitsView() map[string]int64 {
	return map[string]int64{
		"input_bytes": wbTransferInputBytes, "expanded_bytes": wbTransferExpandedMax,
		"json_bytes": wbTransferJSONBytes, "entries": wbTransferEntriesMax,
		"accounts": wbTransferAccountsMax, "files": wbTransferFilesMax,
	}
}

// transferEntry 一份待解码的 JSON 文档；name 只用于报错与 ZIP 内文件名。
type transferEntry struct {
	name string
	data []byte
}

// isZipBytes 判定 ZIP（不看扩展名：用户把 zip 改名为 .json 的情况真实存在）。
func isZipBytes(raw []byte) bool {
	return len(raw) >= 4 && bytes.Equal(raw[:4], []byte("PK\x03\x04"))
}

// readTransferFiles 把 multipart 的 file 字段解成 JSON 文档列表。
// 总输入 / 单文件 / ZIP 条目数三道闸在这里；账号数上限在 importCockpit 里按解码结果判。
func readTransferFiles(headers []*multipart.FileHeader) ([]transferEntry, error) {
	if len(headers) > wbTransferFilesMax {
		return nil, fmt.Errorf("一次最多导入 %d 个文件", wbTransferFilesMax)
	}
	var out []transferEntry
	var total int64
	for _, fh := range headers {
		f, err := fh.Open()
		if err != nil {
			return nil, fmt.Errorf("打开 %s: %w", fh.Filename, err)
		}
		raw, err := io.ReadAll(io.LimitReader(f, wbTransferInputBytes+1))
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: 读取失败: %w", fh.Filename, err)
		}
		if int64(len(raw)) > wbTransferInputBytes {
			return nil, fmt.Errorf("%s: 单个文件超过 4 MiB", fh.Filename)
		}
		total += int64(len(raw))
		if total > wbTransferInputBytes {
			return nil, fmt.Errorf("导入文件总大小超过 4 MiB，请分批导入")
		}
		if isZipBytes(raw) || strings.EqualFold(filepath.Ext(fh.Filename), ".zip") {
			list, err := readTransferArchive(raw)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", fh.Filename, err)
			}
			for _, e := range list {
				e.name = fh.Filename + ":" + e.name // 报错能指到「哪个压缩包里的哪个成员」
				out = append(out, e)
			}
			continue
		}
		out = append(out, transferEntry{name: fh.Filename, data: raw})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("没有可导入的文件")
	}
	if len(out) > wbTransferEntriesMax {
		return nil, fmt.Errorf("导入条目超过 %d 个", wbTransferEntriesMax)
	}
	return out, nil
}

// validTransferName 拒绝绝对路径、反斜杠、控制字符与 "."/".." 段。
// 本仓从不把 ZIP 成员解到磁盘（只读进内存），这里仍按「会落盘」的标准收紧：
// 报错文案与后续若有人加缓存落盘时都不至于变成路径穿越。
func validTransferName(name string) bool {
	if name == "" || len(name) > 240 || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\\x00") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// readTransferArchive 在内存里解 ZIP。只接受 .json 成员；目录项跳过；
// 符号链接直接拒绝（archive/zip 会把链接目标当内容读出，不能当账号 JSON 用）。
func readTransferArchive(raw []byte) ([]transferEntry, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("ZIP 格式不正确: %w", err)
	}
	if len(zr.File) == 0 {
		return nil, fmt.Errorf("ZIP 是空的")
	}
	if len(zr.File) > wbTransferEntriesMax {
		return nil, fmt.Errorf("ZIP 条目超过 %d 个", wbTransferEntriesMax)
	}
	seen := map[string]bool{}
	var out []transferEntry
	var expanded uint64
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s: 不接受符号链接", f.Name)
		}
		if !validTransferName(f.Name) {
			return nil, fmt.Errorf("%s: ZIP 内路径不合法", f.Name)
		}
		key := strings.ToLower(f.Name)
		if seen[key] {
			return nil, fmt.Errorf("%s: ZIP 内有重名成员", f.Name)
		}
		seen[key] = true
		if !strings.HasSuffix(key, ".json") {
			continue // _manifest.tsv 等随包文件忽略
		}
		if f.UncompressedSize64 > wbTransferJSONBytes {
			return nil, fmt.Errorf("%s: 单个 JSON 超过 256 KiB", f.Name)
		}
		expanded += f.UncompressedSize64
		if expanded > wbTransferExpandedMax {
			return nil, fmt.Errorf("ZIP 解包后超过 16 MiB")
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("%s: 解压失败: %w", f.Name, err)
		}
		data, err := io.ReadAll(io.LimitReader(rc, wbTransferJSONBytes+1))
		rc.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: 解压失败（CRC 或数据损坏）: %w", f.Name, err)
		}
		if len(data) > wbTransferJSONBytes {
			return nil, fmt.Errorf("%s: 单个 JSON 超过 256 KiB", f.Name)
		}
		out = append(out, transferEntry{name: f.Name, data: data})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("ZIP 内没有 JSON 文件")
	}
	return out, nil
}

// buildTransferZip 只在内存里拼包，供导出使用。
func buildTransferZip(entries []transferEntry) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		if !validTransferName(e.name) {
			return nil, fmt.Errorf("导出文件名不合法: %q", e.name)
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: e.name, Method: zip.Deflate, Modified: cst.Now()})
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(e.data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
