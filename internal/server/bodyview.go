package server

import (
	"encoding/json"

	"github.com/justin0406/workbuddy2api-hub/internal/jsonscan"
	"github.com/justin0406/workbuddy2api-hub/internal/session"
)

// bodyView（WB-23）是单个 chat 请求的请求体视图：
//   - 整包 json.Valid + 单次形态遍历（jsonscan.ScanAll）：ChatPeek / 显式会话键 /
//     CountMessages / FirstMessageRole / LastUserMessage / DeriveInput 共用一份结果；
//   - 整树对象懒解析缓存：model/auto/别名改写与出站 prepareBody 共享同一次
//     json.Unmarshal（prepareBody 通过 ChatMeta.BodyObj 取走对象所有权后本视图
//     不再持有该 map，避免把出站改写结果误当入站原文）；
//   - 会话键衍生结果按当前 raw 缓存：ExtractKey / DeriveCacheKey / TurnKey /
//     ResolveConversationID / TooLongForStick 同请求内各只算一次。
//
// 任何 body 字节改写都必须经 Reset（或 Flush）失效缓存，保证不会拿旧解析结果
// 覆盖别人的修改。非并发安全：只服务请求主协程（续写层会清空 BodyObj）。
type bodyView struct {
	raw  []byte
	scan *jsonscan.Scan

	obj      map[string]any
	objReady bool
	objOK    bool
	objDirty bool

	sessHeader string
	sessDone   bool
	sessKey    string

	deriveDone bool
	deriveKey  string

	turnDone bool
	turnKey  string

	convDone bool
	convID   string

	msgDone  bool
	msgCount int
}

func newBodyView(raw []byte) *bodyView { return &bodyView{raw: raw} }

// Reset 换入新的 body 字节并清空全部解析缓存。
func (v *bodyView) Reset(raw []byte) {
	v.raw = raw
	v.scan = nil
	v.obj = nil
	v.objReady, v.objOK, v.objDirty = false, false, false
	v.sessHeader, v.sessDone, v.sessKey = "", false, ""
	v.deriveDone, v.deriveKey = false, ""
	v.turnDone, v.turnKey = false, ""
	v.convDone, v.convID = false, ""
	v.msgDone, v.msgCount = false, 0
}

func (v *bodyView) Raw() []byte { return v.raw }

// Scan 懒执行 ScanAll（整包校验 + 单次形态遍历）。
func (v *bodyView) Scan() *jsonscan.Scan {
	if v.scan == nil {
		v.scan = jsonscan.ScanAll(v.raw)
	}
	return v.scan
}

// Obj 懒解析整树对象（请求内缓存）。返回的 map 可被调用方就地改写，改写后必须
// 调用 MarkDirty + Flush 才会落回 raw。
func (v *bodyView) Obj() (map[string]any, bool) {
	if v.objReady {
		return v.obj, v.objOK
	}
	var obj map[string]any
	if err := json.Unmarshal(v.raw, &obj); err != nil {
		v.obj, v.objOK, v.objReady = nil, false, true
		return nil, false
	}
	v.obj, v.objOK, v.objReady = obj, true, true
	return obj, true
}

func (v *bodyView) MarkDirty()  { v.objDirty = true }
func (v *bodyView) Dirty() bool { return v.objDirty }

// Flush 把对象改动 Marshal 回 raw（保留对象缓存与 raw 同源）。无改动时零开销。
func (v *bodyView) Flush() ([]byte, bool) {
	if !v.objDirty {
		return v.raw, true
	}
	if v.obj == nil {
		return v.raw, true
	}
	v.objDirty = false
	nb, err := json.Marshal(v.obj)
	if err != nil {
		return v.raw, false
	}
	v.raw = nb
	// raw 变了：形态扫描与派生键缓存全部失效（对象缓存仍有效）。
	v.scan = nil
	v.sessHeader, v.sessDone, v.sessKey = "", false, ""
	v.deriveDone, v.deriveKey = false, ""
	v.turnDone, v.turnKey = false, ""
	v.convDone, v.convID = false, ""
	v.msgDone, v.msgCount = false, 0
	return nb, true
}

// TakeObj 是交给 upstream.ChatMeta.BodyObj 的单次取用入口：
//   - 已有缓存对象且未 dirty → 取走并清空缓存（所有权移交 prepareBody）；
//   - 尚未解析 → 直接从 raw 解析一份新对象返回（不缓存，所有权直接移交）；
//   - dirty（调用方忘了 Flush）或非法 JSON → nil，上游按字节路径自行解析。
func (v *bodyView) TakeObj() map[string]any {
	if v.objDirty {
		return nil
	}
	if v.objReady {
		if !v.objOK || v.obj == nil {
			return nil
		}
		obj := v.obj
		v.obj, v.objReady, v.objOK = nil, false, false
		return obj
	}
	var obj map[string]any
	if err := json.Unmarshal(v.raw, &obj); err != nil || obj == nil {
		return nil
	}
	return obj
}

// SessionKey 对齐 session.ExtractKeyWithHeader。
func (v *bodyView) SessionKey(header string) string {
	if v.sessDone && v.sessHeader == header {
		return v.sessKey
	}
	v.sessKey = session.ExtractKeyWithHeaderScan(v.raw, header, v.Scan())
	v.sessHeader, v.sessDone = header, true
	return v.sessKey
}

// DeriveCacheKey 对齐 session.DeriveCacheKey。
func (v *bodyView) DeriveCacheKey() string {
	if !v.deriveDone {
		v.deriveKey = session.DeriveCacheKeyScan(v.raw, v.Scan())
		v.deriveDone = true
	}
	return v.deriveKey
}

// TurnKey 对齐 session.TurnKey。
func (v *bodyView) TurnKey() string {
	if !v.turnDone {
		v.turnKey = session.TurnKeyScan(v.raw, v.Scan())
		v.turnDone = true
	}
	return v.turnKey
}

// ConversationID 对齐 session.ResolveConversationID。
func (v *bodyView) ConversationID() string {
	if !v.convDone {
		v.convID = session.ResolveConversationIDScan(v.raw, v.Scan())
		v.convDone = true
	}
	return v.convID
}

// MsgCount 对齐 conversationMsgCount（ScanAll 的完整计数；歧义时回落单项扫描）。
func (v *bodyView) MsgCount() int {
	if !v.msgDone {
		sc := v.Scan()
		if sc.MsgCountOK {
			v.msgCount = sc.MsgCount
		} else {
			v.msgCount = conversationMsgCount(v.raw)
		}
		v.msgDone = true
	}
	return v.msgCount
}

// TooLongForStick 对齐 session.TooLongForStick。
func (v *bodyView) TooLongForStick(max int) bool {
	return session.TooLongForStickScan(v.raw, max, v.Scan())
}
