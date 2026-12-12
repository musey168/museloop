package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeRoleFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 验收①：GET /api/v1/roles 列出角色并带上来源层，同名个人层覆盖仓库层。
func TestRoleListEndpointShowsLayer(t *testing.T) {
	repoDir := t.TempDir()
	personalDir := t.TempDir()
	writeRoleFile(t, filepath.Join(repoDir, "developer.yaml"), "prompt: 仓库层开发者\n")
	writeRoleFile(t, filepath.Join(personalDir, "developer.yaml"), "prompt: 个人层开发者\n")
	writeRoleFile(t, filepath.Join(repoDir, "reviewer.yaml"), "prompt: 仓库层评审\n")

	engine := NewEngine("test")
	engine.SetRoleDirs(repoDir, personalDir)
	ts := httptest.NewServer(engine.Handler())
	defer ts.Close()

	status, body := getJSON(t, ts.URL+"/api/v1/roles")
	if status != http.StatusOK {
		t.Fatalf("角色列表状态码 = %d，期望 200；body=%v", status, body)
	}
	raw, ok := body["roles"].([]any)
	if !ok {
		t.Fatalf("响应缺少 roles 数组：%v", body)
	}
	if len(raw) != 2 {
		t.Fatalf("应列出 2 个角色，得到 %d：%v", len(raw), raw)
	}
	byName := map[string]map[string]any{}
	for _, it := range raw {
		m := it.(map[string]any)
		byName[m["name"].(string)] = m
	}
	if byName["developer"]["layer"] != "personal" {
		t.Errorf("developer 应来自个人层(personal)，得到 %v", byName["developer"]["layer"])
	}
	if byName["developer"]["prompt"] != "个人层开发者" {
		t.Errorf("同名角色应取个人层内容，得到 %v", byName["developer"]["prompt"])
	}
	if byName["reviewer"]["layer"] != "repo" {
		t.Errorf("reviewer 应来自仓库层(repo)，得到 %v", byName["reviewer"]["layer"])
	}
}

// 角色列表只读：POST 返回 405 统一错误体。
func TestRoleListMethodNotAllowed(t *testing.T) {
	engine := NewEngine("test")
	engine.SetRoleDirs(t.TempDir(), t.TempDir())
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/roles", nil)
	engine.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST 状态码 = %d，期望 405", rec.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if e := errorField(t, body); e["code"] != "method_not_allowed" {
		t.Errorf("错误码 = %v，期望 method_not_allowed", e["code"])
	}
}

// 未注入角色目录（没走 serve 接线）时返回 503，而不是假装空列表。
func TestRoleListUnavailableWhenNotConfigured(t *testing.T) {
	engine := NewEngine("test")
	ts := httptest.NewServer(engine.Handler())
	defer ts.Close()
	status, body := getJSON(t, ts.URL+"/api/v1/roles")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("未配置角色目录状态码 = %d，期望 503；body=%v", status, body)
	}
}

// 验收③④：角色里出现 skills 字段时，接口拒绝并说明该字段由 codex 自己管。
func TestRoleListRejectsForbiddenField(t *testing.T) {
	repoDir := t.TempDir()
	writeRoleFile(t, filepath.Join(repoDir, "bad.yaml"), "prompt: x\nskills:\n  - tdd\n")
	engine := NewEngine("test")
	engine.SetRoleDirs(repoDir, "")
	ts := httptest.NewServer(engine.Handler())
	defer ts.Close()
	status, body := getJSON(t, ts.URL+"/api/v1/roles")
	if status == http.StatusOK {
		t.Fatalf("含 skills 字段应拒绝加载，得到 200：%v", body)
	}
	if e := errorField(t, body); !strings.Contains(e["message"].(string), "由 codex 自己管") {
		t.Errorf("错误信息应说明该字段由 codex 自己管，得到：%v", e["message"])
	}
}
