// prompttoolong.go 11115「prompt is too long」的降额重试。
//
// 为什么需要：11115 是请求级错误（同一 body 换任何账号都超限），本仓此前一律
// 400 透传原文——对「项目级 prompt + 大输出预留」这类请求，这一步太早。上游的
// 判据是 prompt + 输出预留之和超过上下文窗口；而多数客户端根本不发 max_tokens
// （我们按模型目录补了 max_output_tokens，Codex 常见 64k），于是真正超限的往往
// 不是 prompt 本身，而是我们替它补的那个大额度。
//
// TSCSAM-DEV/workbuddy-proxy 1.0.8 用真机样本验证过这条路：97.8 万 / 56.2 万
// token 的 prompt 在把输出上限降到 8192 后都能跑通。本仓照此口径做一次重试：
// 同一账号、同一 body、只把 max_tokens 压到 8192，仍失败才透传原文。
//
// 为什么同账号而不是换号：11115 与账号无关，换号只会白打健康号（这也是
// ErrPromptTooLong 原本就「不罚号不轮转」的原因）；同号重发还能保住前缀缓存。
package server

import (
	"encoding/json"
	"strconv"
)

// promptTooLongRetryMaxTokens 降额重试时压到的输出上限。
// 8192 是上游实测可用的值（见上），不要随手改大：压得越狠，能救回的请求越多。
const promptTooLongRetryMaxTokens = 8192

// shrinkMaxTokensForRetry 把出站 body 的 max_tokens 压到 cap。
//
// 返回 (nil, false) 表示这份 body 没法降额——只剩两种情况：不是 JSON 对象，
// 或者原本就没有可压的输出额度且 cap 本身没意义。其余情况一律写入 cap：
//   - 客户端给了更大的值 → 压到 cap；
//   - 客户端没给（我们随后会按目录补 64k 那种）→ 显式写 cap，让
//     injectCatalogMaxTokens 看到字段已存在而不再补；
//   - 客户端给了更小的值（例如 4096）→ 原样返回 false：它本来就不是超限的原因，
//     再压只会更糟，交给上游原文透传。
//
// 这里重新 parse+marshal 一次是刻意的：只发生在 11115 之后的重试路径上（每请求
// 至多一次），不值得为它把 max_tokens 上限一路穿过 prepareBody 的参数链。
func shrinkMaxTokensForRetry(body []byte, cap int) ([]byte, bool) {
	if cap <= 0 || len(body) == 0 {
		return nil, false
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return nil, false
	}
	if cur, has := obj["max_tokens"]; has {
		if n, ok := jsonInt(cur); ok && n <= int64(cap) {
			return nil, false // 已经不比 cap 大，压不出新东西
		}
	}
	obj["max_tokens"] = cap
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

// jsonInt 把 JSON 解出来的数字转成 int64（encoding/json 默认给 float64）。
func jsonInt(v any) (int64, bool) {
	switch t := v.(type) {
	case float64:
		return int64(t), true
	case int:
		return int64(t), true
	case int64:
		return t, true
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return n, true
		}
	case string:
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}
