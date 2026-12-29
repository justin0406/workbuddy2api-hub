package upstream

import (
	"encoding/base64"
	"encoding/binary"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

func makeV3Token(ms int64, pad int) string {
	raw := make([]byte, 9+pad)
	raw[0] = 0x00
	binary.BigEndian.PutUint64(raw[1:9], uint64(ms))
	return "v3:" + base64.StdEncoding.EncodeToString(raw) + "#0#" + base64.StdEncoding.EncodeToString([]byte("sig"))
}

func TestParseDeviceTokenHeaderAndMaxAge(t *testing.T) {
	now := time.Now()
	issued := now.Add(-10 * time.Minute).UnixMilli()
	tok := makeV3Token(issued, 8)
	got, downgraded := parseDeviceTokenHeader(tok)
	if downgraded || got.UnixMilli() != issued {
		t.Fatalf("parse header = %v downgraded=%v, want issued %d", got, downgraded, issued)
	}
	if _, downgraded := parseDeviceTokenHeader("v3:" + base64.StdEncoding.EncodeToString(make([]byte, 273))); downgraded {
		t.Fatal("online-state token should not be marked downgraded")
	}
	rawOffline := make([]byte, 273)
	rawOffline[0] = 0x01
	if _, d := parseDeviceTokenHeader("v3:" + base64.StdEncoding.EncodeToString(rawOffline)); !d {
		t.Fatal("0x01 raw>=273 bytes should report downgraded")
	}

	c := &Client{}
	c.SetDeviceTokenConfig("", "", false)
	c.SetDeviceTokenMaxAge(5 * time.Minute)
	if _, err := c.SetPushedDeviceToken("u1", tok, 0); err != nil {
		t.Fatalf("push: %v", err)
	}
	a := &auth.Auth{UID: "u1"}
	if got := c.resolveDeviceToken(a); got != "" {
		t.Fatalf("stale v3 token must be suppressed by device_token_max_age, got len=%d", len(got))
	}
	// 关闭阈值（0）时同一枚令牌照常返回。
	c.SetDeviceTokenMaxAge(0)
	fresh := makeV3Token(time.Now().UnixMilli(), 8)
	if _, err := c.SetPushedDeviceToken("u1", fresh, 0); err != nil {
		t.Fatalf("push fresh: %v", err)
	}
	if got := c.resolveDeviceToken(a); got != fresh {
		t.Fatalf("fresh token should resolve, got len=%d", len(got))
	}
	// 推送时间回退判据：v3 无法解析时用 updatedAt。
	c.SetDeviceTokenMaxAge(time.Millisecond)
	time.Sleep(10 * time.Millisecond)
	if got := c.resolveDeviceToken(a); got != "" {
		t.Fatalf("stale push by updatedAt should be suppressed, got len=%d", len(got))
	}
}

func TestReadTokenFileJSONForm(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "device-token.txt")
	if err := os.WriteFile(p, []byte(`{"token":"v3:abc"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readTrimmedFile(p, 1024)
	if err != nil || got != "v3:abc" {
		t.Fatalf("readTrimmedFile JSON form = %q, %v; want v3:abc", got, err)
	}
	// 纯文本与非法内容保持原语义。
	if err := os.WriteFile(p, []byte("v3:plain\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readTrimmedFile(p, 1024); err != nil || got != "v3:plain" {
		t.Fatalf("plain form = %q, %v", got, err)
	}
	if err := os.WriteFile(p, []byte(`{"token":""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readTrimmedFile(p, 1024); err == nil {
		t.Fatal("empty JSON token must fail validation")
	}
}

func TestInjectDeviceTokenSkipsEnterprise(t *testing.T) {
	c := &Client{}
	c.SetDeviceTokenConfig("v3:static", "", false)
	req := httptest.NewRequest("GET", "http://x/", nil)
	c.injectDeviceToken(req, &auth.Auth{UID: "e1", EnterpriseID: "ent"})
	if strings.TrimSpace(req.Header.Get("X-Device-Token")) != "" {
		t.Fatal("enterprise account must not send X-Device-Token")
	}
	req2 := httptest.NewRequest("GET", "http://x/", nil)
	c.injectDeviceToken(req2, &auth.Auth{UID: "p1"})
	if req2.Header.Get("X-Device-Token") != "v3:static" {
		t.Fatal("personal account should still send X-Device-Token")
	}
}
