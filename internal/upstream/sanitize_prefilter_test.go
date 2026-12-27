package upstream

import (
	"strings"
	"testing"
)

// refHasFingerprint 是 WB-16 之前的逐特征 Contains 实现，作为等价性基准。
func refHasFingerprint(text string) bool {
	for _, f := range sanitizeFeatures {
		if strings.Contains(text, f) {
			return true
		}
	}
	if sanitizeBareHdrProbe == "" {
		return sanitizeBareHdrRe.MatchString(text)
	}
	return containsFoldASCII(text, sanitizeBareHdrProbe)
}

func TestHasFingerprintSinglePassEquivalence(t *testing.T) {
	texts := []string{
		"",
		"hello world",
		"普通中文文本，没有任何特征",
		"x-anthropic-billing-header: cc_version=1;",
		"X-Anthropic-Billing-Header",
		"x-ANTHROPIC-billing-HEADER",
		"x-anthropic-billing-hdr",
		"cc_entrypoint=foo",
		"CC_ENTRYPOINT=foo",
		"You are Claude Code, Anthropic's official CLI for Claude",
		"you are claude code",
		"You are an interactive agent in TraeCode",
		"Main branch (you will usually use this for PRs)",
		"You are a coding agent running in the Codex CLI",
		"github.com/anthropics/claude-code/issues",
		"error 11128 happened",
		"1112",
		"Tokens prefixed with @ are paths",
		"tokens prefixed with @",
		"x" + strings.Repeat("a", 100) + "X-Anthropic-Billing-Header",
		strings.Repeat("abc", 1000) + "11128",
		"aXbxcxd",
		"X-anthropic-billing-header",
		"ｘ-anthropic-billing-header", // 全角不是 ASCII x
		"cc_foo=bar",
		"cc_entrypoint",
	}
	for _, s := range texts {
		if got, want := hasFingerprint(s), refHasFingerprint(s); got != want {
			t.Errorf("hasFingerprint(%q) = %v want %v", s, got, want)
		}
	}
}

func BenchmarkHasFingerprintClean300K(b *testing.B) {
	text := strings.Repeat("普通代理历史消息内容 agent history chunk 0123456789 abcdefghij ", 4500)
	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if hasFingerprint(text) {
			b.Fatal("unexpected hit")
		}
	}
}

func BenchmarkHasFingerprintRefClean300K(b *testing.B) {
	text := strings.Repeat("普通代理历史消息内容 agent history chunk 0123456789 abcdefghij ", 4500)
	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if refHasFingerprint(text) {
			b.Fatal("unexpected hit")
		}
	}
}
