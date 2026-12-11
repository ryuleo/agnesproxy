package ui

import (
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
)

// 面板静态检查（SRS FR-9.11）。
//
// 为什么值得单独写一个检查器：index.html / app.js 的错误在这里**没有任何运行时兜底**。
// 少了 id、写错 fetch 路径、两个同名顶层函数互相覆盖、把 key 明文拼进表单——
// 这些全都能编译通过、能起服务、能打开页面，只在某个具体操作上悄悄失效，
// 而那种失效在交付形态（单 exe + 托盘 + 本机浏览器）里极难复现。
//
// 检查器不做 JS 解析，只用可解释的正则/字符串规则，每条失败信息都必须能指到具体位置。
// 它由 `go test ./internal/ui/` 与 build.ps1 门禁调用。
func CheckStatic(fsys fs.FS) []string {
	var problems []string
	addf := func(format string, a ...any) {
		problems = append(problems, fmt.Sprintf(format, a...))
	}

	read := func(name string) (string, bool) {
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			addf("缺少静态资源 %s：%v", name, err)
			return "", false
		}
		if len(b) == 0 {
			addf("静态资源 %s 是空文件", name)
			return "", false
		}
		return string(b), true
	}

	html, okHTML := read("index.html")
	js, okJS := read("app.js")
	if _, ok := read("style.css"); !ok {
		_ = ok // 已在 read 里报错
	}
	if !okHTML || !okJS {
		return problems
	}

	problems = append(problems, checkNoExternalRefs(html)...)
	problems = append(problems, checkTopLevelNames(js)...)
	problems = append(problems, checkRoutes(js)...)
	problems = append(problems, checkIDs(html, js)...)
	problems = append(problems, checkMaskContract(js)...)
	problems = append(problems, checkForbiddenJS(js)...)
	problems = append(problems, checkDeclaredCalls(js)...)
	sort.Strings(problems)
	return problems
}

var (
	reExternalRef = regexp.MustCompile(`(?i)(?:src|href)\s*=\s*["'](?:https?:)?//`)
	// reSVGNS 是创建 SVG 元素所必需的标准命名空间，不构成外链。
	reSVGNS       = regexp.MustCompile(`(?i)https?://www\.w3\.org/[a-z0-9/.-]*`)
	reTopLevel    = regexp.MustCompile(`(?m)^(?:function|var|let|const)\s+([A-Za-z_$][A-Za-z0-9_$]*)`)
	reRouteEntry  = regexp.MustCompile(`([A-Za-z_$][A-Za-z0-9_$]*)\s*:\s*'([^']*)'`)
	rePathLiteral = regexp.MustCompile(`'(\/[^'\s]*)'|"(\/[^"\s]*)"`)
	reDOMID       = regexp.MustCompile(`(?:getElementById|el)\(\s*'([^']+)'\s*\)`)
	reHTMIDAttr   = regexp.MustCompile(`id\s*=\s*"([^"]+)"`)
)

// 面板必须能断网打开：任何 src/href 指向外部（http/https/协议相对 //）都是错的。
func checkNoExternalRefs(html string) []string {
	var out []string
	for _, m := range reExternalRef.FindAllString(html, -1) {
		out = append(out, fmt.Sprintf("index.html 引用了外部资源（%s）：面板必须断网可用", strings.TrimSpace(m)))
	}
	return out
}

// 顶层同名声明：后者覆盖前者，且两种实现都「没有语法错误」，只有函数对不上行为时才暴露。
func checkTopLevelNames(js string) []string {
	seen := map[string]int{}
	var out []string
	for _, m := range reTopLevel.FindAllStringSubmatch(js, -1) {
		name := m[1]
		seen[name]++
		if seen[name] == 2 {
			out = append(out, fmt.Sprintf("app.js 顶层声明重名：%s（重复定义会让其中一个函数变成死代码）", name))
		}
	}
	return out
}

// 浏览器自带的全局函数/构造器：这些不需要在 app.js 里声明。
// 面板是断网自包含的，不会引入第三方脚本，所以这份名单是封闭的。
var jsGlobals = map[string]bool{
	"fetch": true, "setTimeout": true, "setInterval": true, "clearTimeout": true,
	"clearInterval": true, "requestAnimationFrame": true, "cancelAnimationFrame": true,
	"parseInt": true, "parseFloat": true, "isNaN": true, "isFinite": true,
	"encodeURIComponent": true, "decodeURIComponent": true, "encodeURI": true, "decodeURI": true,
	"btoa": true, "atob": true, "confirm": true, "prompt": true, "alert": true,
	"getComputedStyle": true, "matchMedia": true, "structuredClone": true,
	"String": true, "Number": true, "Boolean": true, "Array": true, "Object": true,
	"JSON": true, "Math": true, "Date": true, "RegExp": true, "Error": true, "TypeError": true,
	"Promise": true, "Map": true, "Set": true, "WeakMap": true, "WeakSet": true,
	"Symbol": true, "Intl": true, "BigInt": true, "Proxy": true, "Reflect": true,
	"Blob": true, "File": true, "FileReader": true, "FormData": true, "URL": true,
	"URLSearchParams": true, "Image": true, "Audio": true, "Event": true,
	"CustomEvent": true, "DOMParser": true, "XMLHttpRequest": true, "WebSocket": true,
	"TextEncoder": true, "TextDecoder": true, "IntersectionObserver": true,
	"ResizeObserver": true, "MutationObserver": true,
}

var (
	// 任何形式的声明都算「已定义」：顶层、闭包里的 function、var/let/const。
	reAnyFuncDecl = regexp.MustCompile(`\bfunction\s+([A-Za-z_$][A-Za-z0-9_$]*)`)
	// 形参名：`function f(fmt) { fmt(...) }` 里的 fmt 不是全局函数。
	reFuncParams  = regexp.MustCompile(`\bfunction\b[^({;]*\(([^)]*)\)`)
	reArrowParams = regexp.MustCompile(`(?:^|[^.\w$])([A-Za-z_$][A-Za-z0-9_$]*)\s*=>`)
	reAnyVarDecl  = regexp.MustCompile(`\b(?:var|let|const)\s+([A-Za-z_$][A-Za-z0-9_$]*)`)
	// 裸调用：前面不是点号（`foo.bar()` 里的 bar 是方法，不归本检查管）。
	reBareCall     = regexp.MustCompile(`(?:^|[^.\w$])([A-Za-z_$][A-Za-z0-9_$]*)\s*\(`)
	reLineComment  = regexp.MustCompile(`(?m)//[^\n]*`)
	reBlockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
)

// 「引用了没定义的函数」在浏览器里只是一个 ReferenceError，被 Promise 吞掉之后
// 面板连个提示都不弹 —— 现实事故：面板切三个列表标签点了没反应，就是因为
// setKeyClass 只在调用侧写了、定义那次编辑没落进去。
func checkDeclaredCalls(js string) []string {
	code := reBlockComment.ReplaceAllString(js, "")
	code = reLineComment.ReplaceAllString(code, "")

	declared := map[string]bool{}
	for _, re := range []*regexp.Regexp{reAnyFuncDecl, reAnyVarDecl} {
		for _, m := range re.FindAllStringSubmatch(code, -1) {
			declared[m[1]] = true
		}
	}
	for _, m := range reFuncParams.FindAllStringSubmatch(code, -1) {
		for _, p := range strings.Split(m[1], ",") {
			if name := strings.TrimSpace(p); name != "" {
				declared[name] = true
			}
		}
	}
	for _, m := range reArrowParams.FindAllStringSubmatch(code, -1) {
		declared[m[1]] = true
	}

	missing := map[string]bool{}
	for _, loc := range reBareCall.FindAllStringSubmatchIndex(code, -1) {
		name := code[loc[2]:loc[3]]
		if declared[name] || jsGlobals[name] {
			continue
		}
		// 字符串里的 `repeat(…)`/`translate(…)` 这类是 CSS 值，不是调用。
		if insideStringLiteral(code, loc[2]) {
			continue
		}
		// 关键字长得像调用：`if (`、`return (`、`typeof (` 等。
		switch name {
		case "if", "else", "for", "while", "do", "switch", "case", "catch", "return", "typeof",
			"function", "new", "delete", "void", "in", "of", "instanceof", "try", "finally", "throw":
			continue
		}
		missing[name] = true
	}
	var out []string
	for name := range missing {
		out = append(out, fmt.Sprintf("app.js 调用了未定义的函数 %s：运行时只会静默 ReferenceError", name))
	}
	return out
}

// insideStringLiteral 粗判某个下标是不是落在引号里：本行之前未转义的引号数为奇数即是。
// 面板里没有多行模板串拼 CSS 的写法，这个近似够用了。
func insideStringLiteral(code string, pos int) bool {
	lineStart := strings.LastIndexByte(code[:pos], '\n') + 1
	quotes := 0
	for i := lineStart; i < pos; i++ {
		if code[i] == '\\' {
			i++
			continue
		}
		switch code[i] {
		case '\'', '"', '`':
			quotes++
		}
	}
	return quotes%2 == 1
}

// ROUTES 是唯一路由表：值不得重复、每个 fetch 路径字面量必须来自它。
func checkRoutes(js string) []string {
	var out []string
	body, ok := objectBody(js, "var ROUTES")
	if !ok {
		return []string{"app.js 里找不到 `var ROUTES = {`：路由表是静态检查的锚点，不能删"}
	}
	allowed := map[string]string{}
	for _, m := range reRouteEntry.FindAllStringSubmatch(body, -1) {
		name, path := m[1], m[2]
		if path == "" {
			out = append(out, fmt.Sprintf("ROUTES.%s 是空路径", name))
			continue
		}
		if prev, dup := allowed[path]; dup {
			out = append(out, fmt.Sprintf("ROUTES 值重复：%s 与 %s 都是 %s（改接口时必漏改一个）", prev, name, path))
		}
		allowed[path] = name
	}
	if len(allowed) == 0 {
		out = append(out, "ROUTES 里没有解析出任何路由")
		return out
	}

	for _, m := range rePathLiteral.FindAllStringSubmatch(js, -1) {
		lit := m[1]
		if lit == "" {
			lit = m[2]
		}
		if lit == "/" {
			continue // 面板首页本身
		}
		ok := false
		for path := range allowed {
			if lit == path || strings.HasPrefix(lit, path) {
				ok = true
				break
			}
		}
		if !ok {
			out = append(out, fmt.Sprintf("app.js 里出现未登记的路由字面量 %q：请加进 ROUTES 再用", lit))
		}
	}
	return out
}

// app.js 引用的每个元素 id 都必须真的在 index.html 里存在。
// 拼错一个字母不会报错，只会在运行时抛 null 异常（而且往往吞在 Promise 里无声无息）。
func checkIDs(html, js string) []string {
	have := map[string]bool{}
	for _, m := range reHTMIDAttr.FindAllStringSubmatch(html, -1) {
		have[m[1]] = true
	}
	missing := map[string]bool{}
	for _, m := range reDOMID.FindAllStringSubmatch(js, -1) {
		if !have[m[1]] {
			missing[m[1]] = true
		}
	}
	var out []string
	for id := range missing {
		out = append(out, fmt.Sprintf("index.html 缺少 id=%q，但 app.js 在引用它", id))
	}
	return out
}

// FR-9.4：面板只能回传脱敏串表示「未改动」，绝不能把脱敏串当新 key 写入。
// 这条契约靠两个记号共同成立：客户端有 isMasked 判断、服务端 keys.IsMasked 会拒。
func checkMaskContract(js string) []string {
	var out []string
	if !strings.Contains(js, "****") {
		out = append(out, "app.js 里没有 `****` 记号：脱敏串「未改动」契约（FR-9.4）丢失")
	}
	if !strings.Contains(js, "function isMasked") {
		out = append(out, "app.js 缺少 isMasked 函数：改 key 时必须先确认手上有的是脱敏串")
	}
	if !strings.Contains(js, "isMasked(") || strings.Count(js, "isMasked(") < 2 {
		out = append(out, "app.js 定义了 isMasked 但没有调用它（写入前必须校验）")
	}
	return out
}

var reForbiddenJS = []struct {
	pat  string
	why  string
	word string
}{
	{"eval(", "禁止 eval：面板数据来自上游响应，等同远程代码执行", "eval("},
	{"new Function(", "禁止 new Function：同 eval", "new Function("},
	{"document.write(", "禁止 document.write：会毁掉当前页面", "document.write("},
}

// reLocalStorageWrite 是 v0.2.58 收窄后的 localStorage 规则：整词禁扫会误伤
// 「面板本地显示偏好」（如模型隐藏名单，纯 UI 状态、非凭证）。真实风险是
// **把凭证写进页面存储**——所以只拦 setItem 且值/键疑似凭证的组合；
// 令牌本体仍只允许活在 HttpOnly cookie 里（登录层写入，不经过 app.js）。
var reLocalStorageWrite = regexp.MustCompile(`localStorage\.setItem\((?:"[^"]*"|'[^']*')?,?\s*(?:[^)]*)(?:token|password|secret|cookie|session)`)

func checkForbiddenJS(js string) []string {
	var out []string
	for _, f := range reForbiddenJS {
		if strings.Contains(js, f.word) {
			out = append(out, fmt.Sprintf("app.js 出现禁用写法 %s：%s", f.word, f.why))
		}
	}
	if reLocalStorageWrite.MatchString(js) {
		out = append(out, "app.js 出现 localStorage.setItem 疑似写入凭证：令牌/会话只许 HttpOnly cookie")
	}
	if re := regexp.MustCompile(`\balert\s*\(`); re.MatchString(js) {
		out = append(out, "app.js 出现 alert()：用页面内 toast 提示（原生弹窗在 Windows 上会阻塞渲染）")
	}
	// SVG 命名空间是标签标识符（createElementNS 的入参），不是可取的地址；
	// 面板内唯一允许出现的绝对 URL 就是它，其余一律判为外部依赖。
	jsNoNS := reSVGNS.ReplaceAllString(js, "")
	if re := regexp.MustCompile(`(?i)https?://`); re.MatchString(jsNoNS) {
		out = append(out, "app.js 里出现绝对 http(s) URL：面板必须同源相对路径访问，否则断网/换端口即失效")
	}
	return out
}

// objectBody 取出 `var NAME = {` 到配对 `};` 之间的文本（不做完整语法分析，够用且可解释）。
func objectBody(src, decl string) (string, bool) {
	i := strings.Index(src, decl)
	if i < 0 {
		return "", false
	}
	j := strings.Index(src[i:], "{")
	if j < 0 {
		return "", false
	}
	start := i + j
	depth := 0
	for k := start; k < len(src); k++ {
		switch src[k] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[start : k+1], true
			}
		}
	}
	return "", false
}
