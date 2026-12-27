package session

// 本文件是 WB-23 的桥接：调用方（server.bodyView）已用 jsonscan.ScanAll 做了单次
// 整包校验与单次遍历，这里直接用 Scan 的对应字段计算结果；对应字段 ok=false 时
// 回落到原有单项入口（它自身还会再回落到整树解析），语义逐字节一致。

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/justin0406/workbuddy2api-hub/internal/jsonscan"
)

// explicitKeyFromScan 对齐 explicitSessionKey：从 Scan 的 Lookup 结果按同一顺序取键。
func explicitKeyFromScan(sc *jsonscan.Scan) (key string, hasUser bool, ok bool) {
	if sc == nil || !sc.LookupOK {
		return "", false, false
	}
	top := func(k string) string {
		if sc.Top == nil {
			return ""
		}
		return sc.Top[k]
	}
	nested := func(k string) string {
		if sc.Nested == nil {
			return ""
		}
		return sc.Nested[k]
	}
	hasUser = top("user_id") != "" || nested("user_id") != ""
	switch {
	case nested("conversation_id") != "":
		return nested("conversation_id"), hasUser, true
	case nested("conversationId") != "":
		return nested("conversationId"), hasUser, true
	case top("conversation_id") != "":
		return top("conversation_id"), hasUser, true
	case top("conversationId") != "":
		return top("conversationId"), hasUser, true
	case top("prompt_cache_key") != "":
		return top("prompt_cache_key"), hasUser, true
	}
	return "", hasUser, true
}

// ExtractKeyWithHeaderScan 是 ExtractKeyWithHeader 的 Scan 复用版。
func ExtractKeyWithHeaderScan(body []byte, sessionID string, sc *jsonscan.Scan) string {
	if sessionID = strings.TrimSpace(sessionID); sessionID != "" {
		sum := sha256.Sum256([]byte(sessionID))
		return headerKeyPrefix + hex.EncodeToString(sum[:16])
	}
	return ExtractKeyScan(body, sc)
}

// ExtractKeyScan 是 ExtractKey 的 Scan 复用版（不含请求头）。
func ExtractKeyScan(body []byte, sc *jsonscan.Scan) string {
	if len(body) == 0 {
		return ""
	}
	if sc != nil && sc.LookupOK {
		if key, hasUser, ok := explicitKeyFromScan(sc); ok {
			if key != "" {
				return key
			}
			if hasUser {
				return ""
			}
		}
		if sc.DeriveOK {
			if sc.FirstUserSig == "" {
				return ""
			}
			return deriveKeyFromParts(sc.SystemText, sc.FirstUserSig, sc.CallerID)
		}
		// 显式键扫描可用但消息内容形态歧义 → 派生走单项扫描/整树回落。
		return DeriveCacheKey(body)
	}
	return ExtractKey(body)
}

// DeriveCacheKeyScan 是 DeriveCacheKey 的 Scan 复用版。
func DeriveCacheKeyScan(body []byte, sc *jsonscan.Scan) string {
	if len(body) == 0 {
		return ""
	}
	if sc != nil && sc.DeriveOK {
		if sc.FirstUserSig == "" {
			return ""
		}
		return deriveKeyFromParts(sc.SystemText, sc.FirstUserSig, sc.CallerID)
	}
	return DeriveCacheKey(body)
}

// TurnKeyScan 是 TurnKey 的 Scan 复用版。
func TurnKeyScan(body []byte, sc *jsonscan.Scan) string {
	if len(body) == 0 {
		return ""
	}
	if sc != nil && sc.LastUserOK {
		if sc.LastUserIdx < 0 {
			return ""
		}
		sig := contentSignature(sc.LastUserContent)
		if sig == "" {
			return ""
		}
		return fmt.Sprintf("u%d:%s", sc.LastUserIdx, sig)
	}
	return TurnKey(body)
}

// ResolveConversationIDScan 是 ResolveConversationID 的 Scan 复用版。
func ResolveConversationIDScan(body []byte, sc *jsonscan.Scan) string {
	if len(body) == 0 {
		return ""
	}
	if sc != nil && sc.LookupOK {
		nested := func(k string) string {
			if sc.Nested == nil {
				return ""
			}
			return sc.Nested[k]
		}
		top := func(k string) string {
			if sc.Top == nil {
				return ""
			}
			return sc.Top[k]
		}
		if v := nested("conversation_id"); v != "" {
			return v
		}
		if v := nested("conversationId"); v != "" {
			return v
		}
		if v := top("conversation_id"); v != "" {
			return v
		}
		return top("conversationId")
	}
	return ResolveConversationID(body)
}

// TooLongForStickScan 是 TooLongForStick 的 Scan 复用版。
func TooLongForStickScan(body []byte, max int, sc *jsonscan.Scan) bool {
	if max <= 0 {
		return false
	}
	if sc != nil && sc.MsgCountOK {
		return sc.MsgCount > max
	}
	return TooLongForStick(body, max)
}
