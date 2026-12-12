package client

import "context"

// Role 是角色列表项，字段与 GET /api/v1/roles 的 JSON 对应（内容本体 + 来源层与文件路径）。
type Role struct {
	Name      string         `json:"name"`
	Layer     string         `json:"layer"`
	Path      string         `json:"path"`
	Prompt    string         `json:"prompt"`
	Rules     []string       `json:"rules,omitempty"`
	Artifacts []RoleArtifact `json:"artifacts,omitempty"`
	Gates     []RoleGate     `json:"gates,omitempty"`
	Retry     RoleRetry      `json:"retry,omitempty"`
}

// RoleArtifact 是一条产物要求。
type RoleArtifact struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Required bool   `json:"required,omitempty"`
}

// RoleGate 是门禁清单里的一条命令门禁。
type RoleGate struct {
	Name     string   `json:"name"`
	Commands []string `json:"commands,omitempty"`
	Required bool     `json:"required,omitempty"`
}

// RoleRetry 是续跑策略。
type RoleRetry struct {
	MaxTurns    int    `json:"max_turns,omitempty"`
	MaxReviews  int    `json:"max_reviews,omitempty"`
	OnExhausted string `json:"on_exhausted,omitempty"`
}

// ListRoles 调用 GET /api/v1/roles，列出仓库层与个人层角色（同名个人层覆盖仓库层）。
func (c *Client) ListRoles(ctx context.Context) ([]Role, error) {
	var resp struct {
		Roles []Role `json:"roles"`
	}
	if err := c.get(ctx, "/api/v1/roles", &resp); err != nil {
		return nil, err
	}
	return resp.Roles, nil
}
