// Package httpauth 网关与面板共用的 Bearer 鉴权原语。
//
// 单独成包的原因：server（/v1/*、/status）与 panel（/panel/api/*）两处鉴权
// 必须完全同口径——此前各自复制了一份"字符串直接比较"的实现，既容易漂移，
// 又都带计时侧信道。统一到这里后，口径只有一份，且天然常量时间比较。
package httpauth

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
)

// bearerPrefix 认证方案前缀（大小写敏感，与 HTTP 规范及既有实现一致）。
const bearerPrefix = "Bearer "

// SampleAPIKey 样例配置里的占位符密钥：全网皆知，等同于没有密钥。
const SampleAPIKey = "test_key"

// InsecureEnv 逃生开关：设为 "1" 时退回「弱凭据也放行」的旧行为（启动日志会打醒目 WARN）。
const InsecureEnv = "WB2A_ALLOW_INSECURE"

// forwardedHeaders 代理转发头：出现任一即说明请求经过了反向代理，
// 「来源是 127.0.0.1」不再等于「本机直连」，暴露面按公网算。
var forwardedHeaders = [...]string{"X-Forwarded-For", "X-Real-IP", "Forwarded", "CF-Connecting-IP"}

// AllowInsecure 逃生开关是否打开（WB2A_ALLOW_INSECURE=1）。
func AllowInsecure() bool { return os.Getenv(InsecureEnv) == "1" }

// WeakKey 报告 key 是否属于「不算凭据」：空串（未启用鉴权）或样例占位符 test_key。
func WeakKey(key string) bool { return key == "" || key == SampleAPIKey }

// RequestForwarded 报告请求是否携带任一代理转发头（经过反代）。
func RequestForwarded(r *http.Request) bool {
	for _, h := range forwardedHeaders {
		if r.Header.Get(h) != "" {
			return true
		}
	}
	return false
}

// RemoteLoopback 报告 TCP 对端是否回环地址（只看 RemoteAddr，不信任任何转发头）。
// 缺少 RemoteAddr 或解析失败时按非回环处理（保守）：此前只看转发头的盲区是
// 「回环监听 + 端口转发（socat 等）」——流量并非来自本机，却没有任何转发头。
func RemoteLoopback(r *http.Request) bool {
	if r == nil {
		return false
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// RequestExposed 报告请求是否来自「不可信本机」：经过反代（带任一转发头），
// 或 TCP 对端不是回环（直连 / 端口转发等把外部流量送进来）。
func RequestExposed(r *http.Request) bool {
	return RequestForwarded(r) || !RemoteLoopback(r)
}

// peerLoopbackRequired 由真实监听入口（cmd/server/main.go）开启：把「非回环的
// TCP 对端」也视为暴露面。默认关闭是为了库调用方与单测——httptest.NewRequest
// 的 RemoteAddr 默认是 192.0.2.1:1234（不是真实对端），不能据此把本地单测全判 401。
var peerLoopbackRequired atomic.Bool

// RequirePeerLoopback 开启/关闭「非回环对端也按暴露面处理」的强化判定。
// 真实服务启动时 main 会调用 RequirePeerLoopback(true)。
func RequirePeerLoopback(on bool) { peerLoopbackRequired.Store(on) }

// VerifyBearer 校验请求头是否携带正确的 Bearer 密钥。
//
// key 为空表示"未启用鉴权"，恒返回 true（调用方据此放行）；但**只在没有暴露面时**：
// 请求带任一代理转发头（反代后面）时，弱凭据（空 / 样例 test_key）一律拒绝——
// fail-closed。真实监听入口还会开启 RequirePeerLoopback：端口转发（socat 等）让
// 非回环对端进来但不带转发头时同样拒绝。纯本机回环直连保持历史宽松行为，
// 逃生开关 WB2A_ALLOW_INSECURE=1 可整体退回旧行为。
// 比较用 SHA-256 摘要 + subtle.ConstantTimeCompare：
//   - 常量时间，不因前缀匹配长度而泄露信息；
//   - 先摘要再比较，长度差异被吸收进摘要（不会因长度不同提前返回）；
//   - 摘要本身不可逆，即便有侧信道也拿不到密钥原文。
func VerifyBearer(r *http.Request, key string) bool {
	if WeakKey(key) && !AllowInsecure() &&
		(RequestForwarded(r) || (peerLoopbackRequired.Load() && !RemoteLoopback(r))) {
		// 有暴露面的弱凭据：与「缺头」同口径拒绝（仍走一次摘要比较保持耗时形状）。
		subtle.ConstantTimeCompare(digest(""), digest(key))
		return false
	}
	if key == "" {
		return true
	}
	tok, ok := BearerToken(r)
	if !ok {
		// 缺头/方案不对：仍走一次摘要比较，保持耗时形状一致。
		subtle.ConstantTimeCompare(digest(""), digest(key))
		return false
	}
	return subtle.ConstantTimeCompare(digest(tok), digest(key)) == 1
}

// BearerToken 提取 Authorization 头里的 Bearer token 原文。
// ok=false 表示缺头或方案不是 Bearer（含前缀匹配失败）。校验语义仍由
// VerifyBearer 提供；本函数供「凭证不是对称密钥」的调用方使用（如面板口令
// 的 PBKDF2 校验——拿到原文再过 KDF，不能先摘要）。
func BearerToken(r *http.Request) (string, bool) {
	authz := r.Header.Get("Authorization")
	if !strings.HasPrefix(authz, bearerPrefix) {
		return "", false
	}
	return authz[len(bearerPrefix):], true
}

// digest 返回 s 的 SHA-256（定长 32 字节，供常量时间比较）。
func digest(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}
