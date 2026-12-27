package jsonscan

import (
	"bytes"
	"encoding/json"
)

// 本文件是「严格形态扫描」：与 encoding/json 的整树解析**逐语义等价**的三个入口
// （HasImagePart / ToolNames / ChatPeek），供热路径替换整树 Unmarshal。
//
// 比 Lookup 保守得多，因为这几个判定错了会直接改变行为（带图判定、工具名名单）：
//   - 先 json.Valid：skipValue 对数字/字面量只扫到分隔符，坏 body 会被当成走通，
//     而整树解析会报错并让调用方得到 nil/false；
//   - 键只认精确拼写：encoding/json 对键大小写不敏感（含 Unicode 折叠）、也接受
//     \uXXXX 转义键。出现「大小写变体」「非 ASCII 键」或「含反斜杠的键」一律返回
//     ok=false 交回落；
//   - 同一个被关心的键出现两次 → ok=false（encoding/json 取后者，扫描器不猜）；
//   - 任何「encoding/json 会报错」的形态（字段类型不对、数组元素不是对象）一律
//     ok=false，由调用方回落整树解析拿权威结果。
//
// 约定：调用方只在 ok=true 时使用结果；ok=false 必须回落。

// keyClass 在 wants 里找精确匹配。返回 (idx, ok)：
//   - idx>=0：精确命中 wants[idx]；
//   - idx=-1 且 ok=true：与任何一个都不匹配（调用方跳过该值）；
//   - ok=false：形态超出假设（含转义 / 非 ASCII / 只是大小写变体），调用方必须整体回落。
func keyClass(key []byte, wants ...string) (int, bool) {
	if bytes.IndexByte(key, '\\') >= 0 {
		return -1, false
	}
	for i := 0; i < len(key); i++ {
		if key[i] >= 0x80 {
			return -1, false // 非 ASCII 键：encoding/json 会做 Unicode 折叠，不猜
		}
	}
	for i, w := range wants {
		if string(key) == w {
			return i, true
		}
	}
	for _, w := range wants {
		if len(key) == len(w) && equalFoldASCII(key, w) {
			return -1, false
		}
	}
	return -1, true
}

// equalFoldASCII 只折叠 ASCII 字母。
func equalFoldASCII(b []byte, want string) bool {
	for i := 0; i < len(b); i++ {
		c, w := b[i], want[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if 'A' <= w && w <= 'Z' {
			w += 'a' - 'A'
		}
		if c != w {
			return false
		}
	}
	return true
}

// iterObject 遍历 b[i] 处的对象（b[i] 必须是 '{'；调用方已保证整份 body 是合法 JSON）。
// visit(key, valStart) 返回该值结束后的偏移；返回 ok=false 立即终止整次扫描。
func iterObject(b []byte, i int, visit func(key []byte, val int) (int, bool)) (int, bool) {
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == '}' {
		return i + 1, true
	}
	for {
		key, next, ok := readKey(b, i)
		if !ok {
			return i, false
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return i, false
		}
		i = skipSpace(b, i+1)
		j, ok := visit(key, i)
		if !ok {
			return i, false
		}
		i = skipSpace(b, j)
		if i >= len(b) {
			return i, false
		}
		switch b[i] {
		case ',':
			i = skipSpace(b, i+1)
		case '}':
			return i + 1, true
		default:
			return i, false
		}
	}
}

// iterArray 遍历 b[i] 处的数组（b[i] 必须是 '['）。
func iterArray(b []byte, i int, visit func(val int) (int, bool)) (int, bool) {
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == ']' {
		return i + 1, true
	}
	for {
		j, ok := visit(i)
		if !ok {
			return i, false
		}
		i = skipSpace(b, j)
		if i >= len(b) {
			return i, false
		}
		switch b[i] {
		case ',':
			i = skipSpace(b, i+1)
		case ']':
			return i + 1, true
		default:
			return i, false
		}
	}
}

// isNull 报告 b[i] 处是否是一个 null 字面量（调用方已保证合法 JSON）。
func isNull(b []byte, i int) bool {
	return i+4 <= len(b) && b[i] == 'n' && b[i+1] == 'u' && b[i+2] == 'l' && b[i+3] == 'l'
}

// stringField 读「字符串或 null」字段：返回 (值, 该值结束后的偏移, ok)。
// 值不是字符串也不是 null（数字/布尔/对象/数组）→ ok=false（encoding/json 会报错）。
func stringField(b []byte, i int) (string, int, bool) {
	if isNull(b, i) {
		return "", i + 4, true
	}
	if b[i] != '"' {
		return "", i, false
	}
	return readStrValue(b, i)
}

// HasImagePart 报告 messages[].content[] 里是否存在 type == "image_url" 的 part。
//
// 与 encoding/json 版 hasImagePart 逐语义等价：
//   - messages 缺失 / null → false；
//   - messages 不是数组、元素不是对象 → ok=false（整树解析会报错 → false）；
//   - content 不是数组（字符串 / null / 对象）→ 该消息跳过；
//   - content 数组里出现非对象元素、或 part 的 type 不是字符串 → 该消息整体跳过
//     （encoding/json 对该消息的 Unmarshal 报错，调用方 continue）。
//
// 返回 (has, ok)。ok=false 时调用方必须回落整树解析。
func HasImagePart(body []byte) (bool, bool) {
	if !json.Valid(body) {
		return false, false
	}
	return HasImagePartValidated(body)
}

// HasImagePartValidated 是已校验入口：调用方必须已确认 body 是合法 JSON（刚通过
// json.Valid 或 ChatPeek），省掉整包 json.Valid 的重复扫描。输出与 HasImagePart
// 在合法 JSON 上逐字节一致；对非法 body 返回 ok=false（不会误判带图）。
func HasImagePartValidated(body []byte) (bool, bool) {
	i := skipSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return false, false
	}
	found := false
	seenMessages := false
	_, ok := iterObject(body, i, func(key []byte, val int) (int, bool) {
		idx, kok := keyClass(key, "messages")
		if !kok {
			return 0, false
		}
		if idx < 0 {
			return skipValue(body, val)
		}
		if seenMessages {
			return 0, false
		}
		seenMessages = true
		if isNull(body, val) {
			return skipValue(body, val)
		}
		if body[val] != '[' {
			return 0, false
		}
		return iterArray(body, val, func(ev int) (int, bool) {
			if isNull(body, ev) {
				return skipValue(body, ev)
			}
			if body[ev] != '{' {
				return 0, false
			}
			return scanImageMessage(body, ev, &found)
		})
	})
	if !ok {
		return false, false
	}
	return found, true
}

// scanImageMessage 扫一条消息对象的 content 数组。msgBad（该消息的 content 无法按
// []struct{Type string} 解码）时该消息不产生带图判定，与 encoding/json 的 continue 等价。
func scanImageMessage(b []byte, i int, found *bool) (int, bool) {
	seenContent := false
	msgBad := false
	lastType := ""
	hasType := false
	end, ok := iterObject(b, i, func(key []byte, val int) (int, bool) {
		idx, kok := keyClass(key, "content")
		if !kok {
			return 0, false
		}
		if idx < 0 {
			return skipValue(b, val)
		}
		if seenContent {
			return 0, false
		}
		seenContent = true
		if b[val] != '[' {
			// 字符串 / null / 对象 / 数字：encoding/json 解 []struct 报错 → 跳过该消息。
			return skipValue(b, val)
		}
		return iterArray(b, val, func(ev int) (int, bool) {
			if isNull(b, ev) {
				return skipValue(b, ev)
			}
			if b[ev] != '{' {
				msgBad = true // 非对象元素 → 该消息整体报错 → 跳过
				return skipValue(b, ev)
			}
			seenType := false
			return iterObject(b, ev, func(pkey []byte, pval int) (int, bool) {
				pidx, pkok := keyClass(pkey, "type")
				if !pkok {
					return 0, false
				}
				if pidx < 0 {
					return skipValue(b, pval)
				}
				if seenType {
					return 0, false
				}
				seenType = true
				s, next, sok := stringField(b, pval)
				if !sok {
					msgBad = true // type 不是字符串 → 该消息报错 → 跳过
					return skipValue(b, pval)
				}
				lastType, hasType = s, true
				return next, true
			})
		})
	})
	if !ok {
		return end, false
	}
	if !msgBad && hasType && lastType == "image_url" {
		*found = true
	}
	return end, true
}

// ToolNames 收集「可用于判定工具调用」的工具名集合，与 upstream.ToolNameAllowlist
// 的整树解析逐语义等价：
//
//	tools[].function.name（优先）/ tools[].name、functions[].name、
//	messages[].tool_calls[].function.name、messages[].function_call.name
//
// 空集合返回 nil（调用方据此决定是否启用弱判定）。返回 (names, ok)：ok=false 表示
// 形态超出本扫描器假设，调用方必须回落整树解析。
func ToolNames(body []byte) (map[string]bool, bool) {
	if !json.Valid(body) {
		return nil, false
	}
	return ToolNamesValidated(body)
}

// ToolNamesValidated 是已校验入口：调用方必须已确认 body 是合法 JSON（刚通过
// json.Valid 或 ChatPeek），省掉整包 json.Valid 的重复扫描。输出与 ToolNames
// 在合法 JSON 上一致；对非法 body 返回 ok=false（由调用方回落整树解析）。
func ToolNamesValidated(body []byte) (map[string]bool, bool) {
	i := skipSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return nil, false
	}
	names := map[string]bool{}
	seen := [3]bool{}
	_, ok := iterObject(body, i, func(key []byte, val int) (int, bool) {
		idx, kok := keyClass(key, "tools", "functions", "messages")
		if !kok {
			return 0, false
		}
		switch idx {
		case -1:
			return skipValue(body, val)
		case 0:
			if seen[0] {
				return 0, false
			}
			seen[0] = true
			return scanTools(body, val, names)
		case 1:
			if seen[1] {
				return 0, false
			}
			seen[1] = true
			return scanFunctions(body, val, names)
		default:
			if seen[2] {
				return 0, false
			}
			seen[2] = true
			return scanToolMessages(body, val, names)
		}
	})
	if !ok {
		return nil, false
	}
	if len(names) == 0 {
		return nil, true
	}
	return names, true
}

// scanTools 扫 tools 数组：function.name 优先，其次裸 name。
func scanTools(b []byte, i int, names map[string]bool) (int, bool) {
	if isNull(b, i) {
		return skipValue(b, i)
	}
	if b[i] != '[' {
		return 0, false
	}
	return iterArray(b, i, func(ev int) (int, bool) {
		if isNull(b, ev) {
			return skipValue(b, ev)
		}
		if b[ev] != '{' {
			return 0, false
		}
		seenName, seenFn := false, false
		name, fnName := "", ""
		hasFn := false
		end, ok := iterObject(b, ev, func(key []byte, val int) (int, bool) {
			idx, kok := keyClass(key, "name", "function")
			if !kok {
				return 0, false
			}
			switch idx {
			case -1:
				return skipValue(b, val)
			case 0:
				if seenName {
					return 0, false
				}
				seenName = true
				s, next, sok := stringField(b, val)
				if !sok {
					return 0, false
				}
				name = s
				return next, true
			default:
				if seenFn {
					return 0, false
				}
				seenFn = true
				if isNull(b, val) {
					return skipValue(b, val)
				}
				if b[val] != '{' {
					return 0, false
				}
				seenFnName := false
				return iterObject(b, val, func(fkey []byte, fval int) (int, bool) {
					fidx, fok := keyClass(fkey, "name")
					if !fok {
						return 0, false
					}
					if fidx < 0 {
						return skipValue(b, fval)
					}
					if seenFnName {
						return 0, false
					}
					seenFnName = true
					s, next, sok := stringField(b, fval)
					if !sok {
						return 0, false
					}
					fnName, hasFn = s, true
					return next, true
				})
			}
		})
		if !ok {
			return 0, false
		}
		if hasFn && fnName != "" {
			names[fnName] = true
		} else if name != "" {
			names[name] = true
		}
		return end, true
	})
}

// scanFunctions 扫 functions 数组：只认裸 name。
func scanFunctions(b []byte, i int, names map[string]bool) (int, bool) {
	if isNull(b, i) {
		return skipValue(b, i)
	}
	if b[i] != '[' {
		return 0, false
	}
	return iterArray(b, i, func(ev int) (int, bool) {
		if isNull(b, ev) {
			return skipValue(b, ev)
		}
		if b[ev] != '{' {
			return 0, false
		}
		return scanNameObject(b, ev, names)
	})
}

// scanToolMessages 扫 messages 数组里的 tool_calls[].function.name 与 function_call.name。
func scanToolMessages(b []byte, i int, names map[string]bool) (int, bool) {
	if isNull(b, i) {
		return skipValue(b, i)
	}
	if b[i] != '[' {
		return 0, false
	}
	return iterArray(b, i, func(ev int) (int, bool) {
		if isNull(b, ev) {
			return skipValue(b, ev)
		}
		if b[ev] != '{' {
			return 0, false
		}
		seenCalls, seenCall := false, false
		return iterObject(b, ev, func(key []byte, val int) (int, bool) {
			idx, kok := keyClass(key, "tool_calls", "function_call")
			if !kok {
				return 0, false
			}
			switch idx {
			case -1:
				return skipValue(b, val)
			case 0:
				if seenCalls {
					return 0, false
				}
				seenCalls = true
				if isNull(b, val) {
					return skipValue(b, val)
				}
				if b[val] != '[' {
					return 0, false
				}
				return iterArray(b, val, func(cv int) (int, bool) {
					if isNull(b, cv) {
						return skipValue(b, cv)
					}
					if b[cv] != '{' {
						return 0, false
					}
					seenFn := false
					return iterObject(b, cv, func(ckey []byte, cval int) (int, bool) {
						cidx, cok := keyClass(ckey, "function")
						if !cok {
							return 0, false
						}
						if cidx < 0 {
							return skipValue(b, cval)
						}
						if seenFn {
							return 0, false
						}
						seenFn = true
						if isNull(b, cval) {
							return skipValue(b, cval)
						}
						if b[cval] != '{' {
							return 0, false
						}
						return scanNameObject(b, cval, names)
					})
				})
			default:
				if seenCall {
					return 0, false
				}
				seenCall = true
				if isNull(b, val) {
					return skipValue(b, val)
				}
				if b[val] != '{' {
					return 0, false
				}
				return scanNameObject(b, val, names)
			}
		})
	})
}

// scanNameObject 扫一个只关心 name 字段的对象（function / function_call）。
func scanNameObject(b []byte, i int, names map[string]bool) (int, bool) {
	seenName := false
	return iterObject(b, i, func(key []byte, val int) (int, bool) {
		idx, kok := keyClass(key, "name")
		if !kok {
			return 0, false
		}
		if idx < 0 {
			return skipValue(b, val)
		}
		if seenName {
			return 0, false
		}
		seenName = true
		s, next, sok := stringField(b, val)
		if !sok {
			return 0, false
		}
		if s != "" {
			names[s] = true
		}
		return next, true
	})
}

// ChatPeek 单遍读取 chat 请求体的 stream(bool) 与 model(string)。
//
// 与 `json.Unmarshal(body, &struct{Stream bool; Model string})` 逐语义等价（该结构体
// 之外的键一律跳过）。返回 (stream, model, ok)：ok=false 时调用方必须回落整树解析。
func ChatPeek(body []byte) (bool, string, bool) {
	if !json.Valid(body) {
		return false, "", false
	}
	i := skipSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return false, "", false
	}
	stream, model := false, ""
	seenStream, seenModel := false, false
	_, ok := iterObject(body, i, func(key []byte, val int) (int, bool) {
		idx, kok := keyClass(key, "stream", "model")
		if !kok {
			return 0, false
		}
		switch idx {
		case -1:
			return skipValue(body, val)
		case 0:
			if seenStream {
				return 0, false
			}
			seenStream = true
			if isNull(body, val) {
				return val + 4, true
			}
			switch {
			case val+4 <= len(body) && string(body[val:val+4]) == "true":
				stream = true
				return val + 4, true
			case val+5 <= len(body) && string(body[val:val+5]) == "false":
				stream = false
				return val + 5, true
			default:
				return 0, false // 非布尔 → encoding/json 报错
			}
		default:
			if seenModel {
				return 0, false
			}
			seenModel = true
			s, next, sok := stringField(body, val)
			if !sok {
				return 0, false
			}
			model = s
			return next, true
		}
	})
	if !ok {
		return false, "", false
	}
	return stream, model, true
}
