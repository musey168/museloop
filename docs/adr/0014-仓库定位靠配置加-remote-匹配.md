# 0014. 引擎怎么找到该在哪个仓库干活

## 背景

票上带的是 GitHub / GitLab 的仓库地址，但开 `git worktree` 需要节点上有该仓库的 checkout。
节点上现有多个仓库检出（`~/Desktop/Musey-Work`、`~/Desktop/museloop` 等）。

## 决定

**配置里声明仓库列表，引擎用 git remote 地址匹配票。**

```yaml
# museloop.yaml（仓库层）
repos:
  - path: ~/Desktop/Musey-Work
    name: musey-work
    default_branch: dev
  - path: ~/Desktop/museloop
    name: museloop
    default_branch: dev
```

引擎启动时读一次这些路径，记住每个 checkout 的 git remote URL 与当前分支。
派工时拿票里的仓库地址去匹配 remote：

- 匹配上 → 在那个 checkout 上 `git worktree add`
- 匹配不上 → **不派工**，把票打回并说明"节点上没有这个仓库的检出，在 `repos:` 里加一条"

## 后果

- 不做全盘自动扫描（会扫到无关仓库，是魔法）；不做每票单独配绝对路径（维护成本翻倍）。
- 票的仓库地址要与 checkout 的 remote URL 对得上：GitHub 用 `https://github.com/owner/repo` 或 SSH 形式都要能归一化后匹配。
- 节点 checkout 不在 remote 上（自行新建仓库）也能用：匹配失败但路径唯一时可退化为"路径里含仓库名"，匹配仍失败则报错，绝不猜。

## 参考

- `docs/adr/0003-隔离用-git-worktree-herdr-只做展示.md`
