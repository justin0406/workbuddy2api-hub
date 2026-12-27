package jsonscan

import (
	"bytes"
	"encoding/json"
)

// ScanAll（WB-23）：一次整包语法校验 + 一次顶层/消息遍历，把 chat 请求入站热路径
// 需要的全部形态结果收拢到同一个结果对象里：
//   - ChatPeek（stream/model）
//   - Lookup 的显式会话键（顶层 conversation_id/conversationId/prompt_cache_key/user_id
//     与 metadata 下 conversation_id/conversationId/user_id）
//   - CountMessages（messages 元素个数）
//   - FirstMessageRole（首条消息 role）
//   - LastUserMessage（最后一条 user 的下标与 content 原始区间）
//   - DeriveInput（首条非空 system/developer 文本、首条 user 内容签名、callerID）
//
// 每个字段带独立 ok 标志，语义与对应的单项入口**逐项一致**：ok=false 时调用方只对
// 该字段回落到单项入口（它自己还可能再回落整树解析），不会把歧义传播成错误结果。
// 合法 JSON 判定（json.Valid）只做一次，对应单次 ScanAll.Valid。

// Scan 是 ScanAll 的结果。零值表示非法 JSON（Valid=false）。
type Scan struct {
	Valid bool

	// ChatPeek
	PeekOK bool
	Stream bool
	Model  string

	// Lookup（显式会话键；只收字符串值）
	LookupOK bool
	Top      map[string]string
	Nested   map[string]string

	// CountMessages（完整计数，不截断）
	MsgCountOK bool
	MsgCount   int

	// FirstMessageRole
	FirstRoleOK bool
	FirstRole   string

	// LastUserMessage（idx<0 表示没有 user 消息）
	LastUserOK      bool
	LastUserIdx     int
	LastUserContent []byte

	// DeriveInput
	DeriveOK     bool
	SystemText   string
	FirstUserSig string
	CallerID     string
}

func (s *Scan) top() map[string]string {
	if s.Top == nil {
		s.Top = make(map[string]string, 4)
	}
	return s.Top
}

func (s *Scan) nested() map[string]string {
	if s.Nested == nil {
		s.Nested = make(map[string]string, 2)
	}
	return s.Nested
}

// scanAllState 是 messages 单遍遍历的回填状态。
type scanAllState struct {
	msgCount        int
	msgCountOK      bool
	firstRole       string
	firstRoleSet    bool
	lastUserIdx     int
	lastUserContent []byte
	sys             string
	userSig         string
	deriveOK        bool
	lastUserOK      bool
}

// ScanAll 单次遍历 body 生成 Scan。非法 JSON 返回 Valid=false（所有 ok 均为 false）。
func ScanAll(body []byte) *Scan {
	s := &Scan{LastUserIdx: -1}
	if !validJSON(body) {
		return s
	}
	s.Valid = true
	// 各消费者「没见到对应键」时的默认语义：
	//   CountMessages → (0,false)；FirstMessageRole → ("",false)；
	//   LastUserMessage → (-1,nil,true)；DeriveInput → ("","","",true)。
	peekOK, lookupOK := true, true
	st := scanAllState{lastUserIdx: -1, deriveOK: true, lastUserOK: true}
	seenStream, seenModel := false, false
	seenMessages, seenMeta, seenUserID, seenNestedMeta := false, false, false, false
	topUserID, metaUserID := "", ""

	i := skipSpace(body, 0)
	if i >= len(body) || body[i] != '{' {
		return s
	}
	i++
	for {
		i = skipSpace(body, i)
		if i >= len(body) {
			lookupOK = false
			break
		}
		if body[i] == '}' {
			i++
			break
		}
		key, next, kok := readKey(body, i)
		if !kok {
			lookupOK, peekOK = false, false
			st.deriveOK, st.lastUserOK = false, false
			break
		}
		i = skipSpace(body, next)
		if i >= len(body) || body[i] != ':' {
			lookupOK, peekOK = false, false
			st.deriveOK, st.lastUserOK = false, false
			break
		}
		i = skipSpace(body, i + 1)
		val := i

		// 各消费者的严格键分类（与单项入口的 keyClass 调用一一对应）。
		if _, ok := keyClass(key, "stream", "model"); !ok {
			peekOK = false
		}
		dvIdx, dvOK := keyClass(key, "messages", "metadata", "user_id")
		if !dvOK {
			st.deriveOK = false
		}
		luIdx, luOK := keyClass(key, "messages")
		if !luOK {
			st.lastUserOK = false
		}

		ks := string(key)
		var j int
		switch ks {
		case "stream":
			if seenStream {
				peekOK = false
			}
			seenStream = true
			switch {
			case isNull(body, val):
				j = val + 4
			case val+4 <= len(body) && string(body[val:val+4]) == "true":
				s.Stream = true
				j = val + 4
			case val+5 <= len(body) && string(body[val:val+5]) == "false":
				s.Stream = false
				j = val + 5
			default:
				peekOK = false
				var ok bool
				j, ok = skipValue(body, val)
				if !ok {
					lookupOK = false
					goto done
				}
			}
		case "model":
			if seenModel {
				peekOK = false
			}
			seenModel = true
			if isNull(body, val) {
				s.Model = ""
				j = val + 4
			} else if body[val] == '"' {
				v, after, ok := readStrValue(body, val)
				if !ok {
					peekOK = false
					j, _ = skipValue(body, val)
				} else {
					s.Model = v
					j = after
				}
			} else {
				peekOK = false
				var ok bool
				j, ok = skipValue(body, val)
				if !ok {
					lookupOK = false
					goto done
				}
			}
		case "messages":
			if seenMessages {
				// 重复 messages：单项入口语义不同，全部交回落；Lookup 照常跳过。
				st.deriveOK, st.lastUserOK = false, false
				st.msgCountOK, st.firstRoleSet = false, false
				j, _ = skipValue(body, val)
				break
			}
			seenMessages = true
			switch {
			case isNull(body, val):
				// CountMessages false；FirstRole 非数组 false；LastUser (-1,true)；Derive 跳过。
				j, _ = skipValue(body, val)
			case body[val] != '[':
				st.msgCountOK, st.firstRoleSet = false, false
				st.lastUserOK, st.deriveOK = false, false
				j, _ = skipValue(body, val)
			default:
				j = scanAllMessages(body, val, &st)
			}
		case "metadata":
			if dvIdx != 1 {
				st.deriveOK = false
			}
			if seenMeta {
				st.deriveOK = false
			}
			seenMeta = true
			if isNull(body, val) || body[val] != '{' {
				j, _ = skipValue(body, val)
				break
			}
			jj := skipSpace(body, val+1)
			if jj < len(body) && body[jj] == '}' {
				j = jj + 1
				break
			}
			for {
				nkey, nnext, nok := readKey(body, jj)
				if !nok {
					lookupOK = false
					j = len(body)
					break
				}
				jj = skipSpace(body, nnext)
				if jj >= len(body) || body[jj] != ':' {
					lookupOK = false
					j = len(body)
					break
				}
				jj = skipSpace(body, jj+1)
				nks := string(nkey)
				isLookupKey := matchAny(nkey, []string{"conversation_id", "conversationId", "user_id"})
				var ns string
				isStr := false
				if body[jj] == '"' {
					if v, after, sok := readStrValue(body, jj); sok {
						ns, isStr = v, true
						jj = skipSpace(body, after)
					} else {
						nc, sok := skipValue(body, jj)
						if !sok {
							lookupOK = false
							j = len(body)
							break
						}
						jj = skipSpace(body, nc)
					}
				} else {
					nc, sok := skipValue(body, jj)
					if !sok {
						lookupOK = false
						j = len(body)
						break
					}
					jj = skipSpace(body, nc)
				}
				if isLookupKey && isStr {
					s.nested()[nks] = ns
				}
				ni, nok2 := keyClass(nkey, "user_id")
				if !nok2 {
					st.deriveOK = false
				} else if ni == 0 {
					if seenNestedMeta {
						st.deriveOK = false
					}
					seenNestedMeta = true
					if isStr {
						metaUserID = ns
					} else {
						metaUserID = ""
					}
				}
				if jj >= len(body) {
					lookupOK = false
					j = len(body)
					break
				}
				if body[jj] == ',' {
					jj = skipSpace(body, jj+1)
					continue
				}
				if body[jj] == '}' {
					j = jj + 1
					break
				}
				lookupOK = false
				j = len(body)
				break
			}
		case "user_id":
			if dvIdx != 2 {
				st.deriveOK = false
			}
			if seenUserID {
				st.deriveOK = false
			}
			seenUserID = true
			if isNull(body, val) {
				topUserID = ""
				j = val + 4
			} else if body[val] == '"' {
				v, after, ok := readStrValue(body, val)
				if !ok {
					st.deriveOK = false
					j, _ = skipValue(body, val)
				} else {
					topUserID = v
					s.top()["user_id"] = v
					j = after
				}
			} else {
				topUserID = ""
				var ok bool
				j, ok = skipValue(body, val)
				if !ok {
					lookupOK = false
					goto done
				}
			}
		case "conversation_id", "conversationId", "prompt_cache_key":
			if body[val] == '"' {
				if v, after, ok := readStrValue(body, val); ok {
					s.top()[ks] = v
					j = after
					break
				}
			}
			var ok bool
			j, ok = skipValue(body, val)
			if !ok {
				lookupOK = false
				goto done
			}
		default:
			_ = luIdx
			_ = dvIdx
			var ok bool
			j, ok = skipValue(body, val)
			if !ok {
				lookupOK = false
				goto done
			}
		}
		if j <= val {
			lookupOK, peekOK = false, false
			st.deriveOK, st.lastUserOK = false, false
			break
		}
		i = skipSpace(body, j)
		if i >= len(body) {
			lookupOK = false
			break
		}
		if body[i] == ',' {
			i++
			continue
		}
		if body[i] == '}' {
			i++
			break
		}
		lookupOK = false
		break
	}

done:
	if i < len(body) && skipSpace(body, i) < len(body) {
		lookupOK = false
	}
	s.PeekOK = peekOK
	if !peekOK {
		s.Stream, s.Model = false, ""
	}
	s.LookupOK = lookupOK
	if st.msgCountOK {
		s.MsgCountOK = true
		s.MsgCount = st.msgCount
	}
	if st.firstRoleSet {
		s.FirstRoleOK = true
		s.FirstRole = st.firstRole
	}
	if st.lastUserOK {
		s.LastUserOK = true
		s.LastUserIdx = st.lastUserIdx
		s.LastUserContent = st.lastUserContent
	} else {
		s.LastUserOK = false
		s.LastUserIdx = -1
		s.LastUserContent = nil
	}
	if st.deriveOK {
		s.DeriveOK = true
		s.SystemText = st.sys
		s.FirstUserSig = st.userSig
		if metaUserID != "" {
			s.CallerID = metaUserID
		} else {
			s.CallerID = topUserID
		}
	}
	if s.LookupOK {
		if s.Top == nil {
			s.Top = map[string]string{}
		}
		if s.Nested == nil {
			s.Nested = map[string]string{}
		}
	}
	return s
}

// scanAllMessages 单遍遍历 messages 数组，回填 count / firstRole / lastUser / derive，
// 返回数组结束后的偏移。
func scanAllMessages(body []byte, val int, st *scanAllState) int {
	st.msgCountOK = true
	j := skipSpace(body, val+1)
	if j < len(body) && body[j] == ']' {
		return j + 1
	}
	first := true
	for {
		ev := skipSpace(body, j)
		if ev >= len(body) {
			st.lastUserOK, st.deriveOK = false, false
			return len(body)
		}
		n := st.msgCount
		st.msgCount++
		var ne int
		switch {
		case isNull(body, ev):
			var sok bool
			ne, sok = skipValue(body, ev)
			if !sok {
				st.lastUserOK, st.deriveOK = false, false
				return len(body)
			}
		case body[ev] != '{':
			var sok bool
			ne, sok = skipValue(body, ev)
			if !sok {
				st.lastUserOK, st.deriveOK = false, false
				return len(body)
			}
			st.lastUserOK = false
		default:
			ms := scanMsgFields(body, ev, first)
			if !ms.ok {
				st.lastUserOK, st.deriveOK = false, false
				if first {
					st.firstRoleSet = false
				}
				var sok bool
				ne, sok = skipValue(body, ev)
				if !sok {
					return len(body)
				}
			} else {
				ne = ms.end
				if first && ms.roleStrSet {
					st.firstRole = ms.roleStr
					st.firstRoleSet = true
				}
				if ms.role == roleUser {
					st.lastUserIdx = n
					if ms.hasContent {
						st.lastUserContent = body[ms.cstart:ms.cend]
					} else {
						st.lastUserContent = nil
					}
				}
				if st.deriveOK && (st.sys == "" || st.userSig == "") {
					switch ms.role {
					case roleSystem, roleDeveloper:
						if st.sys == "" && ms.hasContent {
							text, tok := scanMessageText(body[ms.cstart:ms.cend])
							if !tok {
								st.deriveOK = false
							} else {
								st.sys = text
							}
						}
					case roleUser:
						if st.userSig == "" && ms.hasContent {
							sig, sok := scanUserContentSignature(body[ms.cstart:ms.cend])
							if !sok {
								st.deriveOK = false
							} else {
								st.userSig = sig
							}
						}
					}
				}
			}
		}
		first = false
		j = skipSpace(body, ne)
		if j >= len(body) {
			st.lastUserOK, st.deriveOK = false, false
			return len(body)
		}
		if body[j] == ',' {
			j = skipSpace(body, j+1)
			continue
		}
		if body[j] == ']' {
			return j + 1
		}
		st.lastUserOK, st.deriveOK = false, false
		st.msgCountOK = false
		return j
	}
}

// msgFields 是 scanMsgRoleContent 的合并版：额外带回首条消息的原始 role 字符串
// （只在首条消息解码，避免每条消息都分配一个 role 字符串）。
type msgFields struct {
	role       int
	roleStr    string
	roleStrSet bool
	cstart     int
	cend       int
	hasContent bool
	end        int
	ok         bool
}

func scanMsgFields(b []byte, i int, wantRoleStr bool) msgFields {
	out := msgFields{end: i}
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == '}' {
		out.end = i + 1
		out.ok = true
		return out
	}
	seenRole, seenContent := false, false
	for {
		key, next, kok := readKey(b, i)
		if !kok {
			return out
		}
		ki, okk := keyClass(key, "role", "content")
		if !okk {
			return out
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return out
		}
		i = skipSpace(b, i+1)
		switch ki {
		case -1:
			j, jok := skipValue(b, i)
			if !jok {
				return out
			}
			i = j
		case 0:
			if seenRole {
				return out
			}
			seenRole = true
			if isNull(b, i) {
				out.role = roleOther
				i += 4
			} else if b[i] != '"' {
				return out
			} else {
				raw, j, rok := readKey(b, i)
				if !rok {
					return out
				}
				if bytes.IndexByte(raw, '\\') < 0 {
					switch {
					case bytes.Equal(raw, strUser):
						out.role = roleUser
						if wantRoleStr {
							out.roleStr, out.roleStrSet = "user", true
						}
					case bytes.Equal(raw, strSystem):
						out.role = roleSystem
						if wantRoleStr {
							out.roleStr, out.roleStrSet = "system", true
						}
					case bytes.Equal(raw, strDeveloper):
						out.role = roleDeveloper
						if wantRoleStr {
							out.roleStr, out.roleStrSet = "developer", true
						}
					default:
						out.role = roleOther
						if wantRoleStr {
							out.roleStr, out.roleStrSet = string(raw), true
						}
					}
				} else {
					var s string
					if json.Unmarshal(b[i:j], &s) != nil {
						return out
					}
					out.role = roleKindOf(s)
					if wantRoleStr {
						out.roleStr, out.roleStrSet = s, true
					}
				}
				i = j
			}
		default:
			if seenContent {
				return out
			}
			seenContent = true
			j, jok := skipValue(b, i)
			if !jok {
				return out
			}
			out.cstart, out.cend, out.hasContent = i, j, true
			i = j
		}
		i = skipSpace(b, i)
		if i >= len(b) {
			return out
		}
		switch b[i] {
		case ',':
			i = skipSpace(b, i+1)
		case '}':
			out.end = i + 1
			out.ok = true
			return out
		default:
			return out
		}
	}
}

// validJSON 是整包 JSON 合法性判定（单次调用，语义与 json.Valid 一致）。
func validJSON(body []byte) bool {
	return json.Valid(body)
}
