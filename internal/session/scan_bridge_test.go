package session

import (
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/jsonscan"
)

// WB-23 对拍：ScanAll + bridge 的结果必须与原有单项/整树入口逐字节一致（含歧义
// 形态回落到整树解析的路径）。
func TestScanBridgeMatchesOriginal(t *testing.T) {
	for _, b := range scanEquivBodies() {
		body := []byte(b)
		sc := jsonscan.ScanAll(body)
		if got, want := ExtractKeyScan(body, sc), ExtractKey(body); got != want {
			t.Errorf("ExtractKeyScan(%s) = %q want %q", b, got, want)
		}
		if got, want := ExtractKeyWithHeaderScan(body, "hdr-1", sc), ExtractKeyWithHeader(body, "hdr-1"); got != want {
			t.Errorf("ExtractKeyWithHeaderScan hdr(%s) = %q want %q", b, got, want)
		}
		if got, want := ExtractKeyWithHeaderScan(body, "", sc), ExtractKeyWithHeader(body, ""); got != want {
			t.Errorf("ExtractKeyWithHeaderScan(%s) = %q want %q", b, got, want)
		}
		if got, want := DeriveCacheKeyScan(body, sc), DeriveCacheKey(body); got != want {
			t.Errorf("DeriveCacheKeyScan(%s) = %q want %q", b, got, want)
		}
		if got, want := TurnKeyScan(body, sc), TurnKey(body); got != want {
			t.Errorf("TurnKeyScan(%s) = %q want %q", b, got, want)
		}
		if got, want := ResolveConversationIDScan(body, sc), ResolveConversationID(body); got != want {
			t.Errorf("ResolveConversationIDScan(%s) = %q want %q", b, got, want)
		}
		for _, max := range []int{0, 1, 3, 10} {
			if got, want := TooLongForStickScan(body, max, sc), TooLongForStick(body, max); got != want {
				t.Errorf("TooLongForStickScan(%s,%d) = %v want %v", b, max, got, want)
			}
		}
	}
}

// 规范形态走 ScanAll 快路径：bridge 不应触发整树解析计数。
func TestScanBridgeNoFullParse(t *testing.T) {
	body := []byte(`{"metadata":{"user_id":"u1","conversation_id":"c1"},"conversation_id":"t1","prompt_cache_key":"p1","messages":[{"role":"system","content":"sys"},{"role":"user","content":"u"}]}`)
	sc := jsonscan.ScanAll(body)
	ResetParseCount()
	_ = ExtractKeyScan(body, sc)
	_ = DeriveCacheKeyScan(body, sc)
	_ = TurnKeyScan(body, sc)
	_ = ResolveConversationIDScan(body, sc)
	_ = TooLongForStickScan(body, 5, sc)
	if n := ParseCount(); n != 0 {
		t.Fatalf("规范形态不应触发整树解析, ParseCount=%d", n)
	}
}
