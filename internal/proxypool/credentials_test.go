package proxypool

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/safefile"
)

func writeLegacyPoolFile(t *testing.T, path string, d disk) []byte {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return raw
}

func readMainPoolFile(t *testing.T, path string) (disk, []byte) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var d disk
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return d, raw
}

func wantFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %o, want %o", path, got, want)
	}
}

func viewOf(t *testing.T, snap Snapshot, id string) View {
	t.Helper()
	for _, p := range snap.Proxies {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("proxy %q not in snapshot", id)
	return View{}
}

func TestLegacyProxyPoolMigratesCredentialsWithoutBackupLeak(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "proxy-pool.json")
	legacy := disk{
		Nodes: []node{
			{ID: "node-1", Name: "office", URL: "http://alice:S3CR3T-pw@Proxy.Example.com:8080", Enabled: true},
			{ID: "node-2", Name: "v6", URL: "socks5h://[2001:db8::1]:1080", Enabled: false},
		},
		Bindings: map[string]Binding{"u1": {Mode: "fixed", ProxyID: "node-1"}},
		Realms:   map[string]Binding{"cn": {Mode: "fixed", ProxyID: "node-1"}},
		Settings: DefaultSettings(),
	}
	raw := writeLegacyPoolFile(t, path, legacy)
	// 旧部署的 .bak 也可能带明文 URL，迁移时必须一起脱敏。
	if err := os.WriteFile(safefile.Bak(path), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	m, err := New(path, nil, nil)
	if err != nil {
		t.Fatalf("New on legacy pool: %v", err)
	}
	defer m.Close()

	// 旧格式的凭据、绑定与设置都要在内存里完整恢复（旧配置不能丢）。
	if len(m.data.Nodes) != 2 || m.data.Nodes[0].URL != "http://alice:S3CR3T-pw@proxy.example.com:8080" {
		t.Fatalf("legacy credentials were not restored: %+v", m.data.Nodes)
	}
	snap := m.Snapshot()
	if got := viewOf(t, snap, "node-1"); got.URL != "http://alice@proxy.example.com:8080" || !got.PasswordSet {
		t.Fatalf("legacy view = %+v", got)
	}
	if got := viewOf(t, snap, "node-2"); got.URL != "socks5h://[2001:db8::1]:1080" || got.PasswordSet {
		t.Fatalf("legacy no-auth view = %+v", got)
	}
	if snap.Bindings["u1"].ProxyID != "node-1" || snap.Realms["cn"].ProxyID != "node-1" {
		t.Fatalf("legacy bindings/settings lost: %+v", snap)
	}

	mainDisk, mainRaw := readMainPoolFile(t, path)
	if strings.Contains(string(mainRaw), "S3CR3T-pw") || strings.Contains(string(mainRaw), "alice") {
		t.Fatalf("main state file leaked credentials after migration: %s", mainRaw)
	}
	if len(mainDisk.Nodes) != 2 || mainDisk.Nodes[0].URL != "http://proxy.example.com:8080" ||
		mainDisk.Nodes[1].URL != "socks5h://[2001:db8::1]:1080" {
		t.Fatalf("migrated main nodes = %+v", mainDisk.Nodes)
	}
	if mainDisk.Settings != legacy.Settings || mainDisk.Bindings["u1"] != legacy.Bindings["u1"] || mainDisk.Realms["cn"] != legacy.Realms["cn"] {
		t.Fatalf("migration changed state: %+v", mainDisk)
	}
	if bak, err := os.ReadFile(safefile.Bak(path)); err != nil {
		t.Fatalf("read backup: %v", err)
	} else if strings.Contains(string(bak), "S3CR3T-pw") || strings.Contains(string(bak), "alice") {
		t.Fatalf("backup leaked legacy credentials: %s", bak)
	}
	wantFileMode(t, path, 0o600)
	wantFileMode(t, safefile.Bak(path), 0o600)

	// secret 默认加密，密文里不能直接出现用户名/密码；key 与 secret 都是 0600。
	secretRaw, err := os.ReadFile(proxySecretPath(path))
	if err != nil {
		t.Fatalf("read secret: %v", err)
	}
	if strings.Contains(string(secretRaw), "S3CR3T-pw") || strings.Contains(string(secretRaw), "alice") {
		t.Fatalf("secret file stored plaintext credentials: %s", secretRaw)
	}
	var envelope proxySecretFile
	if err := json.Unmarshal(secretRaw, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Format != proxySecretAESGCM {
		t.Fatalf("secret format = %q, want %q", envelope.Format, proxySecretAESGCM)
	}
	wantFileMode(t, proxySecretPath(path), 0o600)
	wantFileMode(t, proxyKeyPath(path), 0o600)

	creds, ok, err := readProxySecret(path)
	if err != nil || !ok {
		t.Fatalf("read secret: ok=%v err=%v", ok, err)
	}
	if c := creds["node-1"]; c.Username != "alice" || c.Password != "S3CR3T-pw" || !c.PasswordSet {
		t.Fatalf("secret round trip = %+v", c)
	}
	if _, found := creds["node-2"]; found {
		t.Fatalf("node without userinfo got a secret entry: %+v", creds)
	}

	// 重启仍还原完整 URL；随后任意一次保存后主文件/备份依旧没有明文凭据。
	again, err := New(path, nil, nil)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	defer again.Close()
	if again.data.Nodes[0].URL != "http://alice:S3CR3T-pw@proxy.example.com:8080" {
		t.Fatalf("reload lost credentials: %+v", again.data.Nodes)
	}
	if err := again.Update("node-1", Input{Name: "renamed"}); err != nil {
		t.Fatalf("save after migration: %v", err)
	}
	_, afterRaw := readMainPoolFile(t, path)
	if strings.Contains(string(afterRaw), "S3CR3T-pw") || strings.Contains(string(afterRaw), "alice") {
		t.Fatalf("main state leaked credentials after next save: %s", afterRaw)
	}
	if bak, err := os.ReadFile(safefile.Bak(path)); err != nil {
		t.Fatalf("read backup: %v", err)
	} else if strings.Contains(string(bak), "S3CR3T-pw") || strings.Contains(string(bak), "alice") {
		t.Fatalf("backup leaked credentials after next save: %s", bak)
	}
	if again.Snapshot().Proxies[0].Name != "renamed" {
		t.Fatalf("rename not applied: %+v", again.Snapshot().Proxies[0])
	}
}

func TestProxySecretRoundTripAndViewRedaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy-pool.json")
	m := testManager(t, path)
	id1 := addProxy(t, m, "http://bob:TOPSECRET@127.0.0.1:3128")
	id2 := addProxy(t, m, "socks5h://carol@[::1]:1080")
	id3 := addProxy(t, m, "http://dave:@127.0.0.1:8888")

	snap := m.Snapshot()
	encoded, _ := json.Marshal(snap)
	if strings.Contains(string(encoded), "TOPSECRET") {
		t.Fatalf("snapshot leaked password: %s", encoded)
	}
	// View 沿用既有脱敏语义：只去密码、保留用户名，编辑器空密码保存才能保留旧密码。
	if got := viewOf(t, snap, id1); got.URL != "http://bob@127.0.0.1:3128" || !got.PasswordSet {
		t.Fatalf("view id1 = %+v", got)
	}
	if got := viewOf(t, snap, id2); got.URL != "socks5h://carol@[::1]:1080" || got.PasswordSet {
		t.Fatalf("view id2 = %+v", got)
	}
	if got := viewOf(t, snap, id3); got.URL != "http://dave@127.0.0.1:8888" || !got.PasswordSet {
		t.Fatalf("empty-password view id3 = %+v", got)
	}

	mainDisk, mainRaw := readMainPoolFile(t, path)
	for _, leaked := range []string{"TOPSECRET", "bob", "carol", "dave"} {
		if strings.Contains(string(mainRaw), leaked) {
			t.Fatalf("main state file leaked %q: %s", leaked, mainRaw)
		}
	}
	if mainDisk.Nodes[0].URL != "http://127.0.0.1:3128" || mainDisk.Nodes[1].URL != "socks5h://[::1]:1080" ||
		mainDisk.Nodes[2].URL != "http://127.0.0.1:8888" {
		t.Fatalf("redacted main nodes = %+v", mainDisk.Nodes)
	}
	wantFileMode(t, path, 0o600)
	wantFileMode(t, proxySecretPath(path), 0o600)
	wantFileMode(t, proxyKeyPath(path), 0o600)

	creds, ok, err := readProxySecret(path)
	if err != nil || !ok {
		t.Fatalf("read secret: ok=%v err=%v", ok, err)
	}
	if c := creds[id1]; c.Username != "bob" || c.Password != "TOPSECRET" || !c.PasswordSet {
		t.Fatalf("secret id1 = %+v", c)
	}
	if c := creds[id2]; c.Username != "carol" || c.Password != "" || c.PasswordSet {
		t.Fatalf("secret id2 = %+v", c)
	}
	if c := creds[id3]; c.Username != "dave" || c.Password != "" || !c.PasswordSet {
		t.Fatalf("secret id3 = %+v", c)
	}

	// 读回后完整 URL（含 userinfo）必须与导入时归一化结果一致。
	again, err := New(path, nil, nil)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	defer again.Close()
	if again.data.Nodes[0].URL != "http://bob:TOPSECRET@127.0.0.1:3128" ||
		again.data.Nodes[1].URL != "socks5h://carol@[::1]:1080" ||
		again.data.Nodes[2].URL != "http://dave:@127.0.0.1:8888" {
		t.Fatalf("reloaded URLs = %+v", again.data.Nodes)
	}
	if got := viewOf(t, again.Snapshot(), id1); got.URL != "http://bob@127.0.0.1:3128" || !got.PasswordSet {
		t.Fatalf("reloaded view = %+v", got)
	}

	// 只改名字 / 空白密码编辑必须保留原密码。
	if err := again.Update(id1, Input{Name: "renamed", URL: "http://bob@127.0.0.1:3128"}); err != nil {
		t.Fatalf("blank-password edit: %v", err)
	}
	reloaded, err := New(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close()
	if reloaded.data.Nodes[0].URL != "http://bob:TOPSECRET@127.0.0.1:3128" {
		t.Fatalf("blank-password edit lost password: %+v", reloaded.data.Nodes[0])
	}
	// 从 URL 删除用户名（不带密码）会移除认证，secret 条目同步消失。
	if err := reloaded.Update(id2, Input{URL: "socks5h://[::1]:1080"}); err != nil {
		t.Fatal(err)
	}
	creds, _, err = readProxySecret(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, found := creds[id2]; found {
		t.Fatalf("passwordless node kept a secret entry: %+v", creds)
	}
	if got := viewOf(t, reloaded.Snapshot(), id2); got.URL != "socks5h://[::1]:1080" || got.PasswordSet {
		t.Fatalf("auth removal view = %+v", got)
	}
	if _, raw := readMainPoolFile(t, path); strings.Contains(string(raw), "carol") {
		t.Fatalf("main state kept removed username: %s", raw)
	}
}

func TestEncryptedSecretNeedsKeyAndDoesNotDisturbFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy-pool.json")
	m := testManager(t, path)
	addProxy(t, m, "http://bob:TOPSECRET@127.0.0.1:3128")
	m.Close()

	mainBefore, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	secretBefore, err := os.ReadFile(proxySecretPath(path))
	if err != nil {
		t.Fatal(err)
	}
	keyBefore, err := os.ReadFile(proxyKeyPath(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(proxyKeyPath(path)); err != nil {
		t.Fatal(err)
	}
	if _, err := New(path, nil, nil); err == nil || !strings.Contains(err.Error(), "key") {
		t.Fatalf("missing key must fail without guessing: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(mainBefore) {
		t.Fatal("missing key disturbed main state file")
	}
	if got, _ := os.ReadFile(proxySecretPath(path)); string(got) != string(secretBefore) {
		t.Fatal("missing key disturbed encrypted secret file")
	}

	// 错误密钥同样不能静默返回空凭据或覆盖 secret。
	wrongKey, err := json.Marshal(proxyKeyFile{Version: proxyKeyVersion, Key: base64.StdEncoding.EncodeToString(make([]byte, proxyKeySize))})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(proxyKeyPath(path), wrongKey, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(path, nil, nil); err == nil {
		t.Fatal("wrong key must fail to decrypt")
	}
	if got, _ := os.ReadFile(proxySecretPath(path)); string(got) != string(secretBefore) {
		t.Fatal("wrong key disturbed encrypted secret file")
	}
	if got, _ := os.ReadFile(path); string(got) != string(mainBefore) {
		t.Fatal("wrong key disturbed main state file")
	}

	if err := os.WriteFile(proxyKeyPath(path), keyBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := New(path, nil, nil)
	if err != nil {
		t.Fatalf("New with restored key: %v", err)
	}
	defer again.Close()
	if again.data.Nodes[0].URL != "http://bob:TOPSECRET@127.0.0.1:3128" {
		t.Fatalf("restored key did not recover credentials: %+v", again.data.Nodes)
	}
}

func TestPlaintextSecretFallbackWhenKeyUnavailable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy-pool.json")
	m := testManager(t, path)
	// 占住 key 路径（目录），加密密钥读写必然失败 -> 应回退 0600 明文 secret 而不是失败或丢凭据。
	if err := os.MkdirAll(proxyKeyPath(path), 0o700); err != nil {
		t.Fatal(err)
	}
	id := addProxy(t, m, "http://bob:TOPSECRET@127.0.0.1:3128")

	_, mainRaw := readMainPoolFile(t, path)
	if strings.Contains(string(mainRaw), "TOPSECRET") || strings.Contains(string(mainRaw), "bob") {
		t.Fatalf("main state file leaked credentials in plaintext fallback: %s", mainRaw)
	}
	secretRaw, err := os.ReadFile(proxySecretPath(path))
	if err != nil {
		t.Fatalf("plaintext fallback secret missing: %v", err)
	}
	var f proxySecretFile
	if err := json.Unmarshal(secretRaw, &f); err != nil {
		t.Fatal(err)
	}
	if f.Format != proxySecretPlain || f.Credentials[id].Password != "TOPSECRET" || f.Credentials[id].Username != "bob" {
		t.Fatalf("fallback secret = %q %+v", f.Format, f.Credentials)
	}
	wantFileMode(t, proxySecretPath(path), 0o600)
	wantFileMode(t, path, 0o600)

	again, err := New(path, nil, nil)
	if err != nil {
		t.Fatalf("reload plaintext secret with key path blocked: %v", err)
	}
	defer again.Close()
	if again.data.Nodes[0].URL != "http://bob:TOPSECRET@127.0.0.1:3128" {
		t.Fatalf("plaintext fallback lost credentials: %+v", again.data.Nodes)
	}
	if got := viewOf(t, again.Snapshot(), id); got.URL != "http://bob@127.0.0.1:3128" || !got.PasswordSet {
		t.Fatalf("plaintext fallback view = %+v", got)
	}
}

func TestMainWriteFailureRollsBackSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy-pool.json")
	m := testManager(t, path)
	id := addProxy(t, m, "http://bob:TOPSECRET@127.0.0.1:3128")
	before, err := os.ReadFile(proxySecretPath(path))
	if err != nil {
		t.Fatal(err)
	}
	// 把主文件路径换成目录，secret 仍可写、主文件替换必然失败。
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := m.Update(id, Input{Name: "should not persist"}); err == nil {
		t.Fatal("expected main state write failure")
	}
	after, err := os.ReadFile(proxySecretPath(path))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("secret file was not rolled back after main state write failure")
	}
	if got := m.Snapshot().Proxies[0].Name; got == "should not persist" {
		t.Fatal("failed save published runtime state")
	}
	if again, err := New(path, nil, nil); err == nil {
		again.Close()
		t.Fatal("main state path is a directory; New should fail")
	}
}

func TestEncryptedSecretScrubsPlaintextBackupAfterFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy-pool.json")
	m := testManager(t, path)
	if err := os.MkdirAll(proxyKeyPath(path), 0o700); err != nil {
		t.Fatal(err)
	}
	id := addProxy(t, m, "http://bob:TOPSECRET@127.0.0.1:3128")
	plain, err := os.ReadFile(proxySecretPath(path))
	if err != nil || proxySecretIsPlain(plain) != true {
		t.Fatalf("expected plaintext fallback first: %v", err)
	}

	// 解除 key 路径占用后再保存：本轮应恢复加密，且 WriteKeep 轮换出的明文 .bak 要被覆盖。
	if err := os.Remove(proxyKeyPath(path)); err != nil {
		t.Fatal(err)
	}
	if err := m.Update(id, Input{Name: "encrypted again"}); err != nil {
		t.Fatal(err)
	}
	secretRaw, err := os.ReadFile(proxySecretPath(path))
	if err != nil {
		t.Fatal(err)
	}
	bak, err := os.ReadFile(safefile.Bak(proxySecretPath(path)))
	if err != nil {
		t.Fatalf("expected secret backup: %v", err)
	}
	for name, raw := range map[string][]byte{"secret": secretRaw, "secret backup": bak} {
		var f proxySecretFile
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatal(err)
		}
		if f.Format != proxySecretAESGCM {
			t.Fatalf("%s format = %q, want encrypted", name, f.Format)
		}
		if strings.Contains(string(raw), "TOPSECRET") || strings.Contains(string(raw), "bob") {
			t.Fatalf("%s leaked plaintext credentials: %s", name, raw)
		}
	}
}

func TestLegacyMigrationFailureKeepsLegacyAndRetriesOnCommit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "proxy-pool.json")
	legacy := disk{
		Nodes:    []node{{ID: "n1", Name: "old", URL: "http://bob:TOPSECRET@127.0.0.1:3128", Enabled: true}},
		Bindings: map[string]Binding{},
		Settings: DefaultSettings(),
	}
	raw := writeLegacyPoolFile(t, path, legacy)
	// 让目录只读，启动时的迁移写会失败；但旧配置必须仍可使用、旧主文件保持原样。
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if probe, err := os.CreateTemp(dir, ".probe"); err == nil {
		_ = probe.Close()
		_ = os.Remove(probe.Name())
		_ = os.Chmod(dir, 0o700)
		t.Skip("directory permissions do not block writes (running as root?)")
	}
	m, err := New(path, nil, nil)
	if err != nil {
		t.Fatalf("migration failure must not prevent startup: %v", err)
	}
	defer m.Close()
	if m.data.Nodes[0].URL != "http://bob:TOPSECRET@127.0.0.1:3128" {
		t.Fatalf("legacy credentials lost after failed migration: %+v", m.data.Nodes)
	}
	if got, _ := os.ReadFile(path); string(got) != string(raw) {
		t.Fatalf("failed migration must leave legacy main file untouched: %s", got)
	}
	if _, err := os.Stat(proxySecretPath(path)); !os.IsNotExist(err) {
		t.Fatalf("failed migration should not leave a partial secret file: %v", err)
	}

	// 故障解除后，下一次保存按新格式落盘（不能再因 mainLegacy 把明文轮换进 .bak）。
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := m.Update("n1", Input{Name: "new"}); err != nil {
		t.Fatalf("save after migration failure: %v", err)
	}
	mainDisk, mainRaw := readMainPoolFile(t, path)
	if strings.Contains(string(mainRaw), "TOPSECRET") || strings.Contains(string(mainRaw), "bob") {
		t.Fatalf("main state leaked credentials after retry: %s", mainRaw)
	}
	if mainDisk.Nodes[0].URL != "http://127.0.0.1:3128" || mainDisk.Nodes[0].Name != "new" {
		t.Fatalf("retry migration main node = %+v", mainDisk.Nodes[0])
	}
	if bak, err := os.ReadFile(safefile.Bak(path)); err != nil {
		t.Fatalf("read backup: %v", err)
	} else if strings.Contains(string(bak), "TOPSECRET") {
		t.Fatalf("retry migration leaked credentials into backup: %s", bak)
	}
	again, err := New(path, nil, nil)
	if err != nil {
		t.Fatalf("reload after retry: %v", err)
	}
	defer again.Close()
	if again.data.Nodes[0].URL != "http://bob:TOPSECRET@127.0.0.1:3128" {
		t.Fatalf("reload lost credentials after retry: %+v", again.data.Nodes)
	}
}

func TestStartupScrubsLegacyMainBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy-pool.json")
	m := testManager(t, path)
	addProxy(t, m, "http://bob:TOPSECRET@127.0.0.1:3128")
	m.Close()

	legacy := disk{
		Nodes:    []node{{ID: "n-old", Name: "stale", URL: "http://olduser:OLDPASS@old.example.com:8080", Enabled: true}},
		Bindings: map[string]Binding{},
		Settings: DefaultSettings(),
	}
	writeLegacyPoolFile(t, safefile.Bak(path), legacy)
	again, err := New(path, nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer again.Close()
	bak, err := os.ReadFile(safefile.Bak(path))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(bak), "OLDPASS") || strings.Contains(string(bak), "olduser") {
		t.Fatalf("legacy backup still holds plaintext credentials: %s", bak)
	}
	var d disk
	if err := json.Unmarshal(bak, &d); err != nil || len(d.Nodes) != 1 || d.Nodes[0].URL != "http://old.example.com:8080" {
		t.Fatalf("scrubbed backup = %s (%v)", bak, err)
	}
}
