package web

import (
	"regexp"
	"sort"
	"testing"
)

// apiPathRe matches full /admin/api/<segments> literals referenced by frontend JS.
var apiPathRe = regexp.MustCompile(`/admin/api/[a-z-]+(?:/[a-z-]+)*`)

// expectedV2Endpoints is the authoritative §10.1 REST API contract that internal/web
// calls and Wave 3 internal/admin must serve.
var expectedV2Endpoints = map[string]bool{
	"/admin/api/auth/status":             true,
	"/admin/api/login":                   true,
	"/admin/api/logout":                  true,
	"/admin/api/password":                true,
	"/admin/api/accounts":                true,
	"/admin/api/accounts/note":           true,
	"/admin/api/accounts/toggle":         true,
	"/admin/api/accounts/probe":          true,
	"/admin/api/accounts/clear-cool":     true,
	"/admin/api/accounts/checkin":        true,
	"/admin/api/accounts/checkin-setting": true,
	"/admin/api/pool/settings":           true,
	"/admin/api/pool/reset-sessions":     true,
	"/admin/api/models":                  true,
	"/admin/api/models/refresh":          true,
	"/admin/api/keys":                    true,
	"/admin/api/keys/note":               true,
	"/admin/api/logs":                    true,
	"/admin/api/stats":                   true,
	"/admin/api/config":                  true,
}

// TestFrontendAPIContractMatchesSpec verifies that:
//  1. Every /admin/api/* path called in internal/web JS belongs strictly to the §10.1 v2 contract.
//  2. Every endpoint in the §10.1 v2 contract is wired in internal/web JS.
//  3. No legacy endpoints (/admin/api/pat, switch, weight, auto, check, bare /auth) appear.
func TestFrontendAPIContractMatchesSpec(t *testing.T) {
	files := []string{"assets/app.js"}
	for _, p := range pages {
		files = append(files, "assets/pages/"+p.key+".js")
	}

	found := map[string]bool{}
	for _, f := range files {
		b, err := assetFS.ReadFile(f)
		if err != nil {
			t.Fatalf("读取 %s: %v", f, err)
		}
		for _, m := range apiPathRe.FindAllString(string(b), -1) {
			found[m] = true
		}
	}

	if len(found) == 0 {
		t.Fatal("未扫描到任何 /admin/api/* 路径")
	}

	for p := range found {
		if !expectedV2Endpoints[p] {
			t.Errorf("前端调用了未在 §10.1 契约中的 API 路径: %s", p)
		}
	}

	var missing []string
	for p := range expectedV2Endpoints {
		if !found[p] {
			missing = append(missing, p)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("§10.1 契约端点未被前端接线: %v", missing)
	}
}
