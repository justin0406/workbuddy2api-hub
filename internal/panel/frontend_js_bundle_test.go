package panel

import (
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// 前端已按视图拆成原生 ES modules（app.js 入口 + js/*.js 模块，见 index.go）。
// 但大量前端测试历来把 app.js 当成「一份可切片、可整段丢进 vm 的源码」：
//   - 用 src.slice(src.indexOf('function X('), src.indexOf('function Y(')) 截函数；
//   - 用 ctx 里的同名桩变量替换顶层状态（let lastAccountsList 等）；
//   - strings.Contains(src, "...") 断言实现片段。
//
// 因此测试侧需要一个**语义等价的合并源码**：按 app.js 的 import 顺序拼接模块，
// 把运行时共享写法还原成单文件形态：
//   - `/* wb-state */ globalThis.X = ...`  → `let X = ...`（顶层可变状态）；
//   - `globalThis.X = X; /* wb-export */` → 删除（函数/常量的共享导出）；
//   - 删除入口的 `import './js/x.js';` 与每个模块的说明块首注释。
//
// 这样合并源码与原 app.js 几乎同形：切片边界仍在原位置、stub 变量仍能拦截，
// 同时内容断言仍读的是真实源码（去掉了仅服务于 ESM 共享的包装）。
//
// 注意：浏览器走的是真实的 ES modules（app.js 入口逐条 import），不是这份合并
// 源码；合并源码只用于测试执行/断言，别把它当成第二份实现。

var (
	panelJSImportRE = regexp.MustCompile(`^import '\./js/([^']+)';$`)
	panelJSExportRE = regexp.MustCompile(`^\s*globalThis\.([A-Za-z_$][\w$]*) = ([A-Za-z_$][\w$]*); /\* wb-export \*/(.*)$`)
	panelJSStateRE  = regexp.MustCompile(`^(\s*)/\* wb-state \*/ globalThis\.([A-Za-z_$][\w$]*)(.*)$`)
	panelJSHeaderRE = regexp.MustCompile(`(?s)\A/\* [^\n]* — [^\n]*\n(?: \*[^\n]*\n)* \*/\n`)

	// 显式 ESM（import { a, b } from './x.js'; / export function ... / export let ...）：
	// 合并源码时去掉模块 import 行与 export 关键字，还原成可直接拼接执行的单文件形态。
	panelJSImportFromRE = regexp.MustCompile(`^\s*import\s+(?:[^'"]*?\s+from\s+)?['"]\./[^'"]+['"];?\s*(?://.*)?$`)
	panelJSImportOpenRE = regexp.MustCompile(`^\s*import\s*\{?\s*$`)
	panelJSImportEndRE  = regexp.MustCompile(`\s+from\s+['"]\./[^'"]+['"];?\s*(?://.*)?$`)
	panelJSExportDeclRE = regexp.MustCompile(`^(\s*)export\s+((?:async\s+)?function\b|const\b|let\b|var\b|class\b)`)
	panelJSExportListRE = regexp.MustCompile(`^\s*export\s*\{[^}]*\}\s*(?:from\s+['"][^'"]+['"])?;?\s*(?://.*)?$`)
)

// stripPanelJSModuleSyntax 把单个模块源码还原成「拼接用」形态：
//   - 去掉显式 `import ... from './x.js';`（含跨行 import 块）；
//   - 去掉 `export ` 声明前缀与 `export { ... };` 导出列表；
//   - 兼容旧写法：`/* wb-state */ globalThis.X = ...` → `let X = ...`，
//     `globalThis.X = X; /* wb-export */` 删除（其声明已在源码里）。
func stripPanelJSModuleSyntax(src string) string {
	lines := strings.Split(src, "\n")
	var out strings.Builder
	inImport := false
	for _, line := range lines {
		if m := panelJSExportRE.FindStringSubmatch(line); m != nil {
			if rest := strings.TrimSpace(m[3]); rest != "" {
				out.WriteString(rest)
				out.WriteByte('\n')
			}
			continue
		}
		if m := panelJSStateRE.FindStringSubmatch(line); m != nil {
			out.WriteString(m[1] + "let " + m[2] + m[3] + "\n")
			continue
		}
		trimmed := strings.TrimSpace(line)
		if inImport {
			if strings.Contains(trimmed, "';") || strings.Contains(trimmed, `";`) || strings.HasSuffix(trimmed, ";") || panelJSImportEndRE.MatchString(line) {
				inImport = false
			}
			continue
		}
		if panelJSImportFromRE.MatchString(line) {
			continue
		}
		if panelJSImportOpenRE.MatchString(line) || (strings.HasPrefix(trimmed, "import {") && !strings.Contains(trimmed, "from")) {
			inImport = true
			continue
		}
		if panelJSExportListRE.MatchString(line) {
			continue
		}
		if m := panelJSExportDeclRE.FindStringSubmatch(line); m != nil {
			out.WriteString(m[1] + m[2] + line[len(m[0]):])
			out.WriteByte('\n')
			continue
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return strings.TrimSuffix(out.String(), "\n")
}

// panelJSModuleNames 返回 app.js 入口 import 的模块顺序（= 原单文件的语句顺序）。
func panelJSModuleNames() ([]string, error) {
	raw, err := os.ReadFile("app.js")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, line := range strings.Split(string(raw), "\n") {
		m := panelJSImportRE.FindStringSubmatch(line)
		if m != nil {
			names = append(names, m[1])
		}
	}
	return names, nil
}

func buildPanelJSBundle() (string, error) {
	entry, err := os.ReadFile("app.js")
	if err != nil {
		return "", err
	}
	names, err := panelJSModuleNames()
	if err != nil {
		return "", err
	}
	var out strings.Builder
	// 入口：去掉 import 行（测试里按顺序拼接模块），保留 'use strict' 与说明注释。
	for _, line := range strings.Split(string(entry), "\n") {
		if panelJSImportRE.MatchString(line) {
			continue
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	for _, name := range names {
		b, err := os.ReadFile("js/" + name)
		if err != nil {
			return "", err
		}
		src := panelJSHeaderRE.ReplaceAllString(string(b), "")
		out.WriteString(stripPanelJSModuleSyntax(src))
		out.WriteByte('\n')
	}
	return out.String(), nil
}

var (
	panelJSBundleOnce sync.Once
	panelJSBundleSrc  string
	panelJSBundleErr  error
	panelJSFileOnce   sync.Once
	panelJSBundleFile string
	panelJSFileErr    error
)

// panelJSBundle 返回用于断言/执行的合并源码（见文件头说明）。
func panelJSBundle() (string, error) {
	panelJSBundleOnce.Do(func() {
		panelJSBundleSrc, panelJSBundleErr = buildPanelJSBundle()
	})
	return panelJSBundleSrc, panelJSBundleErr
}

// readPanelJS 返回合并源码；t 只是为了让调用处读起来和 readFile 一样。
func readPanelJS(t *testing.T) string {
	t.Helper()
	src, err := panelJSBundle()
	if err != nil {
		t.Fatalf("构建合并前端源码失败：%v", err)
	}
	return src
}

// readPanelAsset 与 os.ReadFile 同形，但 "app.js" 返回合并源码（前端测试用）。
func readPanelAsset(name string) ([]byte, error) {
	if name == "app.js" {
		src, err := panelJSBundle()
		return []byte(src), err
	}
	return os.ReadFile(name)
}

// panelJSBundlePath 返回合并源码的临时文件路径（供 node 脚本以 argv 读取）。
func panelJSBundlePath(t *testing.T) string {
	t.Helper()
	readPanelJS(t)
	panelJSFileOnce.Do(func() {
		f, err := os.CreateTemp("", "wb2api-panel-bundle-*.js")
		if err != nil {
			panelJSFileErr = err
			return
		}
		if _, err := f.WriteString(panelJSBundleSrc); err != nil {
			panelJSFileErr = err
			f.Close()
			return
		}
		if err := f.Close(); err != nil {
			panelJSFileErr = err
			return
		}
		panelJSBundleFile = f.Name()
	})
	if panelJSFileErr != nil {
		t.Fatalf("写入合并前端源码失败：%v", panelJSFileErr)
	}
	return panelJSBundleFile
}

// panelJSSourceFiles 返回需要做 ESM 语法检查的全部文件（入口 + js/*.js）。
func panelJSSourceFiles(t *testing.T) []string {
	t.Helper()
	names, err := panelJSModuleNames()
	if err != nil {
		t.Fatalf("读取 app.js import 失败：%v", err)
	}
	files := []string{"app.js"}
	for _, n := range names {
		files = append(files, "js/"+n)
	}
	return files
}

// TestAppJSImportsAllModules 入口的 import 列表必须与 js/ 目录一一对应：
// 漏 import 的模块不会被执行（整个视图静默消失），多 import 不存在的文件会让
// 模块图整体加载失败（页面白屏）；两者 Go 编译器都发现不了。
func TestAppJSImportsAllModules(t *testing.T) {
	names, err := panelJSModuleNames()
	if err != nil {
		t.Fatal(err)
	}
	imported := make(map[string]bool, len(names))
	for _, n := range names {
		if imported[n] {
			t.Errorf("app.js 重复 import 模块 %s", n)
		}
		imported[n] = true
	}
	entries, err := os.ReadDir("js")
	if err != nil {
		t.Fatal(err)
	}
	onDisk := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".js") {
			continue
		}
		onDisk++
		if !imported[e.Name()] {
			t.Errorf("js/%s 存在但 app.js 没有 import（模块不会执行）", e.Name())
		}
		delete(imported, e.Name())
	}
	for n := range imported {
		t.Errorf("app.js import 了不存在的 js/%s", n)
	}
	if onDisk == 0 {
		t.Fatal("js/ 目录下没有模块")
	}
}
