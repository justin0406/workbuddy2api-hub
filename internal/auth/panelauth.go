// Package auth 内新增本文件：面板口令的 PBKDF2 哈希与校验。
//
// 与 API key 的关系（借鉴 niyouqianma/workbuddy2api-hub 的 settings.set_panel_password，
// 修正其无盐 SHA-256 的不足）：
//   - API key 是机器凭据，明文存 config.json（客户端要原样带着发请求）；
//   - 面板口令是人机凭据，**只存哈希**：泄漏 config.json 也拿不到口令原文，
//     在别的机器上重放不出登录。
//
// 信封格式（Django 风格，便于将来换算法/参数时平移）：
//
//	pbkdf2_sha256$<rounds>$<salt_hex>$<hash_hex>
//
// 哈希用 Go 1.24+ 标准库 crypto/pbkdf2，不新增依赖。校验用常量时间比较，
// 与 httpauth.VerifyBearer 同一口径。
package auth

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

// DefaultPanelRounds 默认迭代次数。取 OWASP 2023（PBKDF2-SHA256 ≥ 600k）与
// 路由器/低功耗设备的算力之间折中——OpenWrt 上 600k 单次校验要数秒，登录会卡；
// 210k 在桌面/服务器上 <100ms、MIPS 路由器 ~1s。更高算力可在 config 里调。
const DefaultPanelRounds = 210_000

// 迭代次数的硬边界：低于下限防呆配置（等于没哈希），高于上限防止
// 面板一次登录把小设备打满。
const (
	panelRoundsFloor = 50_000
	panelRoundsCeil  = 2_000_000
)

// PanelPasswordMinLen 口令最小长度：太短的口令连 PBKDF2 也救不回来。
const PanelPasswordMinLen = 8

// HashPanelPassword 生成口令哈希信封。rounds <= 0 时用 DefaultPanelRounds。
func HashPanelPassword(password string, rounds int) (string, error) {
	if len(password) < PanelPasswordMinLen {
		return "", fmt.Errorf("panel password too short: need >= %d chars", PanelPasswordMinLen)
	}
	rounds = clampRounds(rounds)
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("gen salt: %w", err)
	}
	digest, err := pbkdf2.Key(sha256.New, password, salt, rounds, 32)
	if err != nil {
		return "", fmt.Errorf("pbkdf2: %w", err)
	}
	return fmt.Sprintf("pbkdf2_sha256$%d$%s$%s",
		rounds, hex.EncodeToString(salt), hex.EncodeToString(digest)), nil
}

// VerifyPanelPassword 校验口令与信封是否匹配。任何解析失败/格式不对都返回 false
// （信封由我们的 HashPanelPassword 生成，解析失败 = 配置被改坏，一律拒绝）。
func VerifyPanelPassword(password, encoded string) bool {
	rounds, salt, want, ok := parseEnvelope(encoded)
	if !ok {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, rounds, len(want))
	if err != nil || len(got) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// PanelPasswordConfigured 信封是否可校验（空串/坏格式都算未配置，回落 API key）。
func PanelPasswordConfigured(encoded string) bool {
	_, _, _, ok := parseEnvelope(encoded)
	return ok
}

func parseEnvelope(encoded string) (rounds int, salt, digest []byte, ok bool) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2_sha256" {
		return 0, nil, nil, false
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil || n < panelRoundsFloor || n > panelRoundsCeil {
		return 0, nil, nil, false
	}
	salt, err1 := hex.DecodeString(parts[2])
	digest, err2 := hex.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(salt) < 8 || len(digest) < 16 {
		return 0, nil, nil, false
	}
	return n, salt, digest, true
}

func clampRounds(rounds int) int {
	if rounds <= 0 {
		return DefaultPanelRounds
	}
	if rounds < panelRoundsFloor {
		return panelRoundsFloor
	}
	if rounds > panelRoundsCeil {
		return panelRoundsCeil
	}
	return rounds
}
