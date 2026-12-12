package server

import (
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// dashboard 契约测试：11 个页面入口全部真 HTTP 可达、静态资源由 embed 提供、
// 全站中文文案与本地时区渲染、深浅配色与键盘可达标记齐全、无外网引用。
// 页面骨架形态参考 LoopForge web/（原生 HTML/JS + Go embed，MIT，只读参考未抄代码）。

// pagePaths 是规格-界面 · 页面清单的 11 个入口（含两个详情页示例路径）。
var pagePaths = []string{
	"/", "/issues", "/issues/file:1", "/runs", "/runs/run-1", "/inbox",
	"/costs", "/workspaces", "/flows", "/schedules", "/diagnostics",
}

// pageTitles 是 11 个入口在导航里的中文名（规格-界面 · 页面清单）。
var pageTitles = []string{
	"总览", "工单列表", "工单详情", "运行列表", "运行详情", "收件箱",
	"成本与效能", "工作区", "流程与角色", "定时任务", "诊断",
}

func fetchPage(t *testing.T, baseURL, p string) (int, string, string) {
	t.Helper()
	resp, err := http.Get(baseURL + p)
	if err != nil {
		t.Fatalf("GET %s 失败：%v", p, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读 %s 响应失败：%v", p, err)
	}
	return resp.StatusCode, resp.Header.Get("Content-Type"), string(body)
}

func TestDashboardPagesAllReachable(t *testing.T) {
	ts := newTestServer(t)
	for _, p := range pagePaths {
		t.Run(p, func(t *testing.T) {
			status, ct, body := fetchPage(t, ts.URL, p)
			if status != http.StatusOK {
				t.Fatalf("页面 %s 状态码 = %d，期望 200", p, status)
			}
			if !strings.HasPrefix(ct, "text/html") {
				t.Errorf("页面 %s Content-Type = %q，期望 text/html", p, ct)
			}
			if len(body) < 500 {
				t.Errorf("页面 %s 内容过短（%d 字节），疑似空白页", p, len(body))
			}
			if !strings.Contains(body, `lang="zh-CN"`) {
				t.Errorf("页面 %s 缺少 lang=zh-CN", p)
			}
			for _, title := range pageTitles {
				if !strings.Contains(body, title) {
					t.Errorf("页面 %s 导航缺少入口 %q", p, title)
				}
			}
		})
	}
}

func TestDashboardAssetsEmbeddedAndLocal(t *testing.T) {
	ts := newTestServer(t)
	assets := []struct{ p, ct string }{
		{"/assets/app.css", "text/css"},
		{"/assets/app.js", "javascript"},
	}
	for _, a := range assets {
		status, ct, body := fetchPage(t, ts.URL, a.p)
		if status != http.StatusOK {
			t.Fatalf("静态资源 %s 状态码 = %d，期望 200", a.p, status)
		}
		if !strings.Contains(ct, a.ct) {
			t.Errorf("静态资源 %s Content-Type = %q，期望含 %q", a.p, ct, a.ct)
		}
		if len(body) < 200 {
			t.Errorf("静态资源 %s 内容过短（%d 字节）", a.p, len(body))
		}
	}
}

// 外链检测：src/href 与 CSS url() 只允许站内相对路径或 data:，禁止任何外网 CDN。
var (
	remoteAttrRe = regexp.MustCompile(`(?:src|href)\s*=\s*["'](?:https?:)?//[^"']+`)
	remoteURLRe  = regexp.MustCompile(`url\(\s*["']?(?:https?:)?//`)
	importRe     = regexp.MustCompile(`@import\s+["'](?:https?:)?//`)
)

func TestDashboardNoExternalReferences(t *testing.T) {
	ts := newTestServer(t)
	_, _, index := fetchPage(t, ts.URL, "/")
	for name, re := range map[string]*regexp.Regexp{"src/href 外链": remoteAttrRe, "CSS url() 外链": remoteURLRe, "@import 外链": importRe} {
		if loc := re.FindString(index); loc != "" {
			t.Errorf("首页含%s：%s", name, loc)
		}
	}
	err := fs.WalkDir(dashboardFS, "web", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(dashboardFS, p)
		if err != nil {
			return err
		}
		text := string(data)
		for name, re := range map[string]*regexp.Regexp{"src/href 外链": remoteAttrRe, "CSS url() 外链": remoteURLRe, "@import 外链": importRe} {
			if loc := re.FindString(text); loc != "" {
				t.Errorf("资源 %s 含%s：%s", p, name, loc)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历 embed 资源失败：%v", err)
	}
}

// 未知路径仍然走统一 JSON 404，页面路由不得吞掉 API 错误体。
func TestUnknownPathsStillUnified404(t *testing.T) {
	ts := newTestServer(t)
	for _, p := range []string{"/nope", "/assets/nope.css", "/issues/file:1/extra", "/api/v1/nope"} {
		status, body := getJSON(t, ts.URL+p)
		if status != http.StatusNotFound {
			t.Fatalf("未知路径 %s 状态码 = %d，期望 404", p, status)
		}
		if e := errorField(t, body); e["code"] != "not_found" {
			t.Errorf("未知路径 %s 错误码 = %v，期望 not_found", p, e["code"])
		}
	}
}

// 设计基座：CSS 变量统一间距/字号/圆角，深浅两套配色，焦点与 hover 态有统一规则。
func TestDesignTokensPresent(t *testing.T) {
	ts := newTestServer(t)
	_, _, css := fetchPage(t, ts.URL, "/assets/app.css")
	for _, token := range []string{
		"--space-1", "--space-2", "--space-3", "--font-size", "--radius",
		"--color-bg", "--color-text", "--color-accent",
		`[data-theme="dark"]`, `prefers-color-scheme: dark`, ":focus-visible", ":hover",
	} {
		if !strings.Contains(css, token) {
			t.Errorf("设计基座缺少 %q", token)
		}
	}
}

// 深浅配色对比度：正文文字对背景 ≥ 4.5:1（WCAG AA），两套主题都要过。
func TestThemeContrastReadable(t *testing.T) {
	ts := newTestServer(t)
	_, _, css := fetchPage(t, ts.URL, "/assets/app.css")
	root := cssBlock(t, css, ":root")
	dark := cssBlock(t, css, `[data-theme="dark"]`)
	for name, block := range map[string]string{"浅色": root, "深色": dark} {
		text := cssVar(t, block, "--color-text")
		bg := cssVar(t, block, "--color-bg")
		muted := cssVar(t, block, "--color-muted")
		if r := contrastRatio(t, text, bg); r < 4.5 {
			t.Errorf("%s主题正文对比度 = %.2f，低于 4.5:1（text=%s bg=%s）", name, r, text, bg)
		}
		if r := contrastRatio(t, muted, bg); r < 4.5 {
			t.Errorf("%s主题次要文字对比度 = %.2f，低于 4.5:1（muted=%s bg=%s）", name, r, muted, bg)
		}
	}
}

func cssBlock(t *testing.T, css, selector string) string {
	t.Helper()
	idx := strings.Index(css, selector)
	if idx < 0 {
		t.Fatalf("CSS 缺少选择器 %q", selector)
	}
	rest := css[idx:]
	open := strings.Index(rest, "{")
	closeIdx := strings.Index(rest, "}")
	if open < 0 || closeIdx < 0 || closeIdx < open {
		t.Fatalf("选择器 %q 的规则块不完整", selector)
	}
	return rest[open+1 : closeIdx]
}

func cssVar(t *testing.T, block, name string) string {
	t.Helper()
	re := regexp.MustCompile(regexp.QuoteMeta(name) + `\s*:\s*(#[0-9a-fA-F]{6})`)
	m := re.FindStringSubmatch(block)
	if m == nil {
		t.Fatalf("规则块缺少变量 %s（十六进制颜色）", name)
	}
	return m[1]
}

func hexRGB(t *testing.T, hex string) (float64, float64, float64) {
	t.Helper()
	var r, g, b int
	if _, err := fmt.Sscanf(hex, "#%02x%02x%02x", &r, &g, &b); err != nil {
		t.Fatalf("解析颜色 %s 失败：%v", hex, err)
	}
	return float64(r), float64(g), float64(b)
}

func luminance(r, g, b float64) float64 {
	lin := func(c float64) float64 {
		c /= 255
		if c <= 0.03928 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(r) + 0.7152*lin(g) + 0.0722*lin(b)
}

func contrastRatio(t *testing.T, fg, bg string) float64 {
	t.Helper()
	fr, fg2, fb := hexRGB(t, fg)
	br, bg2, bb := hexRGB(t, bg)
	l1 := luminance(fr, fg2, fb)
	l2 := luminance(br, bg2, bb)
	if l1 < l2 {
		l1, l2 = l2, l1
	}
	return (l1 + 0.05) / (l2 + 0.05)
}

// 键盘可达：跳转链接、导航 aria 标注、主题切换按钮带可读标签。
func TestKeyboardAffordancesInShell(t *testing.T) {
	ts := newTestServer(t)
	_, _, body := fetchPage(t, ts.URL, "/")
	for _, marker := range []string{
		`href="#main"`, `id="main"`, `<nav`, `aria-label="页面导航"`, `aria-current="page"`,
		`id="theme-toggle"`, `aria-label=`, `<main`,
	} {
		if !strings.Contains(body, marker) {
			t.Errorf("页面骨架缺少可达性标记 %q", marker)
		}
	}
}

// JS 基座：本地时区渲染、统一反馈条、11 个页面渲染器与既有接口对接。
func TestAppJSFoundations(t *testing.T) {
	ts := newTestServer(t)
	_, _, js := fetchPage(t, ts.URL, "/assets/app.js")
	for _, marker := range []string{
		"toLocaleString", "timeZoneName", "feedback", "/api/v1/",
		"renderOverview", "renderIssues", "renderIssueDetail", "renderRuns", "renderRunDetail",
		"renderInbox", "renderCosts", "renderWorkspaces", "renderFlows", "renderSchedules", "renderDiagnostics",
		"尚未接入",
	} {
		if !strings.Contains(js, marker) {
			t.Errorf("app.js 缺少基座要素 %q", marker)
		}
	}
	// 不允许用 UTC 格式化展示时间（裸 UTC 违反验收）。
	if strings.Contains(js, `timeZone: "UTC"`) || strings.Contains(js, `timeZone: 'UTC'`) {
		t.Error("app.js 不得按 UTC 展示时间")
	}
}

// 占位说明必须有内容：后续票的数据页要说明该页将展示什么、当前尚未接入。
func TestPlaceholderPagesDescribed(t *testing.T) {
	ts := newTestServer(t)
	_, _, js := fetchPage(t, ts.URL, "/assets/app.js")
	for _, want := range []string{"流程模板", "cron", "doctor", "将展示"} {
		if !strings.Contains(js, want) {
			t.Errorf("占位说明缺少关键内容 %q", want)
		}
	}
}
