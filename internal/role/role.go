// Package role 负责加载角色定义：仓库层 + 个人层两层查找，同名个人层覆盖仓库层（ADR 0010）。
// 角色内容恰好五项：提示词、规则、产物要求、门禁清单、续跑策略。
// 角色文件里出现 skills、MCP、模型三类字段一律拒绝加载，并说明该字段由 codex 自己管（ADR 0009），
// 不静默忽略。
package role

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Layer 标识角色来自哪一层。
type Layer string

const (
	LayerRepo     Layer = "repo"     // 仓库层：<仓库>/roles
	LayerPersonal Layer = "personal" // 个人层：~/.museloop/roles
)

// RetryPolicy 是续跑策略：只定义并校验形状，真正消费在 #115/#123。
type RetryPolicy struct {
	MaxTurns    int    `json:"max_turns,omitempty" yaml:"max_turns,omitempty"`       // 续跑回合上限
	MaxReviews  int    `json:"max_reviews,omitempty" yaml:"max_reviews,omitempty"`   // 评审重试上限
	OnExhausted string `json:"on_exhausted,omitempty" yaml:"on_exhausted,omitempty"` // 用尽后的动作：escalate / fail
}

// Artifact 是一条产物要求。
type Artifact struct {
	Name     string `json:"name" yaml:"name"`
	Path     string `json:"path" yaml:"path"`
	Required bool   `json:"required,omitempty" yaml:"required,omitempty"`
}

// Gate 是门禁清单里的一条命令门禁。
type Gate struct {
	Name     string   `json:"name" yaml:"name"`
	Commands []string `json:"commands,omitempty" yaml:"commands,omitempty"`
	Required bool     `json:"required,omitempty" yaml:"required,omitempty"`
}

// Definition 是角色内容本体，恰好五项：提示词、规则、产物要求、门禁清单、续跑策略。
// 它不含工单、流程、项目等维度，因此同一个角色可跨工单、跨流程引用。
type Definition struct {
	Prompt    string      `json:"prompt" yaml:"prompt"`
	Rules     []string    `json:"rules,omitempty" yaml:"rules,omitempty"`
	Artifacts []Artifact  `json:"artifacts,omitempty" yaml:"artifacts,omitempty"`
	Gates     []Gate      `json:"gates,omitempty" yaml:"gates,omitempty"`
	Retry     RetryPolicy `json:"retry,omitempty" yaml:"retry,omitempty"`
}

// Role 是加载后的角色：内容本体 + 来源元数据（名字、层级、文件路径）。
type Role struct {
	Name  string `json:"name"`
	Layer Layer  `json:"layer"`
	Path  string `json:"path"`

	Definition
}

// ForbiddenFieldError 表示角色里出现 skills/MCP/模型字段，直接拒绝（ADR 0009）。
type ForbiddenFieldError struct {
	Name  string
	Field string
	Kind  string
}

func (e *ForbiddenFieldError) Error() string {
	return fmt.Sprintf("角色 %q 含有字段 %q：该字段由 codex 自己管，museloop 不管理 skills、MCP、模型（ADR 0009）", e.Name, e.Field)
}

// UnknownFieldError 表示角色里有五项之外的未知字段，拒绝加载、不静默忽略。
type UnknownFieldError struct {
	Name  string
	Field string
}

func (e *UnknownFieldError) Error() string {
	return fmt.Sprintf("角色 %q 含有无法识别的字段 %q；角色只支持 prompt、rules、artifacts、gates、retry 五项", e.Name, e.Field)
}

// NotFoundError 表示按名字找不到角色文件。
type NotFoundError struct {
	Name string
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("未找到角色 %q：查过个人层与仓库层的 roles 目录", e.Name)
}

// allowedTopKeys 是角色文件允许出现的五项顶层键。
var allowedTopKeys = map[string]bool{
	"prompt": true, "rules": true, "artifacts": true, "gates": true, "retry": true,
}

// Load 先读仓库层再读个人层，同名个人层覆盖仓库层，返回按名字排序的角色列表（ADR 0010）。
// 任一角色文件非法即返回错误，不跳过、不静默忽略。
func Load(repoDir, personalDir string) ([]Role, error) {
	repoRoles, err := LoadDir(repoDir, LayerRepo)
	if err != nil {
		return nil, err
	}
	personalRoles, err := LoadDir(personalDir, LayerPersonal)
	if err != nil {
		return nil, err
	}
	merged := make(map[string]Role, len(repoRoles)+len(personalRoles))
	for _, r := range repoRoles {
		merged[r.Name] = r
	}
	for _, r := range personalRoles {
		merged[r.Name] = r // 个人层覆盖同名仓库层
	}
	out := make([]Role, 0, len(merged))
	for _, r := range merged {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// LoadDir 读取某个目录下所有角色文件（*.yaml / *.yml，不递归），用文件名（去扩展名）作角色名。
// 目录不存在视为空（与配置文件不存在一致）。
func LoadDir(dir string, layer Layer) ([]Role, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取角色目录 %s 失败：%w", dir, err)
	}
	var out []Role
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(ent.Name()))
		if ext != ".yaml" && ext != ".yml" {
			continue
		}
		name := strings.TrimSuffix(ent.Name(), filepath.Ext(ent.Name()))
		r, err := loadFile(name, filepath.Join(dir, ent.Name()), layer)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// LoadOne 按名字加载单个角色，个人层优先于仓库层；找不到返回 *NotFoundError。
func LoadOne(repoDir, personalDir, name string) (Role, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Role{}, fmt.Errorf("缺少角色名")
	}
	if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return Role{}, fmt.Errorf("角色名不合法：%q", name)
	}
	for _, layer := range []struct {
		dir   string
		layer Layer
	}{
		{personalDir, LayerPersonal},
		{repoDir, LayerRepo},
	} {
		path, ok := findRoleFile(layer.dir, name)
		if !ok {
			continue
		}
		return loadFile(name, path, layer.layer)
	}
	return Role{}, &NotFoundError{Name: name}
}

// findRoleFile 在目录里找 <name>.yaml 或 <name>.yml。
func findRoleFile(dir, name string) (string, bool) {
	if strings.TrimSpace(dir) == "" {
		return "", false
	}
	for _, ext := range []string{".yaml", ".yml"} {
		p := filepath.Join(dir, name+ext)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, true
		}
	}
	return "", false
}

// loadFile 读取并解析一个角色文件。
func loadFile(name, path string, layer Layer) (Role, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return Role{}, fmt.Errorf("读取角色文件 %s 失败：%w", path, err)
	}
	def, err := parseDefinition(name, body)
	if err != nil {
		return Role{}, err
	}
	return Role{Name: name, Layer: layer, Path: path, Definition: def}, nil
}

// parseDefinition 严格解析角色文件：先按顶层键分类（拒绝 skills/MCP/模型与未知字段），
// 再按 KnownFields 严格解码到 Definition（拒绝嵌套的未知字段），最后校验提示词非空。
func parseDefinition(name string, body []byte) (Definition, error) {
	var top map[string]any
	if err := yaml.Unmarshal(body, &top); err != nil {
		return Definition{}, fmt.Errorf("角色 %q 不是合法的 YAML：%w", name, err)
	}
	if len(top) == 0 {
		return Definition{}, fmt.Errorf("角色 %q 文件为空或缺少五项内容", name)
	}
	for key := range top {
		if kind, ok := forbiddenField(key); ok {
			return Definition{}, &ForbiddenFieldError{Name: name, Field: key, Kind: kind}
		}
		if !allowedTopKeys[key] {
			return Definition{}, &UnknownFieldError{Name: name, Field: key}
		}
	}
	dec := yaml.NewDecoder(bytes.NewReader(body))
	dec.KnownFields(true)
	var def Definition
	if err := dec.Decode(&def); err != nil {
		return Definition{}, fmt.Errorf("角色 %q 字段结构不对：%w", name, err)
	}
	if strings.TrimSpace(def.Prompt) == "" {
		return Definition{}, fmt.Errorf("角色 %q 缺少 prompt（提示词不能为空）", name)
	}
	return def, nil
}

// forbiddenField 判断某个顶层键是否属于 codex 自管的 skills / MCP / 模型三类字段。
// 归一化大小写、下划线、连字符后比较，兼容 skills / mcp_servers / mcpServers / model 等写法。
func forbiddenField(key string) (string, bool) {
	switch normalizeKey(key) {
	case "skill", "skills":
		return "skills", true
	case "mcp", "mcps", "mcpserver", "mcpservers":
		return "MCP", true
	case "model", "models":
		return "模型", true
	}
	return "", false
}

func normalizeKey(k string) string {
	k = strings.ToLower(strings.TrimSpace(k))
	k = strings.ReplaceAll(k, "_", "")
	k = strings.ReplaceAll(k, "-", "")
	return k
}
