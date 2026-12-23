package pool

import (
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// TPM 预扣：突发并发时在途请求也占额度（纯事后记账时窗口还是空的，全部先通过）。
func TestTPMReserveBlocksBurst(t *testing.T) {
	p := New("")
	p.SetMaxTPM(1000)
	a := &auth.Auth{UID: "u1", AccessToken: "a", ExpiresAt: 9999999999}
	p.Add(a)

	// 还没有任何真实 usage：三次预扣各 400，第三次就应该把号判满。
	if !p.AcquireWithEstimate("u1", 400) {
		t.Fatal("第一次应放行")
	}
	if !p.AcquireWithEstimate("u1", 400) {
		t.Fatal("第二次应放行（800 < 1000）")
	}
	p.mu.RLock()
	e := p.byUID["u1"]
	full := p.tpmFull(e, time.Now())
	p.mu.RUnlock()
	if full {
		t.Fatal("800 < 1000 时不该判满")
	}
	if !p.AcquireWithEstimate("u1", 400) {
		t.Fatal("第三次应放行")
	}
	p.mu.RLock()
	full = p.tpmFull(e, time.Now())
	p.mu.RUnlock()
	if !full {
		t.Fatal("预扣累计 1200 >= 1000 时必须判满（突发并发不能全部先通过）")
	}

	// 响应回来：结清一条预扣并按真实值记账（真实 100 < 预估 400 → 额度退回）。
	p.mu.Lock()
	p.noteTPM(e, TokenUsageDelta{HasTotalTokens: true, TotalTokens: 100})
	p.mu.Unlock()
	p.mu.RLock()
	full = p.tpmFull(e, time.Now())
	p.mu.RUnlock()
	if full {
		t.Fatal("真实值校正后（100 + 800 预扣 = 900 < 1000）不该判满")
	}
}

// 上限关闭时预扣零开销、行为与 Acquire 一致。
func TestTPMReserveNoopWhenUnlimited(t *testing.T) {
	p := New("")
	a := &auth.Auth{UID: "u1", AccessToken: "a", ExpiresAt: 9999999999}
	p.Add(a)
	for i := 0; i < 5; i++ {
		if !p.AcquireWithEstimate("u1", 1_000_000) {
			t.Fatal("不限时应恒放行")
		}
	}
	if len(p.tpm) != 0 {
		t.Fatalf("不限时不该建计数器，实际 %d 个", len(p.tpm))
	}
}
