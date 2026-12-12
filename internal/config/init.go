package config

import (
	"fmt"
	"os"
	"path/filepath"
)

// FileResult 描述一份骨架文件的生成结果。
type FileResult struct {
	Path    string
	Created bool // true=新建；false=已存在，未覆盖
}

const userSkeleton = `# museloop 用户层配置：这台机器怎么跑
# 这里只放机器相关设置；凭据只写来源（环境变量名），绝不写明文密钥。

workspace:
  # 工作区根目录：每张工单在这里开一个 git worktree
  root: ~/Desktop/mwt

# 全局同时最多跑几个 agent（受本机内存约束，8GB 机器建议不超过 6）
max_concurrent_agents: 10

# 资源刹车：派工前查本机 swap 与可用内存，超阈值时本跳不派新工（阈值可改，以下为默认）
# resources:
#   swap_limit_gb: 3.5        # swap 占用超过该值（GB）就刹车
#   min_mem_free_pct: 30      # 可用内存低于该百分比就刹车

# harness 实现，当前只支持 codex
harness: codex

codex:
  # codex 可执行文件路径；已加入 PATH 就写 codex
  path: codex

# 项目注册表：项目 id -> 项目配置文件路径（也可以填仓库目录，自动读其 museloop.yaml）
# 多仓库项目：指向用户层项目目录下的项目配置文件
# 单仓库项目：指向该仓库目录即可，默认读仓库根的 museloop.yaml
projects: {}

# 凭据不写进本文件，只写来源，例如：
#   GITHUB_TOKEN  由同名环境变量提供
#   MINIMAX_API_KEY  由同名环境变量提供
`

const repoSkeleton = `# museloop 仓库层配置：这个项目怎么跑
# 本文件跟着 git 走；凭据只写来源，不写明文。
# 以下各段是待填项，按需取消注释并填写：

# 任务源：绑定 GitHub / GitLab / 文件型 / 内建需求板等
# source:
#   kind: github
#   repo: owner/name

# GitLab 任务源（公司自建 GitLab 用；GitHub 不需要这段）。
# 仓库默认从项目 default_repo / project_repos / 本机 checkout 远端推导：
# 只有 host 含 gitlab，或与本段 url 的主机一致时，才当作 GitLab，普通远端不会误判。
# project 用于补充推导不到的项目路径；token 只写环境变量名，不写明文。
# gitlab:
#   url: https://gitlab.example.com
#   token_env: GITLAB_TOKEN
#   project: group/sub/project

# 仓库定位：声明本机已有的 checkout，引擎按 git remote 匹配票上的仓库地址
# 匹配不上会把票打回并说明缺哪个远端，不猜
# repos:
#   - path: ~/Desktop/museloop
#     name: museloop
#     default_branch: dev

# 派工规则：哪些状态可做、标签过滤等
# dispatch:
#   active_states: [todo, ready]
#   query_filter: "label:agent-ready"

# 角色引用：仓库 roles/ 下的角色
# roles: [developer]

# 反应配置（#124）：七类反馈各自的节奏与上限，改完下一 tick 生效，不用重启引擎。
# 每类下可写 interval_ms（检查周期）、cooldown_ms（触发后冷却，0 关冷却）、
# max_attempts（最多触发几次续跑）、backoff_max_ms（连续失败退避封顶），单位毫秒；
# 不写的键用默认（周期 60000、冷却 300000、次数 3、退避封顶 300000）。
# 类别：label_commands / ci_failure / review_comments / bot_review / merge_conflicts / auto_merge / merge_completion
# reactions:
#   ci_failure:
#     interval_ms: 60000
#     max_attempts: 3
#   review_comments:
#     max_attempts: 2

# 人工门：需要人介入的节点
# gates: []

# 第三层命令门禁（#114）：判定依据全在这里，改这段即改判定，不用改代码。
# commands 是项目级默认清单，票面 checks/gate 覆盖它；role 取该角色 roles/<名>.yaml 的 gates 追加；
# retry_limit 是门禁失败后把原文回灌给 agent、在原线程续跑重试的次数上限：
# 不写这个键用默认 2，写 0 表示不回灌（一次判定即止）。
# gate:
#   commands:
#     - go build ./...
#     - go test ./...
#   role: developer
#   retry_limit: 2

# —— 项目层字段（单仓库项目就写在本文件；多仓库项目写用户层项目文件）——
# name: 项目显示名（可改，不影响工单/成本里的项目标识）
# description: 一句话说明
# default_repo: ~/Desktop/museloop
# workflow: default
# max_concurrent: 2          # 项目级并发上限，0 表示只受全局与资源约束
# workspace_root: ~/Desktop/mwt-museloop
# budget:
#   daily_usd: 10
#   monthly_usd: 200
#   daily_tokens: 2000000
#   monthly_tokens: 40000000
#   warn_percent: 80
`

// WriteSkeletons 生成用户层与仓库层两份配置骨架。已存在的文件不覆盖。
func WriteSkeletons(userPath, repoPath string) ([]FileResult, error) {
	results := make([]FileResult, 0, 2)
	for _, f := range []struct{ path, body string }{
		{userPath, userSkeleton},
		{repoPath, repoSkeleton},
	} {
		created, err := writeIfAbsent(f.path, f.body)
		if err != nil {
			return nil, err
		}
		results = append(results, FileResult{Path: f.path, Created: created})
	}
	return results, nil
}

func writeIfAbsent(path, body string) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, fmt.Errorf("创建目录 %s 失败：%w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		return false, fmt.Errorf("写入 %s 失败：%w", path, err)
	}
	return true, nil
}
