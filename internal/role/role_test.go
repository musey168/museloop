package role

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeRole(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

const fullRoleYAML = `prompt: |
  你是开发者，按工单实现功能。
rules:
  - 只改相关文件
artifacts:
  - name: change-summary
    path: SUMMARY.md
    required: true
gates:
  - name: build
    commands: ["go build ./..."]
    required: true
retry:
  max_turns: 3
  max_reviews: 2
  on_exhausted: escalate
`

// 验收②：角色内容就是提示词、规则、产物要求、门禁清单、续跑策略五项，且结构上不含工单/流程维度，
// 因此可跨工单、跨流程复用同一角色。
func TestDefinitionHasExactlyFiveFields(t *testing.T) {
	typ := reflect.TypeOf(Definition{})
	want := []string{"Prompt", "Rules", "Artifacts", "Gates", "Retry"}
	if typ.NumField() != len(want) {
		t.Fatalf("角色内容应恰好 %d 个字段，得到 %d：%v", len(want), typ.NumField(), typ)
	}
	for i, name := range want {
		if typ.Field(i).Name != name {
			t.Errorf("第 %d 个字段应为 %s，得到 %s", i, name, typ.Field(i).Name)
		}
	}

	dir := t.TempDir()
	writeRole(t, filepath.Join(dir, "developer.yaml"), fullRoleYAML)
	r, err := LoadOne(dir, "", "developer")
	if err != nil {
		t.Fatalf("加载角色失败：%v", err)
	}
	if strings.TrimSpace(r.Prompt) == "" {
		t.Error("prompt 应被加载")
	}
	if len(r.Rules) != 1 || r.Rules[0] != "只改相关文件" {
		t.Errorf("rules 应加载为 1 条，得到 %v", r.Rules)
	}
	if len(r.Artifacts) != 1 || r.Artifacts[0].Name != "change-summary" || !r.Artifacts[0].Required {
		t.Errorf("artifacts 应加载 change-summary/required，得到 %+v", r.Artifacts)
	}
	if len(r.Gates) != 1 || r.Gates[0].Name != "build" || r.Gates[0].Commands[0] != "go build ./..." {
		t.Errorf("gates 应加载 build，得到 %+v", r.Gates)
	}
	if r.Retry.MaxTurns != 3 || r.Retry.MaxReviews != 2 || r.Retry.OnExhausted != "escalate" {
		t.Errorf("retry 应加载 3/2/escalate，得到 %+v", r.Retry)
	}
}

// 验收①：仓库层与个人层同名角色，生效的是个人层，并标出层级。
func TestLoadPersonalOverridesRepo(t *testing.T) {
	repoDir := t.TempDir()
	personalDir := t.TempDir()
	writeRole(t, filepath.Join(repoDir, "developer.yaml"), "prompt: 仓库层开发者\n")
	writeRole(t, filepath.Join(personalDir, "developer.yaml"), "prompt: 个人层开发者\n")
	// 再加一个只在仓库层的角色，验证两层合并都在。
	writeRole(t, filepath.Join(repoDir, "reviewer.yaml"), "prompt: 仓库层评审\n")

	got, err := Load(repoDir, personalDir)
	if err != nil {
		t.Fatalf("加载失败：%v", err)
	}
	if len(got) != 2 {
		t.Fatalf("应合并出 2 个角色（developer、reviewer），得到 %d：%+v", len(got), got)
	}
	byName := map[string]Role{}
	for _, r := range got {
		byName[r.Name] = r
	}
	dev, ok := byName["developer"]
	if !ok {
		t.Fatal("缺少 developer")
	}
	if dev.Layer != LayerPersonal {
		t.Errorf("developer 应来自个人层，得到 %q", dev.Layer)
	}
	if strings.TrimSpace(dev.Prompt) != "个人层开发者" {
		t.Errorf("同名角色应取个人层内容，得到 %q", dev.Prompt)
	}
	if byName["reviewer"].Layer != LayerRepo {
		t.Errorf("reviewer 应来自仓库层，得到 %q", byName["reviewer"].Layer)
	}
}

// 验收③：角色文件里写 skills 字段 → 拒绝加载，错误明确说该字段由 codex 自己管。
func TestRejectSkillsField(t *testing.T) {
	dir := t.TempDir()
	writeRole(t, filepath.Join(dir, "bad.yaml"), "prompt: x\nskills:\n  - tdd\n")
	_, err := LoadOne(dir, "", "bad")
	assertCodexOwned(t, err, "skills")
}

// 验收④：写 MCP 字段与模型字段 → 同样拒绝并给出同样说明。
func TestRejectMCPField(t *testing.T) {
	dir := t.TempDir()
	writeRole(t, filepath.Join(dir, "bad.yaml"), "prompt: x\nmcp_servers:\n  - foo\n")
	_, err := LoadOne(dir, "", "bad")
	assertCodexOwned(t, err, "MCP")
}

func TestRejectModelField(t *testing.T) {
	dir := t.TempDir()
	writeRole(t, filepath.Join(dir, "bad.yaml"), "prompt: x\nmodel: gpt-5\n")
	_, err := LoadOne(dir, "", "bad")
	assertCodexOwned(t, err, "模型")
}

func assertCodexOwned(t *testing.T, err error, kind string) {
	t.Helper()
	if err == nil {
		t.Fatalf("含 %s 字段应拒绝加载", kind)
	}
	var fe *ForbiddenFieldError
	if !strings.Contains(err.Error(), "由 codex 自己管") {
		t.Errorf("错误应说明该字段由 codex 自己管，得到：%v", err)
	}
	if !strings.Contains(err.Error(), kind) {
		t.Errorf("错误应点名类别 %q，得到：%v", kind, err)
	}
	if !asForbidden(err, &fe) {
		t.Errorf("应返回 *ForbiddenFieldError，得到 %T", err)
	}
}

func asForbidden(err error, target **ForbiddenFieldError) bool {
	fe, ok := err.(*ForbiddenFieldError)
	if ok {
		*target = fe
	}
	return ok
}

// 五项之外的未知字段也要拒绝，不静默忽略。
func TestRejectUnknownField(t *testing.T) {
	dir := t.TempDir()
	writeRole(t, filepath.Join(dir, "bad.yaml"), "prompt: x\nbanana: 1\n")
	_, err := LoadOne(dir, "", "bad")
	if err == nil || !strings.Contains(err.Error(), "无法识别") {
		t.Fatalf("未知字段应被拒绝并说明无法识别，得到：%v", err)
	}
}

// 个人层优先于仓库层：同名时 LoadOne 取个人层。
func TestLoadOnePrefersPersonal(t *testing.T) {
	repoDir := t.TempDir()
	personalDir := t.TempDir()
	writeRole(t, filepath.Join(repoDir, "developer.yaml"), "prompt: 仓库\n")
	writeRole(t, filepath.Join(personalDir, "developer.yaml"), "prompt: 个人\n")
	r, err := LoadOne(repoDir, personalDir, "developer")
	if err != nil {
		t.Fatalf("加载失败：%v", err)
	}
	if r.Layer != LayerPersonal || strings.TrimSpace(r.Prompt) != "个人" {
		t.Errorf("LoadOne 应取个人层，得到 layer=%q prompt=%q", r.Layer, r.Prompt)
	}
}
