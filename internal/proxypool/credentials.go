package proxypool

// 代理凭据外置存储。
//
// 主状态文件 proxy-pool.json 只保存节点身份（ID / 名称 / 是否启用）、绑定与测活设置，
// 节点 URL 一律写成 scheme://host:port，不含任何 userinfo。用户名和密码单独存在同目录的
// proxy-pool.secret.json（0600）：默认是 AES-256-GCM 密文，密钥在 proxy-pool.key（0600），
// 第一次需要保存凭据时自动生成。加密或密钥读写失败会回退为 0600 明文 secret 文件，
// 不会因为加密层不可用而阻塞保存或丢掉凭据。
//
// 威胁模型：这防的是主状态文件进入备份、日志、工单附件、旁挂拷贝时泄露凭据；
// 它防不住同 uid 的恶意进程或 root——密钥与密文同目录，对方可以直接读密钥文件或
// 进程内存里的完整 URL。密钥自动生成、与 secret 同目录只为不增加部署配置项。
//
// 向后兼容：旧版 proxy-pool.json 的节点 URL 带 userinfo。启动时若 secret 不存在（或
// 主文件里仍残留旧格式 URL），会先从 URL 读回凭据，校验通过后再写回新格式；写回失败
// 只打 WARN 不阻止启动，内存里仍是完整 URL。

import (
	"crypto/aes"
	"crypto/cipher"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/url"
	"os"
	"strings"

	"github.com/justin0406/workbuddy2api-hub/internal/safefile"
)

const (
	proxySecretVersion = 1
	proxySecretPlain   = "plain"
	proxySecretAESGCM  = "aes-256-gcm"
	proxyKeyVersion    = 1
	proxyKeySize       = 32
)

// proxySecretAAD 绑定密文的用途与格式版本：把别的文件（或别的版本）的密文搬过来解不开。
var proxySecretAAD = []byte("workbuddy2api-hub/proxypool-secret/v1")

// proxySecretRecord 是一个节点 URL 的 userinfo，按节点 ID 存储。
// PasswordSet 区分「没有密码」（url.User）与「密码是空串」（url.UserPassword(u, "")）：
// 两种形态在 url.URL 里并不等价，读回后要原样复原。
type proxySecretRecord struct {
	Username    string `json:"username"`
	Password    string `json:"password,omitempty"`
	PasswordSet bool   `json:"password_set,omitempty"`
}

type proxySecretFile struct {
	Version     int                          `json:"version"`
	Format      string                       `json:"format"`
	Credentials map[string]proxySecretRecord `json:"credentials,omitempty"`
	Nonce       string                       `json:"nonce,omitempty"`
	Ciphertext  string                       `json:"ciphertext,omitempty"`
}

type proxySecretPayload struct {
	Version     int                          `json:"version"`
	Credentials map[string]proxySecretRecord `json:"credentials"`
}

type proxyKeyFile struct {
	Version int    `json:"version"`
	Key     string `json:"key"`
}

// proxySecretPath 返回与主状态文件同目录的 secret 文件路径：
// proxy-pool.json -> proxy-pool.secret.json。proxy-pool.key 同理只去掉 .json 后缀。
func proxySecretPath(main string) string {
	return strings.TrimSuffix(main, ".json") + ".secret.json"
}

func proxyKeyPath(main string) string {
	return strings.TrimSuffix(main, ".json") + ".key"
}

// credentialOfURL 从已解析的代理 URL 里取出 userinfo；没有 userinfo 返回 false。
func credentialOfURL(u *url.URL) (proxySecretRecord, bool) {
	if u == nil || u.User == nil {
		return proxySecretRecord{}, false
	}
	password, set := u.User.Password()
	return proxySecretRecord{Username: u.User.Username(), Password: password, PasswordSet: set}, true
}

// credentialsOfDisk 把磁盘态（内存中仍是完整 URL）的节点凭据按 ID 收成一份快照。
func credentialsOfDisk(d disk) map[string]proxySecretRecord {
	creds := make(map[string]proxySecretRecord, len(d.Nodes))
	for _, n := range d.Nodes {
		u, err := parseURL(n.URL)
		if err != nil {
			continue
		}
		if c, ok := credentialOfURL(u); ok {
			creds[n.ID] = c
		}
	}
	return creds
}

// redactDisk 生成写入主状态文件的副本：节点 URL 去掉全部 userinfo（用户名和密码都不留）。
// 凭据是否齐全由 secret 文件单独负责。
func redactDisk(d disk) (disk, error) {
	out := d
	out.Nodes = make([]node, len(d.Nodes))
	for i, n := range d.Nodes {
		u, err := parseURL(n.URL)
		if err != nil {
			return disk{}, err
		}
		u.User = nil
		n.URL = u.String()
		out.Nodes[i] = n
	}
	return out, nil
}

func validateProxyCredentials(creds map[string]proxySecretRecord) error {
	for id, c := range creds {
		if id == "" || c.Username == "" {
			return errors.New("invalid proxy credential entry in secret file")
		}
	}
	return nil
}

func applyProxyCredential(u *url.URL, c proxySecretRecord) error {
	if c.Username == "" {
		return errors.New("invalid proxy credential entry in secret file")
	}
	if c.PasswordSet {
		u.User = url.UserPassword(c.Username, c.Password)
	} else {
		u.User = url.User(c.Username)
	}
	return nil
}

func sealProxyCredentials(key []byte, creds map[string]proxySecretRecord) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(proxySecretPayload{Version: proxySecretVersion, Credentials: creds})
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := cryptorand.Read(nonce); err != nil {
		return nil, err
	}
	out := proxySecretFile{
		Version:    proxySecretVersion,
		Format:     proxySecretAESGCM,
		Nonce:      base64.StdEncoding.EncodeToString(nonce),
		Ciphertext: base64.StdEncoding.EncodeToString(gcm.Seal(nil, nonce, payload, proxySecretAAD)),
	}
	return json.MarshalIndent(out, "", "  ")
}

func openProxyCredentials(key []byte, f proxySecretFile) (map[string]proxySecretRecord, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("invalid proxy key")
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errors.New("invalid proxy key")
	}
	nonce, err := base64.StdEncoding.DecodeString(f.Nonce)
	if err != nil || len(nonce) != gcm.NonceSize() {
		return nil, errors.New("invalid proxy credential nonce")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(f.Ciphertext)
	if err != nil {
		return nil, errors.New("invalid proxy credential ciphertext")
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, proxySecretAAD)
	if err != nil {
		return nil, errors.New("proxy credentials cannot be decrypted (key mismatch or damaged secret file)")
	}
	var payload proxySecretPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return nil, errors.New("invalid decrypted proxy credentials")
	}
	if payload.Version != proxySecretVersion {
		return nil, fmt.Errorf("unsupported proxy credential version %d", payload.Version)
	}
	if payload.Credentials == nil {
		payload.Credentials = map[string]proxySecretRecord{}
	}
	if err := validateProxyCredentials(payload.Credentials); err != nil {
		return nil, err
	}
	return payload.Credentials, nil
}

func readProxyKey(path string) ([]byte, error) {
	raw, err := safefile.Read(path, nil)
	if err != nil {
		return nil, err
	}
	var f proxyKeyFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parse proxy key: %w", err)
	}
	if f.Version != proxyKeyVersion {
		return nil, fmt.Errorf("unsupported proxy key version %d", f.Version)
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(f.Key))
	if err != nil || len(key) != proxyKeySize {
		return nil, errors.New("invalid proxy key")
	}
	return key, nil
}

func readOrCreateProxyKey(path string) ([]byte, error) {
	key, err := readProxyKey(path)
	if err == nil {
		return key, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	key = make([]byte, proxyKeySize)
	if _, err := cryptorand.Read(key); err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(proxyKeyFile{Version: proxyKeyVersion, Key: base64.StdEncoding.EncodeToString(key)}, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := safefile.Write(path, raw, 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

// readProxySecret 读取并解开 secret 文件。exists=false 表示文件不存在（旧部署，走主文件
// 里 URL 的兼容路径）。密文、密钥缺失或损坏都会返回错误而不是当作空凭据，避免下一次
// 写入把还能恢复的数据覆盖成空。
func readProxySecret(main string) (map[string]proxySecretRecord, bool, error) {
	path := proxySecretPath(main)
	raw, err := safefile.Read(path, nil)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read proxy credentials %s: %w", path, err)
	}
	var f proxySecretFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, true, fmt.Errorf("parse proxy credentials %s: %w", path, err)
	}
	if f.Version != proxySecretVersion {
		return nil, true, fmt.Errorf("unsupported proxy credential version %d in %s", f.Version, path)
	}
	switch f.Format {
	case proxySecretPlain:
		if f.Credentials == nil {
			f.Credentials = map[string]proxySecretRecord{}
		}
		if err := validateProxyCredentials(f.Credentials); err != nil {
			return nil, true, err
		}
		return f.Credentials, true, nil
	case proxySecretAESGCM:
		keyPath := proxyKeyPath(main)
		key, err := readProxyKey(keyPath)
		if err != nil {
			return nil, true, fmt.Errorf("proxy credentials %s are encrypted but key %s is unavailable: %w", path, keyPath, err)
		}
		creds, err := openProxyCredentials(key, f)
		if err != nil {
			return nil, true, fmt.Errorf("open proxy credentials %s: %w", path, err)
		}
		return creds, true, nil
	default:
		return nil, true, fmt.Errorf("unsupported proxy credential format %q in %s", f.Format, path)
	}
}

// encodeProxySecret 生成 secret 文件的字节。有凭据时先尝试加密；密钥读取/生成或加密
// 任一环失败都回退为 0600 明文 secret（只打 WARN），不丢凭据也不阻塞主状态保存。
func (m *Manager) encodeProxySecret(creds map[string]proxySecretRecord) ([]byte, error) {
	if len(creds) > 0 {
		key, err := readOrCreateProxyKey(proxyKeyPath(m.path))
		if err == nil {
			raw, sealErr := sealProxyCredentials(key, creds)
			if sealErr == nil {
				return raw, nil
			}
			err = sealErr
		}
		log.Printf("WARN: [proxypool] 代理凭据加密不可用（%v）；回退为 0600 明文 secret 文件 %s（同 uid 进程仍可读）", err, proxySecretPath(m.path))
	}
	f := proxySecretFile{Version: proxySecretVersion, Format: proxySecretPlain, Credentials: creds}
	if f.Credentials == nil {
		f.Credentials = map[string]proxySecretRecord{}
	}
	return json.MarshalIndent(f, "", "  ")
}

// proxySecretIsPlain 判断一份 secret 文件的原始字节是否为明文格式（解析失败返回 false）。
func proxySecretIsPlain(raw []byte) bool {
	var f struct {
		Format string `json:"format"`
	}
	return json.Unmarshal(raw, &f) == nil && f.Format == proxySecretPlain
}

// scrubPlaintextSecretBackup 在 secret 已是密文时，清掉 .bak 里可能残留的明文版本
// （例如「加密不可用 -> 明文回退」恢复后的第一次加密，或迁移前留下的旧备份）。
// 只是把备份换成当前密文，不改变主 secret 文件。
func (m *Manager) scrubPlaintextSecretBackup(secretRaw []byte) {
	if proxySecretIsPlain(secretRaw) {
		return
	}
	bak := safefile.Bak(proxySecretPath(m.path))
	raw, err := os.ReadFile(bak)
	if err != nil || !proxySecretIsPlain(raw) {
		return
	}
	if err := safefile.Write(bak, secretRaw, 0o600); err != nil {
		log.Printf("WARN: [proxypool] 覆盖旧明文凭据备份失败: %v", err)
	}
}

// scrubLegacyBackup 清理新格式部署里可能残留的旧版 .bak（URL 可能仍带明文 userinfo）。
// 主文件已验证可用，.bak 只是损坏回退副本；失败只影响回退副本，不影响启动。
func (m *Manager) scrubLegacyBackup() {
	bak := safefile.Bak(m.path)
	raw, err := os.ReadFile(bak)
	if err != nil {
		return
	}
	var d disk
	if err := json.Unmarshal(raw, &d); err != nil {
		return
	}
	legacy := false
	for _, n := range d.Nodes {
		if u, err := url.Parse(strings.TrimSpace(n.URL)); err == nil && u != nil && u.User != nil {
			legacy = true
			break
		}
	}
	if !legacy {
		return
	}
	redacted, err := redactDisk(d)
	if err != nil {
		return
	}
	out, err := json.MarshalIndent(redacted, "", "  ")
	if err != nil {
		return
	}
	if err := safefile.Write(bak, out, 0o600); err != nil {
		log.Printf("WARN: [proxypool] 清理旧备份 %s 中的明文代理凭据失败: %v", bak, err)
		return
	}
	log.Printf("[proxypool] 已清理旧备份 %s 中的明文代理凭据（凭据现在只来自 secret 文件）", bak)
}
