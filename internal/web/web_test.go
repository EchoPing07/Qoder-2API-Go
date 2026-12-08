package web

import (
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const testVersion = "v9.9.9-test"

func newTestRouter(t *testing.T) (*Handler, *http.ServeMux) {
	t.Helper()
	h, err := New(testVersion)
	if err != nil {
		t.Fatalf("New() 失败: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/admin", http.StatusFound)
			return
		}
		writeJSONError(w, http.StatusNotFound, "页面不存在")
	})
	h.Mount(mux)
	return h, mux
}

func readEmbedded(t *testing.T, fsys fs.FS, name string) string {
	t.Helper()
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		t.Fatalf("读取 %s: %v", name, err)
	}
	return string(b)
}

func TestBrandLinksToRepo(t *testing.T) {
	h, _ := newTestRouter(t)
	for _, p := range h.Pages() {
		html := string(p.HTML)
		if n := strings.Count(html, `href="`+RepoURL+`" target="_blank" rel="noreferrer"`); n != 3 {
			t.Errorf("%s: 指向仓库的新标签页链接数 = %d，期望 3（登录页标题 + 顶栏 + 侧栏）", p.Key, n)
		}
		if n := strings.Count(html, ">"+Brand+"</a>"); n != 3 {
			t.Errorf("%s: 品牌文案 %q 出现次数 = %d，期望 3", p.Key, Brand, n)
		}
		if s := strings.ReplaceAll(html, RepoURL, ""); strings.Contains(s, "Buddy2API") || strings.Contains(s, "Buddy 2API") {
			t.Errorf("%s: 残留参考项目品牌名（应为 %q）", p.Key, Brand)
		}
		if !strings.Contains(html, `<title>`+Brand+` · `) {
			t.Errorf("%s: <title> 未以 %q 开头", p.Key, Brand)
		}
	}
}

func TestVersionInjected(t *testing.T) {
	h, _ := newTestRouter(t)
	want := `<p class="login-ver"><span>` + testVersion + `</span></p>`
	side := `<span class="side-ver" title="当前版本">` + testVersion + `</span>`
	metaVer := `<meta name="app-version" content="` + testVersion + `">`
	metaRepo := `<meta name="app-repo" content="` + RepoURL + `">`
	for _, p := range h.Pages() {
		html := string(p.HTML)
		if !strings.Contains(html, metaVer) {
			t.Errorf("%s: 缺少供更新检查读取的版本 meta %q", p.Key, metaVer)
		}
		if !strings.Contains(html, metaRepo) {
			t.Errorf("%s: 缺少供更新检查读取的仓库 meta %q", p.Key, metaRepo)
		}
		if !strings.Contains(html, want) {
			t.Errorf("%s: 缺少注入的版本号标记 %q", p.Key, want)
		}
		if !strings.Contains(html, side) {
			t.Errorf("%s: 侧栏缺少注入的版本号标记 %q", p.Key, side)
		}
		if !strings.Contains(html, `class="side-update"`) {
			t.Errorf("%s: 侧栏缺少更新提示标记 side-update", p.Key)
		}
	}
}

func TestVersionDisplay(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", "dev"},
		{"   ", "dev"},
		{"dev", "dev"},
		{"v0.1.8", "v0.1.8"},
		{"0.1.8", "v0.1.8"},
		{"main", "vmain"},
	} {
		if got := VersionDisplay(tc.in); got != tc.want {
			t.Errorf("VersionDisplay(%q) = %q，期望 %q", tc.in, got, tc.want)
		}
	}
}

func TestLoginPageStructure(t *testing.T) {
	h, _ := newTestRouter(t)
	for _, p := range h.Pages() {
		html := string(p.HTML)
		if strings.Contains(html, `class="login-divider"`) {
			t.Errorf("%s: 残留 login-divider 节点", p.Key)
		}
		if n := strings.Count(html, `<h1 class="login-h1">`); n != 1 {
			t.Errorf("%s: 登录页 h1 数 = %d，期望 1", p.Key, n)
		}
		if !strings.Contains(html, `<p class="login-brand-title">`) {
			t.Errorf("%s: 品牌标题应为 <p class=\"login-brand-title\">", p.Key)
		}
		wantSub := `<p class="login-sub">将 Qoder AI 服务转化为兼容 OpenAI 格式的 API<br>双区模型目录 &amp; 智能号池网关</p>`
		if !strings.Contains(html, wantSub) {
			t.Errorf("%s: 登录页副标题应拆成两行 %q", p.Key, wantSub)
		}
	}
}

func TestPagesRendered(t *testing.T) {
	h, _ := newTestRouter(t)
	wantKeys := []string{"home", "models", "accounts", "keys", "logs", "settings"}
	gotKeys := h.Keys()
	if len(gotKeys) != len(wantKeys) {
		t.Fatalf("页面数量 = %d (%v)，期望 %d (%v)", len(gotKeys), gotKeys, len(wantKeys), wantKeys)
	}
	for i, k := range wantKeys {
		if gotKeys[i] != k {
			t.Fatalf("第 %d 项页面 key = %q，期望 %q", i, gotKeys[i], k)
		}
	}

	for _, p := range h.Pages() {
		html := string(p.HTML)
		for _, want := range []string{
			`<body data-page="` + p.Key + `">`,
			`href="/admin/assets/favicon.svg"`,
			`href="/admin/assets/app.css"`,
			`src="/admin/assets/app.js"`,
			`src="/admin/assets/alpine.js"`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("%s: 缺少 %q", p.Key, want)
			}
		}
		titleRe := regexp.MustCompile(`<title>[^<]*` + regexp.QuoteMeta(p.Title) + `</title>`)
		if !titleRe.MatchString(html) {
			t.Errorf("%s: <title> 未包含页名 %q", p.Key, p.Title)
		}
		for _, k := range h.Keys() {
			marker := `<div class="view" x-cloak x-show="view==='` + k + `'">`
			if !strings.Contains(html, marker) {
				t.Errorf("%s: 缺少视图容器 %s", p.Key, marker)
			}
		}
		if n := strings.Count(html, `<section x-cloak class="space">`); n != len(h.Keys()) {
			t.Errorf("%s: 页面 section 数量 = %d，期望 %d", p.Key, n, len(h.Keys()))
		}
	}
}

func TestNavBinding(t *testing.T) {
	h, _ := newTestRouter(t)
	for _, p := range h.Pages() {
		html := string(p.HTML)
		if n := strings.Count(html, `<a class="nav-link" :class="{active:view===`); n != len(h.Keys()) {
			t.Errorf("%s: 导航链接数 = %d，期望 %d", p.Key, n, len(h.Keys()))
		}
		if strings.Contains(html, `class="nav-link active"`) {
			t.Errorf("%s: active 态不应由服务端写死", p.Key)
		}
		for i := range pages {
			href := "/admin/" + pages[i].key
			if i == 0 {
				href = "/admin"
			}
			for _, want := range []string{
				`:class="{active:view==='` + pages[i].key + `'}"`,
				`href="` + href + `"`,
				`@click="navClick($event)"`,
				`<span>` + pages[i].title + `</span>`,
			} {
				if !strings.Contains(html, want) {
					t.Errorf("%s: 导航缺少 %s", p.Key, want)
				}
			}
		}
	}
}

func TestPageKeyValidation(t *testing.T) {
	for _, k := range []string{"home", "models", "accounts", "keys", "logs", "settings", "a", "my-page_2"} {
		if !validPageKey(k) {
			t.Errorf("validPageKey(%q) = false，期望 true", k)
		}
	}
	for _, k := range []string{"", "Home", "1a", "a/b", "../etc", "a b", `a'b`, `a"b`, "a<b"} {
		if validPageKey(k) {
			t.Errorf("validPageKey(%q) = true，期望 false", k)
		}
	}
}

func TestScriptOrder(t *testing.T) {
	h, _ := newTestRouter(t)
	html := string(h.pages["home"].HTML)
	iApp := strings.Index(html, "/admin/assets/app.js")
	iAlpine := strings.Index(html, "/admin/assets/alpine.js")
	if iApp < 0 || iAlpine < 0 {
		t.Fatalf("未找到脚本标签：app.js=%d alpine.js=%d", iApp, iAlpine)
	}
	if iApp > iAlpine {
		t.Error("app.js 必须排在 alpine.js 之前")
	}
}

func TestMountRoutes(t *testing.T) {
	_, mux := newTestRouter(t)

	cases := []struct {
		method, path string
		code         int
		location     string
	}{
		{http.MethodGet, "/admin", http.StatusOK, ""},
		{http.MethodGet, "/admin/models", http.StatusOK, ""},
		{http.MethodGet, "/admin/accounts", http.StatusOK, ""},
		{http.MethodGet, "/admin/keys", http.StatusOK, ""},
		{http.MethodGet, "/admin/logs", http.StatusOK, ""},
		{http.MethodGet, "/admin/settings", http.StatusOK, ""},
		// 规范跳转 & 平滑升级重定向（308）
		{http.MethodGet, "/admin/", http.StatusPermanentRedirect, "/admin"},
		{http.MethodGet, "/admin/home", http.StatusPermanentRedirect, "/admin"},
		{http.MethodGet, "/admin/home/", http.StatusPermanentRedirect, "/admin"},
		{http.MethodGet, "/admin/stats", http.StatusPermanentRedirect, "/admin"},
		{http.MethodGet, "/admin/stats/", http.StatusPermanentRedirect, "/admin"},
		{http.MethodGet, "/admin/token", http.StatusPermanentRedirect, "/admin/accounts"},
		{http.MethodGet, "/admin/token/", http.StatusPermanentRedirect, "/admin/accounts"},
		{http.MethodGet, "/admin/models/", http.StatusPermanentRedirect, "/admin/models"},
		{http.MethodGet, "/admin/accounts/", http.StatusPermanentRedirect, "/admin/accounts"},
		{http.MethodGet, "/admin/keys/", http.StatusPermanentRedirect, "/admin/keys"},
		{http.MethodGet, "/admin/logs/", http.StatusPermanentRedirect, "/admin/logs"},
		{http.MethodGet, "/admin/settings/", http.StatusPermanentRedirect, "/admin/settings"},
		// 静态资源
		{http.MethodGet, "/admin/assets/app.js", http.StatusOK, ""},
		{http.MethodGet, "/admin/assets/app.css", http.StatusOK, ""},
		{http.MethodGet, "/admin/assets/alpine.js", http.StatusOK, ""},
		{http.MethodGet, "/admin/assets/favicon.svg", http.StatusOK, ""},
		{http.MethodGet, "/admin/assets/nope.js", http.StatusNotFound, ""},
		{http.MethodGet, "/admin/assets/pages/keys.js", http.StatusNotFound, ""},
		{http.MethodGet, "/nope", http.StatusNotFound, ""},
		// 405
		{http.MethodPost, "/admin/assets/app.js", http.StatusMethodNotAllowed, ""},
		{http.MethodDelete, "/admin/assets/app.css", http.StatusMethodNotAllowed, ""},
		{http.MethodPost, "/admin", http.StatusMethodNotAllowed, ""},
		{http.MethodPost, "/admin/models", http.StatusMethodNotAllowed, ""},
		{http.MethodPost, "/admin/accounts", http.StatusMethodNotAllowed, ""},
		{http.MethodPost, "/admin/keys", http.StatusMethodNotAllowed, ""},
		{http.MethodPost, "/admin/keys/", http.StatusPermanentRedirect, "/admin/keys"},
		{http.MethodDelete, "/admin/settings", http.StatusMethodNotAllowed, ""},
		// HEAD
		{http.MethodHead, "/admin", http.StatusOK, ""},
		{http.MethodHead, "/admin/models", http.StatusOK, ""},
		{http.MethodHead, "/admin/accounts", http.StatusOK, ""},
		{http.MethodHead, "/admin/keys", http.StatusOK, ""},
		{http.MethodHead, "/admin/logs", http.StatusOK, ""},
		{http.MethodHead, "/admin/settings", http.StatusOK, ""},
		{http.MethodHead, "/admin/keys/", http.StatusPermanentRedirect, "/admin/keys"},
		{http.MethodHead, "/admin/stats", http.StatusPermanentRedirect, "/admin"},
		{http.MethodHead, "/admin/token", http.StatusPermanentRedirect, "/admin/accounts"},
		{http.MethodHead, "/nope", http.StatusNotFound, ""},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != c.code {
			t.Errorf("%s %s = %d，期望 %d", c.method, c.path, rec.Code, c.code)
		}
		if c.location != "" && rec.Header().Get("Location") != c.location {
			t.Errorf("%s %s Location = %q，期望 %q", c.method, c.path, rec.Header().Get("Location"), c.location)
		}
	}
}

func TestHeadViaRouter(t *testing.T) {
	_, mux := newTestRouter(t)
	for _, path := range []string{
		"/admin", "/admin/models", "/admin/accounts", "/admin/keys", "/admin/logs", "/admin/settings",
		"/admin/assets/app.js", "/admin/assets/app.css", "/admin/assets/alpine.js", "/admin/assets/favicon.svg",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("HEAD %s = %d，期望 200", path, rec.Code)
			continue
		}
		if rec.Body.Len() != 0 {
			t.Errorf("HEAD %s 返回了 %d 字节 body", path, rec.Body.Len())
		}
		if rec.Header().Get("Content-Length") == "" {
			t.Errorf("HEAD %s 缺少 Content-Length", path)
		}
	}
}

func TestMethodNotAllowedBodies(t *testing.T) {
	_, mux := newTestRouter(t)
	for _, path := range []string{"/admin", "/admin/models", "/admin/accounts", "/admin/keys", "/admin/settings", "/admin/assets/app.js"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s = %d，期望 405", path, rec.Code)
			continue
		}
		if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
			t.Errorf("POST %s Allow = %q，期望 GET, HEAD", path, got)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("POST %s Content-Type = %q，期望 JSON", path, ct)
		}
		if body := rec.Body.String(); !strings.Contains(body, `"error"`) {
			t.Errorf("POST %s body = %q", path, body)
		}
	}
}

func TestPageHandlerUnknownKey(t *testing.T) {
	h, _ := newTestRouter(t)
	rec := httptest.NewRecorder()
	h.PageHandler("nope")(rec, httptest.NewRequest(http.MethodGet, "/admin/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未注册页面 = %d，期望 404", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"error"`) {
		t.Errorf("404 body = %q", rec.Body.String())
	}
}

func TestNoSniffAndCaching(t *testing.T) {
	h, mux := newTestRouter(t)
	for _, path := range []string{"/admin", "/admin/models", "/admin/accounts", "/admin/assets/app.js", "/admin/assets/app.css"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s: X-Content-Type-Options = %q，期望 nosniff", path, got)
		}
	}

	for _, key := range h.Keys() {
		path := "/admin"
		if key != h.Keys()[0] {
			path = "/admin/" + key
		}
		rec := httptest.NewRecorder()
		h.PageHandler(key)(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
			t.Errorf("%s: Cache-Control = %q，期望 no-cache", key, got)
		}
		if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
			t.Errorf("%s: Content-Type = %q", key, got)
		}
		etag := rec.Header().Get("Etag")
		if etag == "" {
			t.Errorf("%s: 缺少 Etag", key)
			continue
		}
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("If-None-Match", etag)
		rec = httptest.NewRecorder()
		h.PageHandler(key)(rec, req)
		if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
			t.Errorf("%s: 条件请求 = %d (body %d)，期望 304 (body 0)", key, rec.Code, rec.Body.Len())
		}
	}

	rec := httptest.NewRecorder()
	h.AssetHandler(rec, httptest.NewRequest(http.MethodGet, "/admin/assets/alpine.js", nil))
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=86400" {
		t.Errorf("alpine.js Cache-Control = %q", got)
	}

	types := map[string]string{
		"/admin/assets/app.js":      "application/javascript; charset=utf-8",
		"/admin/assets/app.css":     "text/css; charset=utf-8",
		"/admin/assets/favicon.svg": "image/svg+xml",
	}
	for path, ctype := range types {
		rec := httptest.NewRecorder()
		h.AssetHandler(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if got := rec.Header().Get("Content-Type"); got != ctype {
			t.Errorf("%s: Content-Type = %q，期望 %q", path, got, ctype)
		}
		etag := rec.Header().Get("Etag")
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("If-None-Match", etag)
		rec = httptest.NewRecorder()
		h.AssetHandler(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Errorf("%s: 条件请求 = %d，期望 304", path, rec.Code)
		}
	}
}

func TestAppMergesAndRegistersAllPages(t *testing.T) {
	h, _ := newTestRouter(t)
	js := string(h.assets["/admin/assets/app.js"])
	if !strings.Contains(js, "for(const id of Object.keys(PAGES))") {
		t.Error("app() 必须遍历全部 PAGES 合并页面层")
	}
	if strings.Contains(js, "window.addEventListener('popstate'") {
		t.Error("popstate 应由 Alpine 绑定转发")
	}
	shell := string(h.pages["home"].HTML)
	if !strings.Contains(shell, `@popstate.window="onPop($event)"`) {
		t.Error("shell 缺少 popstate 绑定")
	}
	iRegistry := strings.Index(js, "function PAGE(")
	if iRegistry < 0 {
		t.Fatal("app.js 缺少 PAGE 注册表")
	}
	for _, k := range h.Keys() {
		marker := "PAGE('" + k + "', {"
		i := strings.Index(js, marker)
		if i < 0 {
			t.Errorf("app.js 缺少页面层注册 %s", marker)
			continue
		}
		if i < iRegistry {
			t.Errorf("%s 的注册早于 PAGE 注册表定义", k)
		}
	}
}

func TestEmbedShape(t *testing.T) {
	if _, err := fs.ReadFile(pageFS, "shell.html"); err != nil {
		t.Fatalf("读取 shell.html: %v", err)
	}
	for _, p := range pages {
		if _, err := fs.ReadFile(pageFS, "pages/"+p.key+".html"); err != nil {
			t.Errorf("缺少 pages/%s.html: %v", p.key, err)
		}
		if _, err := fs.ReadFile(assetFS, "assets/pages/"+p.key+".js"); err != nil {
			t.Errorf("缺少 assets/pages/%s.js: %v", p.key, err)
		}
	}
}

func TestNoTemplateLeak(t *testing.T) {
	h, _ := newTestRouter(t)
	for _, p := range h.Pages() {
		html := string(p.HTML)
		if strings.Contains(html, "{{") || strings.Contains(html, "}}") {
			t.Errorf("%s: 渲染产物残留模板指令", p.Key)
		}
	}
}

// TestNoLegacyControlsOrHardcodedMaxOutput 校验已彻底移除旧单号/权重/阈值/PAT 控件，
// 以及绝不在前端展示硬编码 32K/32000 最大输出（D17, D22）。
func TestNoLegacyControlsOrHardcodedMaxOutput(t *testing.T) {
	files := []struct {
		fsys fs.FS
		name string
	}{
		{pageFS, "shell.html"},
		{assetFS, "assets/app.js"},
	}
	for _, p := range pages {
		files = append(files,
			struct {
				fsys fs.FS
				name string
			}{pageFS, "pages/" + p.key + ".html"},
			struct {
				fsys fs.FS
				name string
			}{assetFS, "assets/pages/" + p.key + ".js"},
		)
	}

	forbidden := []string{
		"/admin/api/pat",
		"/admin/api/accounts/switch",
		"/admin/api/accounts/weight",
		"/admin/api/accounts/auto",
		"/admin/api/accounts/check\"",
		"/admin/api/accounts/check'",
		"pinned_account_id",
		"sticky_limit",
		"autoSwitch",
		"switchAccount",
		"setAccountWeight",
		"unpinAccount",
		"32K",
		"32000",
	}

	for _, f := range files {
		src := readEmbedded(t, f.fsys, f.name)
		for _, bad := range forbidden {
			if strings.Contains(src, bad) {
				t.Errorf("%s 存在禁止的旧版残留或硬编码常量 %q", f.name, bad)
			}
		}
	}
}

// TestV2PagesAndControlsWired 校验 v2 六大页面、D19/D20/D21/D22/D23 新能力均已接入。
func TestV2PagesAndControlsWired(t *testing.T) {
	homeHTML := readEmbedded(t, pageFS, "pages/home.html")
	for _, want := range []string{
		`<h1>主页</h1>`,
		`class="grid metrics-4"`,
		`<h3>模型请求数</h3>`,
		`class="model-rows"`,
		`<h3>快捷模型</h3>`,
		`refreshModels()`,
		`href="/admin/models"`,
		`navigate('models')`,
		`canonicalModelID(m)`,
		`modelPriceText(m, false)`,
		`<h3>近期错误</h3>`,
		`openLogDetail(`,
		`log-err-preview`,
		`<h3>按账号统计</h3>`,
		`setStatsRange(opt.key)`,
	} {
		if !strings.Contains(homeHTML, want) {
			t.Errorf("主页缺少 %s", want)
		}
	}

	shellHTML := readEmbedded(t, pageFS, "shell.html")
	for _, want := range []string{
		`@keydown.escape.window="if(logDetail.open) closeLogDetail()"`,
		`x-if="logDetail.open && logDetail.entry"`,
		`class="modal log-modal"`,
		`stepLogDetail(-1)`,
		`stepLogDetail(1)`,
		`logErrorDisplay`,
		`copyLogJSON()`,
		`closeLogDetail()`,
	} {
		if !strings.Contains(shellHTML, want) {
			t.Errorf("shell.html 缺少 %s", want)
		}
	}

	modelsHTML := readEmbedded(t, pageFS, "pages/models.html")
	for _, want := range []string{
		`<h1>模型</h1>`,
		`手动刷新模型`,
		`modelRegionFilter`,
		`modelKeyword`,
		`模型多模态情况请自行确认`,
		`<th>关闭思考</th>`,
		`<th>思考等级</th>`,
		`m.max_output_tokens > 0 ? fmtModelTokens(m.max_output_tokens) : '—'`,
		`m.context_options`,
		`m.thinking.can_disable ? '可关闭' : '强制思考'`,
		`modelThinkingEfforts(m)`,
		`<span class="effort-pill" x-text="ef"></span>`,
		`modelPriceText(m, true)`,
	} {
		if !strings.Contains(modelsHTML, want) {
			t.Errorf("模型页缺少 %s", want)
		}
	}
	for _, bad := range []string{`x-show="m.is_vl"`, `x-show="m.is_new"`, `★`, `is-default`} {
		if strings.Contains(modelsHTML, bad) {
			t.Errorf("模型页不应保留 %s", bad)
		}
	}

	accountsHTML := readEmbedded(t, pageFS, "pages/accounts.html")
	for _, want := range []string{
		`<h1>账号</h1>`,
		`probeAllAccounts()`,
		`resetPoolSessions()`,
		`toggleAccountDisabled(acc)`,
		`probeAccount(acc)`,
		`clearModelCool(acc, c)`,
		`acc.user_remaining`,
		`acc.user_total`,
		`acc.addon_remaining`,
		`acc.org_remaining`,
		`resetCountdown(acc.next_reset_at_ms)`,
		`poolSettings.pool_strategy`,
		`poolSettings.pool_session_ttl_minutes`,
		`poolSettings.pool_max_retry`,
		`poolSettings.pool_cool_max_minutes`,
		`poolSettings.probe_interval_minutes`,
		`savePoolSettings()`,
	} {
		if !strings.Contains(accountsHTML, want) {
			t.Errorf("账号页缺少 %s", want)
		}
	}

	keysHTML := readEmbedded(t, pageFS, "pages/keys.html")
	keysJS := readEmbedded(t, assetFS, "assets/pages/keys.js")
	for _, want := range []string{`x-text="callBase"`, `x-text="callChat"`, `x-text="callModels"`, `x-text="callCredits"`, `x-text="callCurl"`, `editKeyNote(k)`, `saveKeyNote()`} {
		if !strings.Contains(keysHTML, want) {
			t.Errorf("密钥页缺少 %s", want)
		}
	}
	if !strings.Contains(keysJS, "location.origin") {
		t.Error("密钥页调用地址必须由 location.origin 推导")
	}
	for _, dead := range []string{"http://localhost", "http://127.0.0.1"} {
		if strings.Contains(keysHTML, dead) || strings.Contains(keysJS, dead) {
			t.Errorf("密钥页不得写死 %s", dead)
		}
	}

	logsHTML := readEmbedded(t, pageFS, "pages/logs.html")
	for _, want := range []string{
		`<h1>日志</h1>`,
		`logFilter.model`,
		`logFilter.region`,
		`logFilter.account_id`,
		`logFilter.key_id`,
		`logFilter.status`,
		`<option value="503">503</option>`,
		`openLogDetail(`,
		`log-err-preview`,
	} {
		if !strings.Contains(logsHTML, want) {
			t.Errorf("日志页缺少 %s", want)
		}
	}

	settingsHTML := readEmbedded(t, pageFS, "pages/settings.html")
	settingsJS := readEmbedded(t, assetFS, "assets/pages/settings.js")
	for _, want := range []string{
		`<h1>设置</h1>`,
		`config.max_concurrency`,
		`config.default_checkin_time`,
		`isConfigEnvPinned('host')`,
		`isConfigEnvPinned('port')`,
		`<h3>思考等级处理</h3>`,
		`config.reasoning_guard_enabled`,
		`config.reasoning_mismatch_mode`,
		`value="strict"`,
		`value="snap_up"`,
		`value="snap_down"`,
		`config.reasoning_none_fallback`,
		`<h3>账户余额查询</h3>`,
		`config.credits_endpoint_enabled`,
	} {
		if !strings.Contains(settingsHTML, want) {
			t.Errorf("设置页缺少 %s", want)
		}
	}
	if !strings.Contains(settingsJS, `method:'PUT'`) {
		t.Error("设置页保存必须使用 PUT /admin/api/config")
	}
}

func TestHomeQuotaGuards(t *testing.T) {
	src := readEmbedded(t, assetFS, "assets/pages/home.js")
	for _, want := range []string{
		"if(this.isAllAccounts) return [];",
		"return !this.isAllAccounts && Number((this.stats||{}).next_reset_ms || 0) > 0;",
		"return this.hasCycle ? this.cycleCredits : this.totalCredits;",
		"if(pool.available) totalRemaining += pool.remaining;",
		"if(Number(acct.user_total || 0) > 0)",
		"if(Number(acct.addon_total || 0) > 0)",
		"if(Number(acct.org_cap || 0) > 0)",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("home.js 缺少额度池守卫 %q", want)
		}
	}
}

const shadowHarnessJS = `
const fs = require('fs');
const src = process.argv.slice(2).map(function (f) { return fs.readFileSync(f, 'utf8'); }).join('\n');
global.localStorage = { getItem: function () { return null; }, setItem: function () {} };
global.matchMedia = function () { return { matches: false, addEventListener: function () {} }; };
const api = eval(src + '\n;({ PAGES: PAGES, appShell: appShell });');

const shellNames = Object.getOwnPropertyNames(api.appShell());
const shellSet = new Set(shellNames);
const bad = [];
const pageMembers = {};
Object.keys(api.PAGES).forEach(function (k) {
  Object.getOwnPropertyNames(api.PAGES[k]).forEach(function (m) {
    if (shellSet.has(m)) bad.push(k + '.' + m + ' (shadows appShell)');
    if (m !== 'load' && m !== 'realtime') {
      if (pageMembers[m]) bad.push(k + '.' + m + ' (collides with ' + pageMembers[m] + '.' + m + ')');
      pageMembers[m] = k;
    }
  });
});
if (bad.length) {
  console.error('FAIL: 成员重名冲突: ' + bad.join(', '));
  process.exit(1);
}
console.log('OK 无重名冲突（共享层 ' + shellNames.length + ' 个成员，页面层 ' + Object.keys(api.PAGES).length + ' 页）');
`

const harnessJS = `
(async function () {
const fs = require('fs');
const src = process.argv.slice(2).map(function (f) { return fs.readFileSync(f, 'utf8'); }).join('\n');

const loads = [];
let navLinks = [];
function makeNavLinks() {
  return [
    ['/admin', ' 主页 '],
    ['/admin/models', ' 模型 '],
    ['/admin/accounts', ' 账号 '],
    ['/admin/keys', ' 密钥 '],
    ['/admin/logs', ' 日志 '],
    ['/admin/settings', ' 设置 ']
  ].map(function (p) {
    return { getAttribute: function () { return p[0]; }, textContent: p[1] };
  });
}
navLinks = makeNavLinks();
global.localStorage = { getItem: function () { return null; }, setItem: function () {} };
global.document = {
  documentElement: { classList: { toggle: function () {} } },
  body: { dataset: { page: 'home' } },
  querySelectorAll: function () { return navLinks; },
  title: 'Qoder 2API Go · 主页',
};
global.matchMedia = function () { return { matches: false, addEventListener: function () {} }; };
global.window = { addEventListener: function () {}, scrollTo: function () {} };
global.history = { state: null, replaceState: function () {}, pushState: function () {} };
global.location = { pathname: '/admin', origin: 'http://127.0.0.1:10081' };
global.requestAnimationFrame = function (fn) { fn(); };
global.setInterval = function () { return 0; };
global.fetch = async function () { return { status: 200, ok: true, json: async function () { return {}; } }; };

const api = eval(src + '\n;({ PAGES: PAGES, app: app, pageKey: pageKey });');
const PAGES = api.PAGES;
const inst = api.app();

function fail(msg) {
  console.error('FAIL: ' + msg + ' | loads=' + JSON.stringify(loads) +
                ' | view=' + inst.view + ' | entered=' + JSON.stringify(inst.entered));
  process.exit(1);
}
function count(name) { return loads.filter(function (x) { return x === name; }).length; }

// 验证 pageKey 兼容旧路由映射
if (api.pageKey('/admin') !== 'home') fail('pageKey(/admin) 应为 home');
if (api.pageKey('/admin/stats') !== 'home') fail('pageKey(/admin/stats) 应为 home');
if (api.pageKey('/admin/token') !== 'accounts') fail('pageKey(/admin/token) 应为 accounts');
if (api.pageKey('/admin/models/') !== 'models') fail('pageKey(/admin/models/) 应为 models');

// 验证模型 ID 与倍率格式化（包括 D22 不展示硬编码 32K）
if (inst.canonicalModelID({ id: 'Qwen4-Max', region: 'cn' }) !== 'qwen4-max') fail('cn 模型 ID 未转小写');
if (inst.canonicalModelID({ id: 'Claude-Sonnet', region: 'global' }) !== 'gl/claude-sonnet') fail('global 模型未加 gl/ 前缀');
if (inst.modelPriceText({ is_free: true, has_price: true, price_factor: 0 }, true) !== '限免 (0x)') fail('限免格式错误');
if (inst.modelPriceText({ is_free: false, has_price: true, price_factor: 0.4 }, false) !== '0.4x') fail('倍率格式错误');
if (inst.modelPriceText({ is_free: false, has_price: false, price_factor: 0 }, true) !== '—') fail('未知倍率应显示 —');
if (inst.fmtModelTokens(0) !== '—') fail('max_output_tokens=0 必须显示 —');
if (inst.fmtModelTokens(1000000) !== '1M') fail('1000000 应格式化为 1M');

// 验证思考等级列表（可关闭显示 off，强制思考不显示 off）
const effCanDisable = inst.modelThinkingEfforts({ thinking: { has_config: true, can_disable: true, default_on: true, efforts: ['low', 'medium', 'xhigh'], default_effort: 'medium' } });
if (effCanDisable.join(',') !== 'off,low,medium,xhigh') {
  fail('可关闭思考模型等级异常: ' + JSON.stringify(effCanDisable));
}
const effForced = inst.modelThinkingEfforts({ thinking: { has_config: true, can_disable: false, default_on: true, efforts: ['low', 'high', 'max'], default_effort: 'high' } });
if (effForced.join(',') !== 'low,high,max') {
  fail('强制思考模型等级异常: ' + JSON.stringify(effForced));
}
const effOffOnly = inst.modelThinkingEfforts({ thinking: { has_config: true, can_disable: true, default_on: true, efforts: [] } });
if (effOffOnly.join(',') !== 'off') {
  fail('仅开关无档位模型应显示 off: ' + JSON.stringify(effOffOnly));
}
if (inst.modelThinkingEfforts({ thinking: { has_config: false } }).length !== 0) {
  fail('无思考配置模型应返回空数组');
}

Object.keys(PAGES).forEach(function (k) {
  const orig = PAGES[k].load;
  PAGES[k].load = function () { loads.push('enter:' + k); if (orig) return orig.call(this); };
});
['loadStats', 'loadStatsAccounts', 'loadKeys', 'loadAccounts', 'loadModels', 'loadConfig', 'loadLogs', 'loadLogAccounts', 'loadCheckinDefaults'].forEach(function (m) {
  if (typeof inst[m] === 'function') inst[m] = function () { loads.push(m); };
});
inst.$nextTick = function (fn) { fn(); };

// 1) 首屏 home 进场
inst.afterLogin();
if (count('enter:home') !== 1) fail('首屏页 home 应恰好进场一次');
if (count('loadStats') !== 1) fail('home 未调用 loadStats');
if (count('loadModels') !== 1) fail('home 未调用 loadModels');

// 2) 软导航至 models / accounts / keys / logs / settings
inst.mobileNav = true;
inst.navigate('models');
if (inst.view !== 'models' || count('enter:models') !== 1 || inst.mobileNav !== false) fail('navigate(models) 异常');
inst.navigate('accounts');
if (inst.view !== 'accounts' || count('enter:accounts') !== 1) fail('navigate(accounts) 异常');
inst.navigate('keys');
if (inst.view !== 'keys' || count('enter:keys') !== 1) fail('navigate(keys) 异常');
inst.navigate('logs');
if (inst.view !== 'logs' || count('enter:logs') !== 1) fail('navigate(logs) 异常');
inst.navigate('settings');
if (inst.view !== 'settings' || count('enter:settings') !== 1) fail('navigate(settings) 异常');
if (!/设置$/.test(document.title)) fail('设置页标题未更新: ' + document.title);

// 3) 401 会话边界
const savedFetch = global.fetch;
global.fetch = async function () { return { status: 401, ok: false, json: async function () { return {}; } }; };
inst.loggedIn = true;
let threw = false;
try { await inst.api('/admin/api/stats'); } catch (e) { threw = true; }
if (!threw || inst.loggedIn !== false || Object.keys(inst.entered).length !== 0) fail('401 处理异常');

// 4) 登录端点 401 不吞错误信息
inst.entered = { accounts: Date.now() };
let loginErr = '';
global.fetch = async function () {
  return { ok: false, status: 401, json: async function () { return { error: '密码错误' }; } };
};
try { await inst.api('/admin/api/login', { method: 'POST' }); } catch (e) { loginErr = e.message; }
if (loginErr !== '密码错误' || Object.keys(inst.entered).length === 0) fail('/admin/api/login 401 异常');

// 5) 修改密钥备注调用 POST /admin/api/keys/note
let noteURL = '', noteMethod = '', noteBody = null;
global.fetch = async function (url, opts) {
  if ((opts && opts.method) === 'POST') {
    noteURL = url;
    noteMethod = opts.method;
    noteBody = JSON.parse(opts.body || '{}');
    return { ok: true, status: 200, json: async function () { return { status: 'ok' }; } };
  }
  return { ok: true, status: 200, json: async function () { return { keys: [] }; } };
};
inst.editKeyNote({ id: 'k1', note: '旧备注' });
if (!inst.keyNoteModal || inst.keyNoteForm.id !== 'k1' || inst.keyNoteForm.note !== '旧备注') fail('editKeyNote 状态异常');
inst.keyNoteForm.note = '  新备注  ';
await inst.saveKeyNote();
await new Promise(function (r) { setTimeout(r, 0); });
if (noteURL !== '/admin/api/keys/note' || noteMethod !== 'POST' || !noteBody || noteBody.id !== 'k1' || noteBody.note !== '新备注' || inst.keyNoteModal !== false) {
  fail('saveKeyNote 请求异常: ' + JSON.stringify({ noteURL, noteMethod, noteBody, open: inst.keyNoteModal }));
}

// 6) 删除密钥调用 DELETE /admin/api/keys?id=k1
loads.length = 0;
let deleted = '';
global.fetch = async function (url, opts) {
  if ((opts && opts.method) === 'DELETE') { deleted = url; return { ok: true, status: 200, json: async function () { return { status: 'deleted' }; } }; }
  return { ok: true, status: 200, json: async function () { return { keys: [] }; } };
};
inst.deleteKey({ id: 'k1', key: 'sk-x' });
if (!inst.confirmBox.open) fail('删除密钥应弹确认框');
inst.confirmBox.onOk();
await new Promise(function (r) { setTimeout(r, 0); });
if (deleted !== '/admin/api/keys?id=k1') fail('删除请求 URL 异常: ' + deleted);

// 6) 保存设置发 PUT /admin/api/config
let putMethod = '', putURL = '', putBody = null;
global.fetch = async function (url, opts) {
  putURL = url;
  putMethod = opts && opts.method;
  putBody = JSON.parse(opts && opts.body || '{}');
  return { ok: true, status: 200, json: async function () { return { host: '0.0.0.0', port: 10081 }; } };
};
inst.config = {
  host: '0.0.0.0', port: 10081,
  chat_timeout_seconds: 120, idle_timeout_seconds: 300, max_concurrency: 2,
  log_retention_days: 90, log_max_entries: 2000, default_checkin_time: '10:15',
  cors_enabled: false, cors_origins: '',
  reasoning_guard_enabled: true, reasoning_mismatch_mode: 'snap_down', reasoning_none_fallback: false,
  env_managed: { host: true }
};
await inst.saveConfig();
await new Promise(function (r) { setTimeout(r, 0); });
if (putURL !== '/admin/api/config' || putMethod !== 'PUT') fail('saveConfig 应发 PUT /admin/api/config');
if ('host' in putBody) fail('env_managed 的 host 不应被下发');
if (putBody.reasoning_mismatch_mode !== 'snap_down' || putBody.reasoning_none_fallback !== false) fail('思考等级配置未下发');

// 7) 日志详情弹窗状态、JSON 格式化与切页关闭
const jsonErr = 'upstream 429: {"code":429,"message":"rate limit"}';
const sampleLogs = [
  { id: 101, model: 'qwen4-max', status_code: 429, error_msg: jsonErr, total_tokens: 0, created_at: 1700000000 },
  { id: 102, model: 'gl/claude-sonnet', status_code: 200, error_msg: '', total_tokens: 1200, created_at: 1700000010 }
];
inst.openLogDetail(sampleLogs[0], sampleLogs, 0);
if (!inst.logDetail.open || inst.logDetail.idx !== 0 || inst.logDetail.entry.id !== 101) {
  fail('openLogDetail 未正确打开目标日志');
}
if (!inst.logErrorHasJSON) fail('含 JSON 的错误应识别 logErrorHasJSON=true');
if (inst.logErrorDisplay.indexOf('\n  "code": 429') < 0) fail('默认 pretty=true 时应展示格式化 JSON');
inst.logDetail.pretty = false;
if (inst.logErrorDisplay !== jsonErr) fail('pretty=false 时应展示原始错误文本');
inst.stepLogDetail(-1);
if (inst.logDetail.idx !== 0) fail('首条再往前切换应停在 0');
inst.stepLogDetail(1);
if (inst.logDetail.idx !== 1 || inst.logDetail.entry.id !== 102) fail('stepLogDetail(1) 应切到下一条');
inst.stepLogDetail(1);
if (inst.logDetail.idx !== 1) fail('末条再往后切换应停在末条');
inst.view = 'home';
inst.navigate('logs');
if (inst.logDetail.open) fail('切页时应关闭日志详情弹窗');
inst.openLogDetail(sampleLogs[0], sampleLogs, 0);
inst.closeLogDetail();
if (inst.logDetail.open) fail('closeLogDetail 应关闭弹窗');

global.fetch = savedFetch;
console.log('OK ' + JSON.stringify(loads));
})().catch(function (e) { console.error('FAIL: harness 异常: ' + ((e && e.stack) || e)); process.exit(1); });
`

const updateHarnessJS = `
(async function () {
const fs = require('fs');
const src = process.argv.slice(2).map(function (f) { return fs.readFileSync(f, 'utf8'); }).join('\n');
let store = {};
global.localStorage = {
  getItem: function (k) { return Object.prototype.hasOwnProperty.call(store, k) ? store[k] : null; },
  setItem: function (k, v) { store[k] = String(v); },
};
let metas = { 'app-version': 'v0.4.2', 'app-repo': 'https://github.com/EchoPing07/Qoder-2API-Go' };
global.document = {
  documentElement: { classList: { toggle: function () {} } },
  body: { dataset: { page: 'home' } },
  querySelector: function (sel) {
    const m = /^meta\[name="([^"]+)"\]$/.exec(sel);
    return m && metas[m[1]] !== undefined ? { content: metas[m[1]] } : null;
  },
  querySelectorAll: function () { return []; },
  title: 'Qoder 2API Go · 主页',
};
global.matchMedia = function () { return { matches: false, addEventListener: function () {} }; };
global.window = { addEventListener: function () {}, scrollTo: function () {} };
global.history = { state: null, replaceState: function () {}, pushState: function () {} };
global.location = { pathname: '/admin', origin: 'http://127.0.0.1:10081' };
let calls = [], reply = { ok: true, json: { tag_name: 'v0.5.0', html_url: 'https://github.com/EchoPing07/Qoder-2API-Go/releases/tag/v0.5.0' } };
global.fetch = async function (url) {
  calls.push(url);
  return { ok: reply.ok, json: async function () { return reply.json; } };
};
const api = eval(src + '\n;({ parseVer: parseVer, cmpVer: cmpVer, app: app });');
function fail(msg) { console.error('FAIL: ' + msg); process.exit(1); }

if (api.cmpVer(api.parseVer('v0.5.0'), api.parseVer('v0.4.9')) !== 1) fail('0.5.0 > 0.4.9');
if (api.cmpVer(api.parseVer('v1.0.0'), api.parseVer('v1.0.0-rc.1')) !== 1) fail('正式版应高于预发布版');
if (api.parseVer('dev') !== null) fail('dev 应返回 null');

// 1) 发现新版本
let inst = api.app();
await inst.checkUpdate();
if (calls.length !== 1 || inst.update.latest !== 'v0.5.0' || inst.update.url !== reply.json.html_url) {
  fail('首次检查更新异常: ' + JSON.stringify({ calls, update: inst.update }));
}

// 2) 命中 6h 缓存不再发请求
inst = api.app();
await inst.checkUpdate();
if (calls.length !== 1 || inst.update.latest !== 'v0.5.0') fail('命中缓存时不应重发请求且仍提示更新');

// 3) 已是最新：不提示
metas['app-version'] = 'v0.5.0';
inst = api.app();
await inst.checkUpdate();
if (inst.update.latest) fail('已是最新版本不应提示');

// 4) dev 构建：不发请求
store = {}; calls = [];
metas['app-version'] = 'dev';
inst = api.app();
await inst.checkUpdate();
if (calls.length || inst.update.latest) fail('dev 构建不应检查更新');

// 5) 请求失败（如限流）：静默且缓存
metas['app-version'] = 'v0.4.2';
reply = { ok: false, json: {} };
inst = api.app();
await inst.checkUpdate();
await inst.checkUpdate();
if (calls.length !== 1 || inst.update.latest) fail('失败应静默且被缓存: ' + JSON.stringify(calls));

// 6) 非本仓库发布链接回退
store = {}; calls = [];
reply = { ok: true, json: { tag_name: 'v0.6.0', html_url: 'https://evil.example/x' } };
inst = api.app();
await inst.checkUpdate();
if (inst.update.url !== 'https://github.com/EchoPing07/Qoder-2API-Go/releases/latest') {
  fail('非本仓库链接未回退: ' + inst.update.url);
}
console.log('OK');
})().catch(function (e) { console.error(e); process.exit(1); });
`

func TestPageLayerDoesNotShadowShell(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("未找到 node，跳过前端成员重名检查")
	}
	harness := filepath.Join(t.TempDir(), "shadow.cjs")
	if err := os.WriteFile(harness, []byte(shadowHarnessJS), 0o600); err != nil {
		t.Fatalf("写入 harness 失败: %v", err)
	}
	args := []string{harness, filepath.Join("assets", "app.js")}
	for _, p := range pages {
		args = append(args, filepath.Join("assets", "pages", p.key+".js"))
	}
	if out, err := exec.Command(node, args...).CombinedOutput(); err != nil {
		t.Fatalf("页面层成员冲突: %v\n%s", err, out)
	}
}

func TestFrontendInitialLoad(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("未找到 node，跳过前端行为测试")
	}
	if _, err := New(testVersion); err != nil {
		t.Fatalf("New() 失败: %v", err)
	}
	harness := filepath.Join(t.TempDir(), "harness.cjs")
	if err := os.WriteFile(harness, []byte(harnessJS), 0o600); err != nil {
		t.Fatalf("写入 harness 失败: %v", err)
	}
	args := []string{harness, filepath.Join("assets", "app.js")}
	for _, p := range pages {
		args = append(args, filepath.Join("assets", "pages", p.key+".js"))
	}
	if out, err := exec.Command(node, args...).CombinedOutput(); err != nil {
		t.Fatalf("前端行为测试失败: %v\n%s", err, out)
	}
}

func TestCheckUpdateBehavior(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("未找到 node，跳过版本更新检查测试")
	}
	harness := filepath.Join(t.TempDir(), "update.cjs")
	if err := os.WriteFile(harness, []byte(updateHarnessJS), 0o600); err != nil {
		t.Fatalf("写入 update harness 失败: %v", err)
	}
	args := []string{harness, filepath.Join("assets", "app.js")}
	for _, p := range pages {
		args = append(args, filepath.Join("assets", "pages", p.key+".js"))
	}
	if out, err := exec.Command(node, args...).CombinedOutput(); err != nil {
		t.Fatalf("版本更新检查测试失败: %v\n%s", err, out)
	}
}

func TestViewContainersBalanced(t *testing.T) {
	h, _ := newTestRouter(t)
	for _, p := range h.Pages() {
		doc := string(p.HTML)
		depth, viewDepths, err := scanTagBalance(doc)
		if err != nil {
			t.Errorf("%s: %v", p.Key, err)
			continue
		}
		if depth != 0 {
			t.Errorf("%s: 文档结束时标签深度 = %d，期望 0", p.Key, depth)
		}
		if len(viewDepths) != len(h.Keys()) {
			t.Errorf("%s: .view 容器数 = %d，期望 %d", p.Key, len(viewDepths), len(h.Keys()))
			continue
		}
		want := viewDepths[0]
		for i, d := range viewDepths {
			if d != want {
				t.Errorf("%s: 第 %d 个 .view 的嵌套深度 = %d，与首个（%d）不同", p.Key, i, d, want)
			}
		}
	}
}

func scanTagBalance(doc string) (int, []int, error) {
	depth := 0
	var viewDepths []int
	tracked := map[string]bool{"div": true, "section": true, "template": true}

	for i := 0; i < len(doc); {
		if strings.HasPrefix(doc[i:], "<!--") {
			end := strings.Index(doc[i+4:], "-->")
			if end < 0 {
				return depth, viewDepths, fmt.Errorf("位置 %d 起的 HTML 注释没有收尾", i)
			}
			i += 4 + end + 3
			continue
		}
		if doc[i] != '<' {
			i++
			continue
		}
		j := i + 1
		closing := false
		if j < len(doc) && doc[j] == '/' {
			closing = true
			j++
		}
		k := j
		for k < len(doc) && (doc[k] >= 'a' && doc[k] <= 'z' || doc[k] >= 'A' && doc[k] <= 'Z') {
			k++
		}
		name := strings.ToLower(doc[j:k])
		tagEnd := strings.IndexByte(doc[i:], '>')
		if tagEnd < 0 {
			i++
			continue
		}
		tag := doc[i : i+tagEnd+1]

		if tracked[name] {
			if closing {
				depth--
				if depth < 0 {
					return depth, viewDepths, fmt.Errorf("位置 %d 的 </%s> 多余", i, name)
				}
			} else {
				if name == "div" && strings.Contains(tag, `class="view"`) {
					viewDepths = append(viewDepths, depth)
				}
				depth++
			}
		}
		i += tagEnd + 1
	}
	return depth, viewDepths, nil
}
