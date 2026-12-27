package panel

// jsonbody.go 面板 JSON 请求体的统一读取入口：限长 + 单值解码。
//
// 背景：各 handler 过去有的用 http.MaxBytesReader、有的用 io.LimitReader、有的
// 裸 json.NewDecoder(r.Body).Decode（单字段可被塞入超长字符串 / 无界 body）。
// 统一收口到下面两个 helper，新端点直接复用，限制口径只有一处。
//
// 上限取值：
//   - panelJSONBodyMax 64KiB：一般控制面 JSON（分组/备注/规则/任务码等）；
//   - panelJSONBodyTiny 8KiB：仅含 1–2 个短字段的探测类请求；
//   - 配置保存（整份配置 JSON）与代理导入（整份代理池）各自另有 1MiB 上限，见调用处。

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// errTrailingJSON 严格解码时 body 在首个 JSON 值之后还有多余内容。
var errTrailingJSON = errors.New("trailing JSON value")

const (
	panelJSONBodyMax  = 64 << 10
	panelJSONBodyTiny = 8 << 10
)

// decodeJSONBody 在 maxBytes 上限内解码单个 JSON 值到 dst。
// 超限时 MaxBytesReader 返回 *http.MaxBytesError，调用方按解析失败统一处理。
func decodeJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r.Body == nil {
		return io.EOF
	}
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes)).Decode(dst)
}

// decodeJSONBodyStrict 同 decodeJSONBody，另要求未知字段报错且 body 只能含一个
// JSON 值（供代理池等需要严格校验的端点使用）。
func decodeJSONBodyStrict(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r.Body == nil {
		return io.EOF
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		if err == nil {
			return errTrailingJSON
		}
		return err
	}
	return nil
}

// readBodyLimit 读取最多 maxBytes 字节的原始 body（用于需要自行解析的端点，如配置保存）。
func readBodyLimit(r *http.Request, maxBytes int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	return io.ReadAll(io.LimitReader(r.Body, maxBytes))
}
