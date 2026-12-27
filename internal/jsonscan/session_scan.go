package jsonscan

// 本文件是会话键派生的形态扫描（WB-02）：TurnKey 的「最后一条 user 消息」与
// ExtractKey/DeriveCacheKey 的「system + 首条 user + user_id」。
//
// 与 shapes.go 同口径：只接受精确拼写 / 非转义 / ASCII 键，遇到大小写变体、重复键、
// 非规范形态一律 ok=false 交调用方回落整树解析（逐语义等价由对拍测试守住）。
// 与 Lookup 不同的是这里要读 messages 数组内部，因此逐元素只挑 role/content/type/text。
//
// 实现上对 messages 数组用显式循环而不复用 iterArray 闭包：每元素一次闭包捕获会
// 逃逸成 2000+ 次堆分配（300KB 多轮历史实测），手写循环保持近零分配。

import (
	"bytes"
	"encoding/json"
	"strings"
)

// scanTrailingOK 报告 end 之后只剩 JSON 空白（整树 Unmarshal 对尾随非空白会报错）。
func scanTrailingOK(b []byte, end int) bool {
	return skipSpace(b, end) == len(b)
}

// 消息角色分类（只区分会话键派生关心的三种，其余归 roleOther）。
const (
	roleOther = iota
	roleUser
	roleSystem
	roleDeveloper
)

// roleKindOf 把字符串角色映射成枚举。
func roleKindOf(s string) int {
	switch s {
	case "user":
		return roleUser
	case "system":
		return roleSystem
	case "developer":
		return roleDeveloper
	}
	return roleOther
}

// scanMsgRoleContent 扫描一个消息对象（b[i]=='{'）：返回角色分类、content 原始区间
// （hasContent 表示是否出现 content 键）、对象结束偏移与 ok。
// 语义对齐 struct{Role string; Content json.RawMessage}：
//   - 键只认精确拼写（大小写变体 / 转义键 → ok=false 回落）；
//   - role 为 null 或非字符串 → 非字符串在整树解码会报错 → 这里交回落；
//   - 重复 role/content 键 → ok=false 回落（encoding/json 取后者）。
//
// 角色直接比对原始字节（无转义时零分配），仅含转义的 role 才走 json.Unmarshal。
func scanMsgRoleContent(b []byte, i int) (role int, cstart, cend int, hasContent bool, end int, ok bool) {
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == '}' {
		return roleOther, 0, 0, false, i + 1, true
	}
	seenRole, seenContent := false, false
	for {
		key, next, kok := readKey(b, i)
		if !kok {
			return roleOther, 0, 0, false, i, false
		}
		ki, okk := keyClass(key, "role", "content")
		if !okk {
			return roleOther, 0, 0, false, i, false
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return roleOther, 0, 0, false, i, false
		}
		i = skipSpace(b, i+1)
		switch ki {
		case -1:
			j, jok := skipValue(b, i)
			if !jok {
				return roleOther, 0, 0, false, i, false
			}
			i = j
		case 0:
			if seenRole {
				return roleOther, 0, 0, false, i, false
			}
			seenRole = true
			if isNull(b, i) {
				role = roleOther
				i += 4
			} else if b[i] != '"' {
				return roleOther, 0, 0, false, i, false
			} else {
				raw, j, rok := readKey(b, i)
				if !rok {
					return roleOther, 0, 0, false, i, false
				}
				if bytes.IndexByte(raw, '\\') < 0 {
					if bytes.Equal(raw, strUser) {
						role = roleUser
					} else if bytes.Equal(raw, strSystem) {
						role = roleSystem
					} else if bytes.Equal(raw, strDeveloper) {
						role = roleDeveloper
					} else {
						role = roleOther
					}
				} else {
					var s string
					if json.Unmarshal(b[i:j], &s) != nil {
						return roleOther, 0, 0, false, i, false
					}
					role = roleKindOf(s)
				}
				i = j
			}
		default:
			if seenContent {
				return roleOther, 0, 0, false, i, false
			}
			seenContent = true
			j, jok := skipValue(b, i)
			if !jok {
				return roleOther, 0, 0, false, i, false
			}
			cstart, cend, hasContent = i, j, true
			i = j
		}
		i = skipSpace(b, i)
		if i >= len(b) {
			return roleOther, 0, 0, false, i, false
		}
		switch b[i] {
		case ',':
			i = skipSpace(b, i+1)
		case '}':
			return role, cstart, cend, hasContent, i + 1, true
		default:
			return roleOther, 0, 0, false, i, false
		}
	}
}

var (
	strUser      = []byte("user")
	strSystem    = []byte("system")
	strDeveloper = []byte("developer")
)

// LastUserMessage 单遍扫描顶层 messages，返回**最后一条** role=="user" 消息的下标
// 与其 content 的原始字节区间（缺 content 时为 nil）。语义对齐
// `json.Unmarshal(body, &struct{Messages []struct{Role string; Content json.RawMessage}})`：
//   - messages 缺失 / null → (-1, nil, true)；
//   - 消息元素为 null → 零值结构体（跳过）；非对象元素 → 整树解析报错 → 回落；
//   - role 非字符串 → 整树解析报错 → 回落；content 为任意合法 JSON 均可。
//
// ok=false 表示形态超出假设，调用方必须回落整树解析。
func LastUserMessage(body []byte) (int, []byte, bool) {
	i := skipSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return 0, nil, false
	}
	lastIdx := -1
	var lastContent []byte
	foundMessages := false
	end, ok := iterObject(body, i, func(key []byte, val int) (int, bool) {
		ci, kok := keyClass(key, "messages")
		if !kok {
			return 0, false
		}
		if ci < 0 {
			return skipValue(body, val)
		}
		if foundMessages {
			return 0, false
		}
		foundMessages = true
		if isNull(body, val) {
			return skipValue(body, val)
		}
		if body[val] != '[' {
			return 0, false
		}
		j := skipSpace(body, val+1)
		if j < len(body) && body[j] == ']' {
			return j + 1, true
		}
		n := 0
		for {
			ev := skipSpace(body, j)
			if ev >= len(body) {
				return 0, false
			}
			if isNull(body, ev) {
				ne, sok := skipValue(body, ev)
				if !sok {
					return 0, false
				}
				j = ne
			} else if body[ev] != '{' {
				return 0, false
			} else {
				role, cstart, cend, hasContent, ne, mok := scanMsgRoleContent(body, ev)
				if !mok {
					return 0, false
				}
				if role == roleUser {
					lastIdx = n
					if hasContent {
						lastContent = body[cstart:cend]
					} else {
						lastContent = nil
					}
				}
				j = ne
			}
			n++
			j = skipSpace(body, j)
			if j >= len(body) {
				return 0, false
			}
			if body[j] == ',' {
				j = skipSpace(body, j+1)
				continue
			}
			if body[j] == ']' {
				return j + 1, true
			}
			return 0, false
		}
	})
	if !ok || !scanTrailingOK(body, end) {
		return 0, nil, false
	}
	return lastIdx, lastContent, true
}

// DeriveInput 单遍扫描 deriveKey 需要的全部输入：首条非空 system/developer 文本、
// 首条非空 user 内容签名（文本 part 拼接 + 非文本 part 的 "[type]" 占位）、
// 调用方标识（metadata.user_id 优先，其次顶层 user_id）。
//
// 语义逐条对齐 deriveKey / messageText / userContentSignature（整树版）：
//   - 非对象消息被跳过；role 非字符串按空角色处理；
//   - systemText/firstUserText 为空时才继续找下一条（与原循环的 `if x == ""` 一致）；
//   - user 签名：字符串内容原样；数组内容逐 part 取 type/text（非字符串字段按空）；
//     非文本 part 写 "\n[type]\n"，存在非文本 part 时整串 TrimSpace。
//
// ok=false 表示形态超出假设（大小写变体键 / 转义键 / 重复键 / 非规范 part），
// 调用方必须回落整树解析。
func DeriveInput(body []byte) (systemText, firstUserSig, callerID string, ok bool) {
	i := skipSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return "", "", "", false
	}
	seenMessages := false
	seenMeta := false
	seenUserID := false
	sys, userSig := "", ""
	topUserID, metaUserID := "", ""
	end, ok := iterObject(body, i, func(key []byte, val int) (int, bool) {
		ki, kok := keyClass(key, "messages", "metadata", "user_id")
		if !kok {
			return 0, false
		}
		switch ki {
		case -1:
			return skipValue(body, val)
		case 0:
			if seenMessages {
				return 0, false
			}
			seenMessages = true
			if isNull(body, val) {
				return skipValue(body, val)
			}
			if body[val] != '[' {
				return 0, false // messages 非数组 → 整树解析报错 → 回落
			}
			j := skipSpace(body, val+1)
			if j < len(body) && body[j] == ']' {
				return j + 1, true
			}
			for {
				ev := skipSpace(body, j)
				if ev >= len(body) {
					return 0, false
				}
				var ne int
				if isNull(body, ev) || body[ev] != '{' {
					// null / 非对象元素在 []any 里不是 map → 整树版 continue 跳过
					var sok bool
					ne, sok = skipValue(body, ev)
					if !sok {
						return 0, false
					}
				} else {
					role, cstart, cend, hasContent, mend, mok := scanMsgRoleContent(body, ev)
					if !mok {
						return 0, false
					}
					ne = mend
					if sys == "" || userSig == "" {
						switch role {
						case roleSystem, roleDeveloper:
							if sys == "" && hasContent {
								text, tok := scanMessageText(body[cstart:cend])
								if !tok {
									return 0, false
								}
								sys = text
							}
						case roleUser:
							if userSig == "" && hasContent {
								sig, sok := scanUserContentSignature(body[cstart:cend])
								if !sok {
									return 0, false
								}
								userSig = sig
							}
						}
					}
				}
				j = skipSpace(body, ne)
				if j >= len(body) {
					return 0, false
				}
				if body[j] == ',' {
					j = skipSpace(body, j+1)
					continue
				}
				if body[j] == ']' {
					return j + 1, true
				}
				return 0, false
			}
		case 1:
			if seenMeta {
				return 0, false
			}
			seenMeta = true
			if isNull(body, val) {
				return skipValue(body, val)
			}
			if body[val] != '{' {
				// metadata 非对象 → callerIDOf 忽略
				return skipValue(body, val)
			}
			seenNested := false
			endMeta, ok := iterObject(body, val, func(nkey []byte, nval int) (int, bool) {
				ni, nok := keyClass(nkey, "user_id")
				if !nok {
					return 0, false
				}
				if ni < 0 {
					return skipValue(body, nval)
				}
				if seenNested {
					return 0, false
				}
				seenNested = true
				if isNull(body, nval) {
					metaUserID = ""
					return nval + 4, true
				}
				if body[nval] != '"' {
					metaUserID = ""
					return skipValue(body, nval)
				}
				s, next, sok := readStrValue(body, nval)
				if !sok {
					return 0, false
				}
				metaUserID = s
				return next, true
			})
			if !ok {
				return 0, false
			}
			return endMeta, true
		default:
			if seenUserID {
				return 0, false
			}
			seenUserID = true
			if isNull(body, val) {
				topUserID = ""
				return val + 4, true
			}
			if body[val] != '"' {
				topUserID = ""
				return skipValue(body, val)
			}
			s, next, sok := readStrValue(body, val)
			if !sok {
				return 0, false
			}
			topUserID = s
			return next, true
		}
	})
	if !ok || !scanTrailingOK(body, end) {
		return "", "", "", false
	}
	if metaUserID != "" {
		callerID = metaUserID
	} else {
		callerID = topUserID
	}
	return sys, userSig, callerID, true
}

// scanMessageText 对齐 messageText(content any)：
//   - 字符串 → 原文；数组 → 拼接各对象 part 的 text（非字符串按空，非对象 part 跳过）；
//   - 其他类型（数字/布尔/对象/null）→ ""。
func scanMessageText(raw []byte) (string, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return "", true
	}
	if s[0] == '"' {
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return "", true
		}
		return str, true
	}
	if s[0] != '[' {
		return "", true
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", false
	}
	var b strings.Builder
	for _, pr := range parts {
		pt := strings.TrimSpace(string(pr))
		if pt == "" || pt[0] != '{' {
			if pt == "null" {
				continue
			}
			return "", false // 非对象 part：整树版跳过，这里回落最稳
		}
		text, ok := scanPartStringField(pr, "text", false)
		if !ok {
			return "", false
		}
		b.WriteString(text)
	}
	return b.String(), true
}

// scanPartStringField 从 part 对象取单个字符串字段（如 text）：
//   - 缺失 / null → ""；键大小写变体 / 转义键 / 重复键 → ok=false 回落；
//   - non-string 值：strict=true（json.Unmarshal 到 struct 报错）→ ok=false 回落，
//     strict=false（map 的 strOrEmpty）→ ""。
func scanPartStringField(pr []byte, field string, strict bool) (string, bool) {
	i := skipSpace(pr, 0)
	if i >= len(pr) || pr[i] != '{' {
		return "", false
	}
	val := ""
	seen := false
	end, ok := iterObject(pr, i, func(key []byte, v int) (int, bool) {
		ki, kok := keyClass(key, field)
		if !kok {
			return 0, false
		}
		if ki < 0 {
			return skipValue(pr, v)
		}
		if seen {
			return 0, false
		}
		seen = true
		if isNull(pr, v) {
			val = ""
			return v + 4, true
		}
		if pr[v] != '"' {
			if strict {
				return 0, false
			}
			val = ""
			return skipValue(pr, v)
		}
		s, next, sok := readStrValue(pr, v)
		if !sok {
			return 0, false
		}
		val = s
		return next, true
	})
	if !ok || !scanTrailingOK(pr, end) {
		return "", false
	}
	return val, true
}

// scanUserContentSignature 对齐 userContentSignature(content any) 经 json.Marshal
// 往返后的结果：字符串原样；数组逐 part 按 type/text；其他类型 ""。
func scanUserContentSignature(raw []byte) (string, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return "", true
	}
	if s[0] == '"' {
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return "", true
		}
		return str, true
	}
	if s[0] != '[' {
		return "", true
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", true
	}
	var b strings.Builder
	hasNonText := false
	for _, pr := range parts {
		pt := strings.TrimSpace(string(pr))
		if pt == "null" {
			continue // 零值结构体：type=""、text="" → 文本 part 追加空串
		}
		if pt == "" || pt[0] != '{' {
			return "", false
		}
		// 还原 json.Unmarshal 到 struct{Type, Text string}：非字符串字段会报错 →
		// 整树版返回 ""；这里回落由整树版给出权威结果。
		typ, ok := scanPartStringField(pr, "type", true)
		if !ok {
			return "", false
		}
		text, ok2 := scanPartStringField(pr, "text", true)
		if !ok2 {
			return "", false
		}
		if typ == "" || typ == "text" {
			b.WriteString(text)
			continue
		}
		hasNonText = true
		b.WriteString("\n[" + typ + "]\n")
	}
	out := b.String()
	if !hasNonText {
		return out, true
	}
	return strings.TrimSpace(out), true
}
