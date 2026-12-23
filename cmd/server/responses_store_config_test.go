package main

import "testing"

// server.responses_store_max_bytes：0 = 默认 16MiB；越界直接报错（不静默钳）。
func TestResponsesStoreMaxBytesConfig(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.ResponsesStoreMaxBytes != 16<<20 {
		t.Fatalf("缺省应为 16MiB，实际 %d", cfg.Server.ResponsesStoreMaxBytes)
	}
	cfg, err = ParseConfig([]byte(`{"server":{"responses_store_max_bytes":67108864}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.ResponsesStoreMaxBytes != 64<<20 {
		t.Fatalf("显式 64MiB 应生效，实际 %d", cfg.Server.ResponsesStoreMaxBytes)
	}
	for _, bad := range []string{`{"server":{"responses_store_max_bytes":1048575}}`, `{"server":{"responses_store_max_bytes":134217729}}`} {
		if _, err := ParseConfig([]byte(bad)); err == nil {
			t.Fatalf("越界值应报错: %s", bad)
		}
	}
}
