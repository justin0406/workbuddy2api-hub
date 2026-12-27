// index.go 面板静态资源与安全响应头。
//
// 资源经 go:embed 打进二进制（随服务部署，无外部构建步骤）：
//   - index.html  页面骨架（不含内联 CSS；样式走同源指纹 URL 的 panel.css）
//   - panel.css   面板样式表（从 index.html 外提，独立指纹缓存）
//   - theme.js    首屏主题预热（<head> 同步加载，早于样式表）
//   - app.js      前端入口（原生 ES module，只负责按原单文件顺序 import js/*.js）
//   - js/*.js     按视图拆分的原生 ES modules（core/accounts/usage/...），
//     模块间用显式 import/export 协作，无构建链、无 npm 依赖
//
// 安全头对"面板页面与全部 /panel/api/* 响应"统一生效：CSP 限制脚本只能来自本服务，
// 禁止被 iframe 嵌套（防点击劫持），禁 MIME 嗅探，并声明不泄露 Referer 出去。
package panel

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	_ "embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/andybalholm/brotli"
)

//go:embed index.html
var indexHTMLRaw []byte

//go:embed panel.css
var panelCSS []byte

//go:embed theme.js
var themeJS []byte

//go:embed app.js
var appJS []byte

//go:embed js
var panelJSFiles embed.FS

// panelScripts 是 js/*.js 的模块名 → 内容（入口 app.js 单独处理）。
// 路由只服务这张白名单里的文件：embed 里将来放别的文件也不会被意外暴露。
var panelScripts = func() map[string][]byte {
	entries, err := fs.ReadDir(panelJSFiles, "js")
	if err != nil {
		panic("panel: 读取嵌入的 js 模块目录失败: " + err.Error())
	}
	out := make(map[string][]byte, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".js") {
			continue
		}
		b, err := panelJSFiles.ReadFile(path.Join("js", e.Name()))
		if err != nil {
			panic("panel: 读取嵌入的 js 模块失败: " + err.Error())
		}
		out[e.Name()] = b
	}
	return out
}()

// 内容指纹（issue #33）：把脚本 URL 绑到脚本内容上。
//
// 为什么需要：面板原先靠 `Cache-Control: no-store` 保证不拿到旧脚本，那是对
// 浏览器的一维约定；中间任何一层（反代缓存、浏览器扩展、企业网关的静态资源
// 缓存、离线缓存）只要回放了一次旧 app.js，新 HTML 配旧 JS 就会因 DOM 结构
// 漂移而中途抛异常，后半段的 let/const 不再执行——表现为「账号列表能刷新，
// 积分构成/用量初始化失败」（#33 报告者受控复现的正是这一形态）。
// 加性防御：no-store 原样保留，URL 另带内容指纹，跨版本时 URL 必然不同，
// 旧条目即使被回放也命不中新页面要的那个 key。
//
// 取 sha256 前 8 字节（16 个十六进制字符）：够用（碰撞概率对「两版面板脚本」
// 这种量级毫无意义），又不至于把 URL 撑长。指纹在服务进程启动时算一次
// （init），进程内恒定，无需清理策略，也不依赖构建注入。
func fingerprint(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// panelModuleImportRE 匹配 js/ 模块内的同目录相对 import 说明符（'./core.js'）。
var panelModuleImportRE = regexp.MustCompile(`'\./([A-Za-z0-9_.-]+\.js)'`)

// buildPanelModules 为每个模块生成「实际服务的字节」与内容指纹：
//   - 模块内部的 `'./dep.js'` 重写为 `'./dep.js?v=<closureFP>'`：closureFP 覆盖该依赖
//     及其全部传递依赖的原始内容——依赖链上任何一环变了，引用它的 URL 就变；
//   - fp[name] 是所服务字节（重写之后）的 sha256 前 8 字节，app.js 入口 import 用它；
//   - imported 模块若自带 import，其 URL 也带指纹，浏览器长缓存（immutable）下依然
//     旧模块被任何缓存层回放都命不中新入口要的 URL（issue #33 同一套防御）。
func buildPanelModules(raw map[string][]byte) (map[string][]byte, map[string]string) {
	deps := make(map[string][]string, len(raw))
	for name, b := range raw {
		seen := map[string]bool{}
		for _, m := range panelModuleImportRE.FindAllStringSubmatch(string(b), -1) {
			dep := m[1]
			if dep == name || seen[dep] {
				continue
			}
			if _, ok := raw[dep]; !ok {
				continue
			}
			seen[dep] = true
			deps[name] = append(deps[name], dep)
		}
		sort.Strings(deps[name])
	}
	closureCache := make(map[string]string, len(raw))
	var closureFP func(name string) string
	closureFP = func(name string) string {
		if fp, ok := closureCache[name]; ok {
			return fp
		}
		reach := map[string]bool{name: true}
		stack := []string{name}
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, d := range deps[cur] {
				if !reach[d] {
					reach[d] = true
					stack = append(stack, d)
				}
			}
		}
		names := make([]string, 0, len(reach))
		for n := range reach {
			names = append(names, n)
		}
		sort.Strings(names)
		h := sha256.New()
		for _, n := range names {
			h.Write([]byte(n))
			h.Write([]byte{0})
			h.Write(raw[n])
			h.Write([]byte{0})
		}
		fp := hex.EncodeToString(h.Sum(nil)[:8])
		closureCache[name] = fp
		return fp
	}
	served := make(map[string][]byte, len(raw))
	fp := make(map[string]string, len(raw))
	for name, b := range raw {
		rewritten := panelModuleImportRE.ReplaceAllStringFunc(string(b), func(spec string) string {
			m := panelModuleImportRE.FindStringSubmatch(spec)
			if m == nil {
				return spec
			}
			dep := m[1]
			if _, ok := raw[dep]; !ok {
				return spec
			}
			return "'./" + dep + "?v=" + closureFP(dep) + "'"
		})
		served[name] = []byte(rewritten)
		fp[name] = fingerprint(served[name])
	}
	return served, fp
}

var (
	panelModuleServed, panelModuleFP = buildPanelModules(panelScripts)
)

// appJS 是注入模块指纹之后的入口内容：每个 `import './js/NAME';` 变成
// `import './js/NAME?v=<内容指纹>';`。模块内容变了 URL 就变，和页面/入口的
// 指纹策略一致（issue #33）：旧模块被任何缓存层回放也命不中新入口要的 URL。
// 原始 app.js 里的 import 保持无查询串形态（源码可读、diff 干净）。
// 入口自身的 URL 指纹按「实际服务的字节」（即注入之后的内容）计算。
var appJSWithImports = func() []byte {
	s := string(appJS)
	for name := range panelScripts {
		s = strings.ReplaceAll(s, "'./js/"+name+"'", "'./js/"+name+"?v="+panelModuleFP[name]+"'")
	}
	return []byte(s)
}()

// indexHTML 是把 <link href="panel.css"> / <script src="theme.js"> /
// <script src="app.js"> 换成带指纹 URL 之后的页面字节。原始 index.html 里的引用
// 保持无查询串形态（源码可读、diff 干净），指纹只在运行时注入。
var indexHTML = func() []byte {
	s := strings.ReplaceAll(string(indexHTMLRaw), `href="panel.css"`, `href="panel.css?v=`+fingerprint(panelCSS)+`"`)
	s = strings.ReplaceAll(s, `src="theme.js"`, `src="theme.js?v=`+fingerprint(themeJS)+`"`)
	s = strings.ReplaceAll(s, `src="app.js"`, `src="app.js?v=`+fingerprint(appJSWithImports)+`"`)
	return []byte(s)
}()

// immutableCacheControl 带内容指纹 URL 的静态资源缓存策略：URL 随内容变，
// 旧版本永远命中不到新 URL，因此可以放心长缓存；private 防中间共享缓存留存。
const immutableCacheControl = "private, max-age=31536000, immutable"

// staticAsset 一个预压缩静态资源：纯文本 + 启动时预压缩好的 gzip/br 两份字节。
// 内存代价约 +230KB（全部资源原始 600KB 级），换来每次请求零压缩 CPU。
type staticAsset struct {
	plain []byte
	gz    []byte
	br    []byte
}

func compressStaticAsset(plain []byte) staticAsset {
	a := staticAsset{plain: plain}
	var gz bytes.Buffer
	if zw, err := gzip.NewWriterLevel(&gz, 6); err == nil {
		_, _ = zw.Write(plain)
		_ = zw.Close()
		a.gz = gz.Bytes()
	}
	var br bytes.Buffer
	bw := brotli.NewWriterLevel(&br, 5)
	_, _ = bw.Write(plain)
	_ = bw.Close()
	a.br = br.Bytes()
	return a
}

// 全部静态资源在进程启动时（包初始化）算好指纹与预压缩结果，进程内恒定。
var (
	themeAsset  = compressStaticAsset(themeJS)
	appAsset    = compressStaticAsset(appJSWithImports)
	cssAsset    = compressStaticAsset(panelCSS)
	indexAsset  = compressStaticAsset(indexHTML)
	moduleAsset = func() map[string]staticAsset {
		out := make(map[string]staticAsset, len(panelScripts))
		for name, body := range panelModuleServed {
			out[name] = compressStaticAsset(body)
		}
		return out
	}()
)

// acceptsEncoding 判断 Accept-Encoding 是否显式接受某编码（q=0 视为拒绝）。
func acceptsEncoding(header, want string) bool {
	for _, part := range strings.Split(header, ",") {
		fields := strings.Split(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(fields[0]), want) {
			continue
		}
		for _, p := range fields[1:] {
			p = strings.TrimSpace(p)
			if strings.HasPrefix(p, "q=") {
				if q, err := strconv.ParseFloat(strings.TrimPrefix(p, "q="), 64); err == nil && q == 0 {
					return false
				}
			}
		}
		return true
	}
	return false
}

// writeStaticAsset 输出静态资源：安全头 + 指定缓存策略 + 按 Accept-Encoding
// 选 br/gzip/原文（预压缩字节）。Content-Encoding 与 Vary 只在真正压缩时使用。
func writeStaticAsset(w http.ResponseWriter, r *http.Request, a staticAsset, contentType, cacheControl string) {
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Add("Vary", "Accept-Encoding")
	body := a.plain
	if ae := r.Header.Get("Accept-Encoding"); ae != "" {
		switch {
		case len(a.br) > 0 && acceptsEncoding(ae, "br"):
			w.Header().Set("Content-Encoding", "br")
			body = a.br
		case len(a.gz) > 0 && acceptsEncoding(ae, "gzip"):
			w.Header().Set("Content-Encoding", "gzip")
			body = a.gz
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// csp 内容安全策略（严格版，无需 unsafe-inline）：
//   - default-src 'none'        默认全禁，逐个开口
//   - script-src 'self'         只跑同源脚本（app.js 及其同源 ES modules）；页面无内联事件处理器/内联脚本
//   - style-src 'self' 'unsafe-inline'
//     style 的内联是设计取舍：页面有少量 style="..." 属性（进度条宽度、表格列宽），
//     允许内联样式不会导致脚本执行；仍禁止外部样式域与 @import 外链。
//   - connect-src 'self'        前端 fetch 只能打本服务
//   - img-src 'self' data:      图标/内联图
//   - form-action 'none'        页面无表单提交目标（配置页是 JS 提交）
//   - frame-ancestors 'none'    禁止被任何站点 iframe 嵌套（点击劫持）
//   - base-uri 'none'          禁止注入 <base> 改写相对路径
const csp = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"connect-src 'self'; img-src 'self' data:; form-action 'none'; " +
	"frame-ancestors 'none'; base-uri 'none'"

// setSecurityHeaders 写入面板统一安全响应头（页面与 API 都要，API 也含 JSON 数据）。
func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", csp)
	// 面板响应（尤其 /panel/api/config、accounts/export）含密钥/刷新令牌，
	// 不许任何缓存层留存（页面静态本就 no-store，这里统一兜住 API）。
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff") // 禁 MIME 嗅探
	// 禁收录：公网部署的面板会被搜索引擎与资产测绘平台当成可发现入口（CSP 管不到抓取）。
	// 只能挡住此后的抓取，已收录的旧快照要在搜索引擎控制台提交移除。
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("X-Frame-Options", "DENY")        // 老浏览器兜底（CSP frame-ancestors 的等价项）
	w.Header().Set("Referrer-Policy", "no-referrer") // 不外泄面板地址给外部站点
	w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
}

// index 输出面板页面（静态无秘密；数据接口 /panel/api/* 才走鉴权）。
func (p *Panel) index(w http.ResponseWriter, r *http.Request) {
	writeStaticAsset(w, r, indexAsset, "text/html; charset=utf-8", "no-store")
}

// themeScript 输出首屏主题预热脚本。
//
// 它必须被 <head> 以同步外链方式加载（CSP 禁内联）：晚于样式表就回到「刷新先闪深色」，
// 因为用户的明暗偏好只存在浏览器 localStorage 里，服务端无从得知。
func (p *Panel) themeScript(w http.ResponseWriter, r *http.Request) {
	writeStaticAsset(w, r, themeAsset, "text/javascript; charset=utf-8", immutableCacheControl)
}

// panelStyle 输出外提后的面板样式表（URL 带内容指纹，长缓存 immutable）。
func (p *Panel) panelStyle(w http.ResponseWriter, r *http.Request) {
	writeStaticAsset(w, r, cssAsset, "text/css; charset=utf-8", immutableCacheControl)
}

// appScript 输出前端入口（同源模块脚本，供 CSP script-src 'self' 加载）。
// 输出的是注入过各模块内容指纹的 appJSWithImports，见上面的说明。
func (p *Panel) appScript(w http.ResponseWriter, r *http.Request) {
	writeStaticAsset(w, r, appAsset, "text/javascript; charset=utf-8", immutableCacheControl)
}

// moduleScript 输出 js/ 下的一个拆分模块。name 只能是 panelScripts 的键
// （由 routes() 按白名单逐条注册，不接受任意路径，天然没有目录穿越面）。
func (p *Panel) moduleScript(name string) http.HandlerFunc {
	asset := moduleAsset[name]
	return func(w http.ResponseWriter, r *http.Request) {
		writeStaticAsset(w, r, asset, "text/javascript; charset=utf-8", immutableCacheControl)
	}
}
