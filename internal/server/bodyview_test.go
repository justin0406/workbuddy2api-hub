package server

import (
	"bytes"
	"encoding/json"
	"testing"
)

// WB-23：bodyView 的 ScanAll 缓存、对象懒解析/Flush 回写与 TakeObj 单次移交。
func TestBodyViewScanCacheAndObjLifecycle(t *testing.T) {
	raw := []byte(`{"model":"cn:glm-5.2","stream":true,"metadata":{"conversation_id":"c1"},"messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}]}`)
	bv := newBodyView(raw)
	sc := bv.Scan()
	if !sc.Valid || !sc.PeekOK || !sc.Stream || sc.Model != "cn:glm-5.2" {
		t.Fatalf("ScanAll peek 异常: %+v", sc)
	}
	if bv.Scan() != sc {
		t.Fatal("Scan 应缓存同一结果")
	}
	if got := bv.SessionKey(""); got != "c1" {
		t.Fatalf("SessionKey=%q want c1", got)
	}
	if got := bv.ConversationID(); got != "c1" {
		t.Fatalf("ConversationID=%q want c1", got)
	}
	if got := bv.MsgCount(); got != 2 {
		t.Fatalf("MsgCount=%d want 2", got)
	}
	tk := bv.TurnKey()
	if tk == "" {
		t.Fatal("TurnKey 应非空")
	}
	if got := bv.DeriveCacheKey(); got == "" || got != bv.DeriveCacheKey() {
		t.Fatalf("DeriveCacheKey=%q 应稳定非空", got)
	}

	// 整树对象懒解析 + 就地改写后 Flush 回写。
	obj, ok := bv.Obj()
	if !ok || obj["model"] != "cn:glm-5.2" {
		t.Fatalf("Obj=%v ok=%v", obj, ok)
	}
	obj["model"] = "glm-5.2"
	bv.MarkDirty()
	if !bv.Dirty() {
		t.Fatal("MarkDirty 后 Dirty 应为 true")
	}
	nb, ok := bv.Flush()
	if !ok || !json.Valid(nb) || !bytes.Contains(nb, []byte(`"model":"glm-5.2"`)) {
		t.Fatalf("Flush 结果异常: ok=%v body=%s", ok, nb)
	}
	if !bytes.Equal(bv.Raw(), nb) {
		t.Fatal("Flush 后 Raw 应为新字节")
	}
	if o2, ok := bv.Obj(); !ok || len(o2) == 0 {
		t.Fatal("Flush 后对象缓存应保留")
	}
	// raw 变化后（Flush）派生缓存必须失效并重算。
	if got := bv.TurnKey(); got != tk {
		t.Fatalf("Flush 后 TurnKey 应保持不变（同语义重算），got %q want %q", got, tk)
	}

	// TakeObj 单次移交：取走后缓存清空，后续 Obj 从 raw 重新解析。
	o1 := bv.TakeObj()
	if o1 == nil {
		t.Fatal("TakeObj 应返回对象")
	}
	if o1["model"] != "glm-5.2" {
		t.Fatalf("TakeObj model=%v", o1["model"])
	}
	o3, ok := bv.Obj()
	if !ok || o3 == nil {
		t.Fatal("TakeObj 后 Obj 应能从 raw 重新解析")
	}
	if _, exists := o3["__mutated_after_take"]; exists {
		t.Fatal("不应复用已移交的 map")
	}

	// Reset 清空全部缓存。
	bv.Reset([]byte(`{"model":"x","stream":false,"messages":[]}`))
	if sc2 := bv.Scan(); sc2 == sc || sc2.Model != "x" || sc2.Stream {
		t.Fatalf("Reset 后 Scan 应重算: %+v", sc2)
	}
	if bv.MsgCount() != 0 {
		t.Fatalf("Reset 后 MsgCount=%d want 0", bv.MsgCount())
	}
}

// WB-23：dirty 未 Flush 时 TakeObj 返回 nil（防御性回落字节路径）。
func TestBodyViewTakeObjRefusesDirty(t *testing.T) {
	bv := newBodyView([]byte(`{"model":"m","messages":[]}`))
	obj, ok := bv.Obj()
	if !ok {
		t.Fatal("Obj 应成功")
	}
	obj["model"] = "m2"
	bv.MarkDirty()
	if got := bv.TakeObj(); got != nil {
		t.Fatalf("dirty 时 TakeObj 应返回 nil, got %v", got)
	}
}
