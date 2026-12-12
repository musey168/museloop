/* museloop dashboard：原生 JS，无构建链（ADR 0006）。
   页面数据一律走既有 /api/v1/ JSON 接口，不直接读库（#126 契约）。
   时间一律按本机本地时区渲染；写操作统一反馈成功/失败与下一步。
   形态参考 LoopForge web/（MIT，只读参考，未抄代码）。 */
"use strict";

/* ---------- 基础工具 ---------- */

function h(tag, attrs, ...children) {
  const node = document.createElement(tag);
  if (attrs) {
    for (const [key, value] of Object.entries(attrs)) {
      if (value === null || value === undefined || value === false) continue;
      if (key === "class") node.className = value;
      else if (key.startsWith("on") && typeof value === "function") {
        node.addEventListener(key.slice(2), value);
      } else if (value === true) node.setAttribute(key, "");
      else node.setAttribute(key, String(value));
    }
  }
  appendChildren(node, children);
  return node;
}

function appendChildren(node, children) {
  for (const child of children) {
    if (child === null || child === undefined || child === false) continue;
    if (Array.isArray(child)) appendChildren(node, child);
    else if (child instanceof Node) node.appendChild(child);
    else node.appendChild(document.createTextNode(String(child)));
  }
}

/* fmtTime：接口给的是 UTC RFC3339 字符串，一律转成本机本地时区展示，
   带时区标注（如 GMT+8），页面上不出现裸 UTC。 */
function fmtTime(value) {
  if (!value) return "—";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return String(value);
  return date.toLocaleString("zh-CN", {
    year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", second: "2-digit",
    hour12: false, timeZoneName: "short",
  });
}

function fmtMoney(usd, cny) {
  const parts = [];
  if (typeof usd === "number") parts.push("$" + usd.toFixed(4));
  if (typeof cny === "number") parts.push("¥" + cny.toFixed(2));
  return parts.length ? parts.join(" / ") : "—";
}

function fmtCount(value) {
  return typeof value === "number" ? String(value) : "—";
}

function fmtDuration(startedAt, finishedAt) {
  if (!startedAt) return "—";
  const start = new Date(startedAt).getTime();
  const end = finishedAt ? new Date(finishedAt).getTime() : Date.now();
  if (Number.isNaN(start) || Number.isNaN(end) || end < start) return "—";
  const seconds = Math.round((end - start) / 1000);
  if (seconds < 60) return seconds + " 秒";
  if (seconds < 3600) return Math.floor(seconds / 60) + " 分 " + (seconds % 60) + " 秒";
  return Math.floor(seconds / 3600) + " 小时 " + Math.floor((seconds % 3600) / 60) + " 分";
}

/* ---------- 状态与文案字典（协议值保留英文，界面展示中文） ---------- */

const issueStatusText = {
  todo: "待办", claimed: "已认领", running: "在跑", waiting_human: "待确认",
  done: "完成", failed: "失败", closed: "已关闭",
};
const runStatusText = {
  running: "在跑", ok: "成功", failed: "失败", canceled: "已取消", stalled: "中断",
};
const inboxKindText = {
  human_gate: "人工门", verify_final: "最终验收", escalation: "升级",
};
const inboxStateText = {
  pending: "待答复", approved: "已批准", rejected: "已打回", rerun: "重跑中",
};
const decisionText = { approve: "批准", reject: "打回", rerun: "补充重跑" };
const sourceText = {
  github: "GitHub", gitlab: "GitLab", gitea: "Gitea", linear: "Linear",
  jira: "Jira", file: "文件", board: "需求板",
};
const layerText = { repo: "仓库层", personal: "个人层" };
const workspaceStateText = { active: "在用", terminal: "终态", orphaned: "无锚点" };
const workTypeText = { code: "代码", research: "调研", ops: "运维" };

function badgeFor(map, value, tone) {
  return h("span", { class: "badge" + (tone ? " " + tone : "") }, map[value] || value || "—");
}

function issueTone(status) {
  if (status === "done") return "ok";
  if (status === "failed") return "err";
  if (status === "waiting_human" || status === "claimed") return "warn";
  return "";
}

function runTone(status) {
  if (status === "ok") return "ok";
  if (status === "failed" || status === "stalled") return "err";
  if (status === "running") return "warn";
  return "";
}

/* ---------- API 客户端与统一反馈 ---------- */

async function api(path, options) {
  const resp = await fetch(path, options);
  let body = null;
  try { body = await resp.json(); } catch (err) { /* 非 JSON 响应按未知错误处理 */ }
  if (!resp.ok) {
    const detail = (body && body.error) || {};
    const error = new Error(detail.message || "请求失败（HTTP " + resp.status + "）");
    error.code = detail.code || "http_" + resp.status;
    error.next = detail.next || "查看引擎日志；或运行 musey doctor 检查引擎状态";
    throw error;
  }
  return body;
}

function postJSON(path, payload) {
  return api(path, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload || {}),
  });
}

/* showFeedback：写操作与加载错误统一在此反馈——成功给结果与下一步，
   失败给接口的 message 与 next（#126 统一错误体）。 */
function showFeedback(kind, message, next) {
  const area = document.getElementById("feedback");
  area.replaceChildren(
    h("div", { class: "feedback " + kind },
      h("div", null,
        h("strong", null, kind === "ok" ? "成功：" : "失败："), message,
        next ? h("div", { class: "feedback-next" }, "下一步：", next) : null),
      h("button", {
        type: "button", "aria-label": "关闭反馈",
        onclick: () => area.replaceChildren(),
      }, "关闭"))
  );
}

function feedbackError(err) {
  showFeedback("err", err.message, err.next);
}

/* withAction：包住一次写操作——禁用按钮防重复提交，成功/失败都走反馈条。 */
async function withAction(button, run, successText) {
  button.disabled = true;
  try {
    const result = await run();
    showFeedback("ok", successText(result), "列表已刷新；也可用对应 musey 命令复核");
    return result;
  } catch (err) {
    feedbackError(err);
    return null;
  } finally {
    button.disabled = false;
  }
}

/* ---------- 主题切换 ---------- */

function initThemeToggle() {
  const button = document.getElementById("theme-toggle");
  const sync = () => {
    const dark = document.documentElement.dataset.theme === "dark";
    button.textContent = dark ? "浅色模式" : "深色模式";
    button.setAttribute("aria-pressed", String(dark));
  };
  button.addEventListener("click", () => {
    const next = document.documentElement.dataset.theme === "dark" ? "light" : "dark";
    document.documentElement.dataset.theme = next;
    try { localStorage.setItem("musey-theme", next); } catch (err) { /* 忽略存储失败 */ }
    sync();
  });
  sync();
}

/* ---------- 路由 ---------- */

const routes = [
  { page: "overview", match: (p) => p === "/", render: renderOverview, title: "总览" },
  { page: "issues", match: (p) => p === "/issues", render: renderIssues, title: "工单列表" },
  { page: "issue-detail", match: (p) => /^\/issues\/[^/]+$/.test(p), render: renderIssueDetail, title: "工单详情" },
  { page: "runs", match: (p) => p === "/runs", render: renderRuns, title: "运行列表" },
  { page: "run-detail", match: (p) => /^\/runs\/[^/]+$/.test(p), render: renderRunDetail, title: "运行详情" },
  { page: "inbox", match: (p) => p === "/inbox", render: renderInbox, title: "收件箱" },
  { page: "costs", match: (p) => p === "/costs", render: renderCosts, title: "成本与效能" },
  { page: "workspaces", match: (p) => p === "/workspaces", render: renderWorkspaces, title: "工作区" },
  { page: "flows", match: (p) => p === "/flows", render: renderFlows, title: "流程与角色" },
  { page: "schedules", match: (p) => p === "/schedules", render: renderSchedules, title: "定时任务" },
  { page: "diagnostics", match: (p) => p === "/diagnostics", render: renderDiagnostics, title: "诊断" },
];

function navigate(path) {
  history.pushState(null, "", path);
  route();
}

function route() {
  const path = location.pathname;
  const found = routes.find((r) => r.match(path));
  document.querySelectorAll(".nav-list a").forEach((link) => {
    if (link.dataset.page === (found ? found.page : "")) link.setAttribute("aria-current", "page");
    else link.removeAttribute("aria-current");
  });
  const main = document.getElementById("page");
  if (!found) {
    document.title = "页面不存在 · museloop";
    main.replaceChildren(
      h("h1", null, "页面不存在"),
      h("p", null, "路径 ", h("code", null, path), " 没有对应页面。"),
      h("p", null, "下一步：从左侧导航进入，或回到", h("a", { href: "/" }, "总览"), "。"));
    return;
  }
  document.title = found.title + " · museloop";
  main.replaceChildren(h("p", { class: "loading" }, "加载中…"));
  Promise.resolve(found.render(main, path)).catch((err) => {
    main.replaceChildren(
      h("h1", null, found.title),
      h("div", { class: "card" },
        h("p", null, "加载失败：", err.message),
        h("p", { class: "muted" }, "下一步：", err.next || "查看引擎日志"))));
    feedbackError(err);
  });
}

function pageHeader(title, ...extra) {
  return h("header", null, h("h1", null, title), ...extra);
}

function table(headers, rows, widths) {
  const colgroup = widths ? h("colgroup", null, widths.map((w) => h("col", { style: "width:" + w }))) : null;
  return h("table", null,
    colgroup,
    h("thead", null, h("tr", null, headers.map((head) =>
      h("th", { class: head.num ? "num" : null, scope: "col" }, head.label || head)))),
    h("tbody", null, rows));
}

function emptyRow(colspan, text) {
  return h("tr", null, h("td", { colspan: String(colspan), class: "empty" }, text));
}

/* ---------- 页面：总览 ---------- */

async function renderOverview(main) {
  const [health, projects, issues, inbox] = await Promise.all([
    api("/api/v1/health"),
    api("/api/v1/projects").catch(() => ({ projects: [] })),
    api("/api/v1/issues").catch(() => ({ issues: [] })),
    api("/api/v1/inbox?state=pending").catch(() => ({ inbox: [] })),
  ]);
  const list = projects.projects || [];
  const running = list.reduce((sum, p) => sum + (p.running_count || 0), 0);
  const queued = (issues.issues || []).filter((i) => i.status === "todo").length;
  const costToday = list.reduce((sum, p) => sum + (p.cost_today_usd || 0), 0);
  const pending = (inbox.inbox || []).length;

  const stats = h("div", { class: "stat-grid" },
    statBlock("在跑", fmtCount(running)),
    statBlock("排队", fmtCount(queued)),
    statBlock("待确认", fmtCount(pending)),
    statBlock("今日成本", "$" + costToday.toFixed(4)));

  const projectRows = list.length
    ? list.map((p) => h("tr", null,
        h("td", null, h("a", { href: "/issues?project=" + encodeURIComponent(p.id) }, p.name || p.id)),
        h("td", { class: "num" }, fmtCount(p.running_count)),
        h("td", { class: "num" }, fmtCount(p.issue_count)),
        h("td", { class: "num" }, "$" + (p.cost_today_usd || 0).toFixed(4)),
        h("td", { class: "num" }, "$" + (p.budget_remaining_usd || 0).toFixed(2)),
        h("td", null, p.braked
          ? h("span", { class: "badge err", title: p.brake_reason || "" }, "已刹车")
          : badgeFor({ active: "运行中", archived: "已归档" }, p.state))))
    : [emptyRow(6, "还没有项目。下一步：运行 musey project add <标识> 注册项目，或在仓库放 museloop.yaml。")];

  main.replaceChildren(
    pageHeader("总览",
      h("p", { class: "muted" },
        "引擎状态：", badgeFor({ running: "运行中" }, health.status, health.status === "running" ? "ok" : "err"),
        "　版本 ", h("span", { class: "mono" }, health.version),
        "　上次心跳 ", fmtTime(health.last_tick))),
    stats,
    h("h2", null, "按项目"),
    table(["项目", { label: "在跑", num: true }, { label: "工单数", num: true },
      { label: "今日成本", num: true }, { label: "预算余量", num: true }, "状态"],
      projectRows, ["28%", "10%", "12%", "16%", "16%", "18%"]),
    h("div", { class: "card placeholder" },
      h("h2", null, "待接入"),
      h("p", null, "对话直启输入框（POST /api/v1/say）与全局事件流（SSE /api/v1/events）尚未接入，属后续票。"),
      h("p", null, "现在可用等价命令：", h("code", null, "musey say \"一句话需求\""), "；实时动态先看",
        h("a", { href: "/runs" }, "运行列表"), "。")));
}

function statBlock(label, value) {
  return h("div", { class: "stat" },
    h("div", { class: "stat-label" }, label),
    h("div", { class: "stat-value" }, value));
}

/* ---------- 页面：工单列表 ---------- */

async function renderIssues(main) {
  const params = new URLSearchParams(location.search);
  const filters = h("form", { class: "filters", role: "search", "aria-label": "工单筛选" },
    filterField("状态", "status", params.get("status"), issueStatusText),
    filterField("来源", "source", params.get("source"), sourceText),
    textField("项目", "project", params.get("project")),
    textField("标签", "label", params.get("label")),
    textField("搜索", "q", params.get("q"), "标题/正文关键词"),
    h("button", { type: "submit", class: "primary" }, "筛选"));
  filters.addEventListener("submit", (event) => {
    event.preventDefault();
    const query = new URLSearchParams();
    new FormData(filters).forEach((value, key) => { if (String(value).trim()) query.set(key, String(value).trim()); });
    navigate("/issues" + (query.size ? "?" + query : ""));
  });

  const query = new URLSearchParams();
  for (const key of ["status", "source", "project", "label", "q"]) {
    if (params.get(key)) query.set(key, params.get(key));
  }
  const data = await api("/api/v1/issues" + (query.size ? "?" + query : ""));
  const issues = data.issues || [];

  const rows = issues.length ? issues.map((issue) => {
    const claimBtn = h("button", { type: "button" }, issue.status === "claimed" ? "释放" : "认领");
    claimBtn.addEventListener("click", () => withAction(claimBtn, async () => {
      const action = issue.status === "claimed" ? "release" : "claim";
      const result = await postJSON("/api/v1/issues/" + encodeURIComponent(issue.id) + "/" + action);
      await renderIssues(main);
      return result;
    }, (result) => "工单 " + issue.id + " 现为「" + (issueStatusText[result.status] || result.status) + "」"));
    const dispatchBtn = h("button", { type: "button", class: "primary" }, "派工");
    dispatchBtn.addEventListener("click", () => withAction(dispatchBtn, async () => {
      const result = await postJSON("/api/v1/issues/" + encodeURIComponent(issue.id) + "/dispatch");
      await renderIssues(main);
      return result;
    }, (result) => result.dry_run
      ? "工单 " + issue.id + " 演练完成（未真派）"
      : "工单 " + issue.id + " 派工完成" + (result.result && result.result.pr_number ? "，PR #" + result.result.pr_number : "")));
    return h("tr", null,
      h("td", null, h("a", { href: "/issues/" + encodeURIComponent(issue.id) }, issue.identifier || issue.id)),
      h("td", { class: "wrap" }, issue.title),
      h("td", null, badgeFor(sourceText, issue.source)),
      h("td", null, badgeFor(issueStatusText, issue.status, issueTone(issue.status))),
      h("td", { class: "wrap" }, (issue.labels || []).join("、") || "—"),
      h("td", null, fmtTime(issue.updated_at)),
      h("td", null, h("div", { class: "btn-row" }, claimBtn, dispatchBtn)));
  }) : [emptyRow(7, "没有符合条件的工单。下一步：调整筛选，或运行 musey issue add \"标题\" 建一张票。")];

  main.replaceChildren(
    pageHeader("工单列表"),
    filters,
    table(["编号", "标题", "来源", "状态", "标签", "最后活动", "操作"],
      rows, ["10%", "28%", "9%", "9%", "12%", "18%", "14%"]));
}

function filterField(label, name, value, dict) {
  const select = h("select", { name, id: "filter-" + name },
    h("option", { value: "" }, "全部"),
    Object.entries(dict).map(([key, text]) =>
      h("option", { value: key, selected: key === value }, text)));
  return h("div", null, h("label", { for: "filter-" + name }, label), select);
}

function textField(label, name, value, placeholder) {
  return h("div", null,
    h("label", { for: "filter-" + name }, label),
    h("input", { type: "text", name, id: "filter-" + name, value: value || "", placeholder: placeholder || "" }));
}

/* ---------- 页面：工单详情 ---------- */

async function renderIssueDetail(main, path) {
  const id = decodeURIComponent(path.slice("/issues/".length));
  if (!id) {
    const data = await api("/api/v1/issues");
    const issues = data.issues || [];
    const rows = issues.length ? issues.map((issue) => h("tr", null,
      h("td", null, h("a", { href: "/issues/" + encodeURIComponent(issue.id) }, issue.identifier || issue.id)),
      h("td", { class: "wrap" }, issue.title),
      h("td", null, badgeFor(issueStatusText, issue.status, issueTone(issue.status)))))
      : [emptyRow(3, "还没有工单。下一步：到工单列表建票，或运行 musey issue add \"标题\"。")];
    main.replaceChildren(
      pageHeader("工单详情"),
      h("p", null, "从下面选一张工单查看详情，或直接访问 ", h("code", null, "/issues/{工单号}"), "。"),
      table(["编号", "标题", "状态"], rows, ["20%", "60%", "20%"]));
    return;
  }
  const [issue, runs] = await Promise.all([
    api("/api/v1/issues/" + encodeURIComponent(id)),
    api("/api/v1/runs?issue_id=" + encodeURIComponent(id)).catch(() => ({ runs: [] })),
  ]);

  const claimBtn = h("button", { type: "button" }, issue.claimed_by ? "释放认领" : "认领");
  claimBtn.addEventListener("click", () => withAction(claimBtn, async () => {
    const action = issue.claimed_by ? "release" : "claim";
    const result = await postJSON("/api/v1/issues/" + encodeURIComponent(id) + "/" + action);
    await renderIssueDetail(main, path);
    return result;
  }, (result) => "工单 " + id + " 现为「" + (issueStatusText[result.status] || result.status) + "」"));
  const dispatchBtn = h("button", { type: "button", class: "primary" }, "派工");
  dispatchBtn.addEventListener("click", () => withAction(dispatchBtn, async () => {
    const result = await postJSON("/api/v1/issues/" + encodeURIComponent(id) + "/dispatch");
    await renderIssueDetail(main, path);
    return result;
  }, (result) => "工单 " + id + (result.dry_run ? " 演练完成（未真派）" : " 派工完成")));

  const meta = [
    ["状态", badgeFor(issueStatusText, issue.status, issueTone(issue.status))],
    ["来源", badgeFor(sourceText, issue.source)],
    ["交付类型", workTypeText[issue.work_type] || issue.work_type || "—"],
    ["项目", issue.project_id || "待分配"],
    ["认领人", issue.claimed_by || "未认领"],
    ["租约到期", issue.lease_expires_at ? fmtTime(issue.lease_expires_at) : "—"],
    ["运行次数", fmtCount(issue.runs)],
    ["累计成本", fmtMoney(issue.cost_usd, issue.cost_cny)],
    ["创建时间", fmtTime(issue.created_at)],
    ["最后活动", fmtTime(issue.updated_at)],
    ["平台链接", issue.url ? h("a", { href: issue.url }, issue.url) : "—"],
  ];

  const runRows = (runs.runs || []).length ? runs.runs.map((run) => h("tr", null,
    h("td", null, h("a", { href: "/runs/" + encodeURIComponent(run.id) }, run.id)),
    h("td", null, badgeFor(runStatusText, run.status, runTone(run.status))),
    h("td", null, run.role || "—"),
    h("td", null, fmtTime(run.started_at)),
    h("td", { class: "num" }, fmtMoney(run.cost_usd, run.cost_cny))))
    : [emptyRow(5, "这张票还没有运行记录。")];

  main.replaceChildren(
    pageHeader("工单 " + (issue.identifier || issue.id),
      h("div", { class: "btn-row" }, claimBtn, dispatchBtn,
        h("a", { href: "/issues" }, "返回工单列表"))),
    h("div", { class: "card" }, h("h2", { style: "margin-top:0" }, issue.title),
      h("div", { class: "issue-body" }, issue.body || "（无正文）")),
    h("div", { class: "card" }, h("div", { class: "meta-grid" },
      meta.map(([label, value]) => h("div", null,
        h("div", { class: "meta-label" }, label),
        h("div", { class: "meta-value" }, value))))),
    h("h2", null, "运行历史"),
    table(["运行 ID", "状态", "角色", "开始时间", { label: "成本", num: true }],
      runRows, ["30%", "12%", "14%", "26%", "18%"]),
    h("div", { class: "card placeholder" },
      h("p", null, "PR 链接与工作区路径将展示在此（数据随派工产出接入，属后续票）。",
        "答复人工门请到", h("a", { href: "/inbox" }, "收件箱"), "。")));
}

/* ---------- 页面：运行列表 ---------- */

async function renderRuns(main) {
  const params = new URLSearchParams(location.search);
  const filters = h("form", { class: "filters", role: "search", "aria-label": "运行筛选" },
    filterField("状态", "status", params.get("status"), runStatusText),
    textField("工单", "issue_id", params.get("issue_id"), "如 file:1"),
    h("button", { type: "submit", class: "primary" }, "筛选"));
  filters.addEventListener("submit", (event) => {
    event.preventDefault();
    const query = new URLSearchParams();
    new FormData(filters).forEach((value, key) => { if (String(value).trim()) query.set(key, String(value).trim()); });
    navigate("/runs" + (query.size ? "?" + query : ""));
  });
  const query = new URLSearchParams();
  for (const key of ["status", "issue_id"]) if (params.get(key)) query.set(key, params.get(key));
  const data = await api("/api/v1/runs" + (query.size ? "?" + query : ""));
  const runs = data.runs || [];
  const rows = runs.length ? runs.map((run) => h("tr", null,
    h("td", null, h("a", { href: "/runs/" + encodeURIComponent(run.id) }, run.id)),
    h("td", null, h("a", { href: "/issues/" + encodeURIComponent(run.issue_id) }, run.issue_id)),
    h("td", null, badgeFor(runStatusText, run.status, runTone(run.status))),
    h("td", null, run.role || "—"),
    h("td", null, fmtDuration(run.started_at, run.finished_at)),
    h("td", { class: "num" }, fmtMoney(run.cost_usd, run.cost_cny)),
    h("td", { class: "wrap" }, run.exit_reason || "—")))
    : [emptyRow(7, "还没有运行记录。下一步：到工单列表派一张票，或运行 musey dispatch <工单号>。")];
  main.replaceChildren(
    pageHeader("运行列表"),
    filters,
    table(["运行 ID", "工单", "状态", "角色", "耗时", { label: "成本", num: true }, "失败/结束原因"],
      rows, ["18%", "12%", "9%", "11%", "12%", "16%", "22%"]));
}

/* ---------- 页面：运行详情 ---------- */

async function renderRunDetail(main, path) {
  const id = decodeURIComponent(path.slice("/runs/".length));
  if (!id) {
    const data = await api("/api/v1/runs");
    const runs = data.runs || [];
    const rows = runs.length ? runs.map((run) => h("tr", null,
      h("td", null, h("a", { href: "/runs/" + encodeURIComponent(run.id) }, run.id)),
      h("td", null, badgeFor(runStatusText, run.status, runTone(run.status))),
      h("td", null, fmtTime(run.started_at))))
      : [emptyRow(3, "还没有运行记录。下一步：先派一张票。")];
    main.replaceChildren(
      pageHeader("运行详情"),
      h("p", null, "从下面选一次运行查看详情，或直接访问 ", h("code", null, "/runs/{运行ID}"), "。"),
      table(["运行 ID", "状态", "开始时间"], rows, ["40%", "20%", "40%"]));
    return;
  }
  const run = await api("/api/v1/runs/" + encodeURIComponent(id));
  const meta = [
    ["状态", badgeFor(runStatusText, run.status, runTone(run.status))],
    ["工单", h("a", { href: "/issues/" + encodeURIComponent(run.issue_id) }, run.issue_id)],
    ["角色", run.role || "—"],
    ["模型", run.model || "—"],
    ["回合", fmtCount(run.turn_seq)],
    ["开始", fmtTime(run.started_at)],
    ["结束", run.finished_at ? fmtTime(run.finished_at) : "仍在进行"],
    ["耗时", fmtDuration(run.started_at, run.finished_at)],
    ["成本", fmtMoney(run.cost_usd, run.cost_cny)],
    ["工作区", run.workspace || "—"],
    ["结束原因", run.exit_reason || "—"],
  ];
  const events = run.events || [];
  const eventRows = events.length ? events.map((event) => h("tr", null,
    h("td", null, fmtTime(event.created_at)),
    h("td", null, h("span", { class: "badge" }, event.kind)),
    h("td", { class: "wrap" }, event.message || "—")))
    : [emptyRow(3, "这次运行还没有事件。")];
  const logs = run.logs || [];
  main.replaceChildren(
    pageHeader("运行 " + run.id,
      h("div", { class: "btn-row" },
        h("a", { href: "/issues/" + encodeURIComponent(run.issue_id) }, "跳到工单"),
        h("a", { href: "/runs" }, "返回运行列表"))),
    h("div", { class: "card" }, h("div", { class: "meta-grid" },
      meta.map(([label, value]) => h("div", null,
        h("div", { class: "meta-label" }, label),
        h("div", { class: "meta-value" }, value))))),
    h("h2", null, "工具轨迹"),
    table(["时间", "类型", "内容"], eventRows, ["24%", "14%", "62%"]),
    h("h2", null, "worker 日志"),
    logs.length ? h("pre", null, logs.join("\n")) : h("p", { class: "empty" }, "暂无日志输出。"),
    h("div", { class: "card placeholder" },
      h("p", null, "产物快照与 PR 跳转将展示在此（接口 /api/v1/artifacts 与 PR 产出属后续票）。")));
}

/* ---------- 页面：收件箱 ---------- */

async function renderInbox(main) {
  const params = new URLSearchParams(location.search);
  const filters = h("form", { class: "filters", role: "search", "aria-label": "收件箱筛选" },
    filterField("状态", "state", params.get("state") || "pending", inboxStateText),
    h("button", { type: "submit", class: "primary" }, "筛选"));
  filters.addEventListener("submit", (event) => {
    event.preventDefault();
    const state = new FormData(filters).get("state");
    navigate("/inbox" + (state ? "?state=" + encodeURIComponent(String(state)) : ""));
  });
  const state = params.get("state") || "pending";
  const data = await api("/api/v1/inbox" + (state ? "?state=" + encodeURIComponent(state) : ""));
  const items = data.inbox || [];

  const cards = items.length ? items.map((item) => {
    const noteInput = h("input", {
      type: "text", id: "note-" + item.id,
      placeholder: "补充说明（打回/重跑必填）", "aria-label": "答复说明",
    });
    const decide = (decision, button) => withAction(button, async () => {
      const note = noteInput.value.trim();
      const result = await postJSON("/api/v1/inbox/" + encodeURIComponent(item.id) + "/decide",
        { decision, note });
      await renderInbox(main);
      return result;
    }, (result) => "条目 " + item.id + " 已「" + (inboxStateText[result.state] || result.state) + "」");
    const buttons = (item.options || ["approve", "reject", "rerun"]).map((option) => {
      const button = h("button", {
        type: "button",
        class: option === "approve" ? "primary" : option === "reject" ? "danger" : null,
        "aria-label": (decisionText[option] || option) + "条目 " + item.id,
      }, decisionText[option] || option);
      button.addEventListener("click", () => decide(option, button));
      return button;
    });
    return h("div", { class: "card" },
      h("div", { class: "btn-row" },
        badgeFor(inboxKindText, item.kind, "warn"),
        badgeFor(inboxStateText, item.state),
        h("a", { href: "/issues/" + encodeURIComponent(item.issue_id) }, "工单 " + item.issue_id),
        h("span", { class: "muted" }, "入队 ", fmtTime(item.created_at)),
        item.decided_at ? h("span", { class: "muted" }, "答复 ", fmtTime(item.decided_at)) : null),
      h("p", null, item.prompt),
      item.note ? h("p", { class: "muted" }, "答复说明：", item.note) : null,
      item.state === "pending" ? h("div", { class: "btn-row" },
        h("div", { class: "field", style: "flex:1;min-width:220px" },
          h("label", { for: "note-" + item.id }, "说明"), noteInput),
        buttons) : null);
  }) : [h("div", { class: "card" },
    h("p", { class: "empty" }, "当前没有「" + (inboxStateText[state] || state || "全部") + "」的条目。"),
    h("p", { class: "muted" }, "票停在人工门、最终验收或升级时会出现在这里；等价命令 musey inbox list。"))];

  main.replaceChildren(pageHeader("收件箱"), filters, ...cards);
}

/* ---------- 页面：成本与效能 ---------- */

async function renderCosts(main) {
  const [projects, brake] = await Promise.all([
    api("/api/v1/projects"),
    api("/api/v1/costs/brake").catch(() => null),
  ]);
  const list = projects.projects || [];
  const rows = list.length ? list.map((p) => h("tr", null,
    h("td", null, p.name || p.id),
    h("td", { class: "num" }, "$" + (p.cost_today_usd || 0).toFixed(4)),
    h("td", { class: "num" }, "¥" + (p.cost_today_cny || 0).toFixed(2)),
    h("td", { class: "num" }, fmtCount(p.cost_today_tokens)),
    h("td", { class: "num" }, "$" + (p.budget_remaining_usd || 0).toFixed(2)),
    h("td", null, p.braked
      ? h("span", { class: "badge err", title: p.brake_reason || "" }, "已刹车")
      : h("span", { class: "badge ok" }, "正常"))))
    : [emptyRow(6, "还没有项目成本数据。")];

  let brakeCard = null;
  if (brake && brake.global) {
    const g = brake.global;
    brakeCard = h("div", { class: "card" },
      h("h2", { style: "margin-top:0" }, "成本刹车（UTC 结算窗口）"),
      g.braked ? h("p", null, h("span", { class: "badge err" }, "已刹车"), " ", g.reason) : null,
      g.warning ? h("p", null, h("span", { class: "badge warn" }, "预警"), " ", g.warning) : null,
      table(["窗口", { label: "已用", num: true }, { label: "上限", num: true },
        { label: "token 已用", num: true }, { label: "token 上限", num: true }],
        [["日", g.day], ["周", g.week], ["月", g.month]].map(([label, w]) => h("tr", null,
          h("td", null, label),
          h("td", { class: "num" }, "$" + (w.used_usd || 0).toFixed(4)),
          h("td", { class: "num" }, w.limit_usd ? "$" + w.limit_usd.toFixed(2) : "不限"),
          h("td", { class: "num" }, fmtCount(w.used_tokens)),
          h("td", { class: "num" }, w.limit_tokens ? fmtCount(w.limit_tokens) : "不限"))),
        ["20%", "20%", "20%", "20%", "20%"]));
  }

  main.replaceChildren(
    pageHeader("成本与效能"),
    h("h2", null, "按项目（今日）"),
    table(["项目", { label: "成本 USD", num: true }, { label: "成本 CNY", num: true },
      { label: "token", num: true }, { label: "预算余量", num: true }, "刹车"],
      rows, ["24%", "16%", "16%", "14%", "16%", "14%"]),
    brakeCard,
    h("div", { class: "card placeholder" },
      h("h2", null, "待接入"),
      h("p", null, "按模型/工单/日聚合的成本明细、单次耗时分布与 CSV / HTML / SVG 导出将展示在此",
        "（接口 /api/v1/costs 与 /api/v1/costs/report 属后续票）。"),
      h("p", null, "现在可用等价命令：", h("code", null, "musey cost report --format csv"), "。")));
}

/* ---------- 页面：工作区 ---------- */

async function renderWorkspaces(main) {
  const data = await api("/api/v1/workspaces");
  const views = data.workspaces || [];
  const rows = views.length ? views.map((view) => h("tr", null,
    h("td", null, h("a", { href: "/issues/" + encodeURIComponent(view.issue_id) }, view.identifier || view.issue_id)),
    h("td", { class: "wrap" }, view.title || "—"),
    h("td", { class: "wrap mono" }, view.path),
    h("td", null, view.branch || "—"),
    h("td", null, badgeFor(workspaceStateText, view.state)),
    h("td", null, view.exists ? h("span", { class: "badge ok" }, "在") : h("span", { class: "badge err" }, "已不在"))))
    : [emptyRow(6, "还没有工作区。派工后会为每张票建独立 worktree。")];

  const cleanBtn = h("button", { type: "button", class: "danger" }, "清理终态工作区");
  cleanBtn.addEventListener("click", async () => {
    const terminal = views.filter((v) => ["done", "failed", "closed"].includes(v.issue_status) && v.exists);
    const preview = terminal.length
      ? "将删除以下目录：\n" + terminal.map((v) => "· " + v.path).join("\n")
      : "当前没有可清理的终态工作区（只会清理 done/failed/closed 票的目录，先跑 before_remove 钩子）。";
    if (!window.confirm(preview + "\n\n确认清理？此操作不可撤销。")) return;
    await withAction(cleanBtn, async () => {
      const report = await postJSON("/api/v1/workspaces/clean");
      await renderWorkspaces(main);
      return report;
    }, (report) => "清理完成：删除 " + (report.removed || []).length + " 个，跳过 " +
      (report.skipped || []).length + " 个（跳过原因见引擎日志）");
  });

  main.replaceChildren(
    pageHeader("工作区", h("div", { class: "btn-row" }, cleanBtn)),
    table(["工单", "标题", "目录", "分支", "登记状态", "目录存在"],
      rows, ["10%", "24%", "30%", "16%", "10%", "10%"]),
    h("div", { class: "card placeholder" },
      h("p", null, "文件树预览与 diff 摘要将展示在此（接口 /api/v1/workspaces/{工单}/preview 属后续票）。",
        "等价命令：", h("code", null, "musey workspace list"), "。")));
}

/* ---------- 页面：流程与角色 ---------- */

async function renderFlows(main) {
  const data = await api("/api/v1/roles");
  const roles = data.roles || [];
  const rows = roles.length ? roles.map((role) => h("tr", null,
    h("td", null, h("details", null,
      h("summary", null, role.name),
      h("pre", null, role.prompt || "（无 prompt）"),
      (role.rules || []).length ? h("p", null, "规则：", role.rules.join("；")) : null)),
    h("td", null, badgeFor(layerText, role.layer)),
    h("td", { class: "wrap mono" }, role.path)))
    : [emptyRow(3, "还没有角色。下一步：在仓库 roles/ 或 ~/.museloop/roles/ 放角色文件（等价命令 musey role list）。")];
  main.replaceChildren(
    pageHeader("流程与角色"),
    h("h2", null, "角色清单"),
    table(["角色（点开看定义）", "来源", "文件路径"], rows, ["34%", "12%", "54%"]),
    h("div", { class: "card placeholder" },
      h("h2", null, "待接入"),
      h("p", null, "流程模板（LOOP）列表与查看定义将展示在此：每个流程的节点、门禁与角色绑定",
        "（接口 /api/v1/flows 属后续票）。"),
      h("p", null, "现在可用等价命令：", h("code", null, "musey flow list"), "。")));
}

/* ---------- 页面：定时任务 ---------- */

async function renderSchedules(main) {
  main.replaceChildren(
    pageHeader("定时任务"),
    h("div", { class: "card placeholder" },
      h("h2", null, "待接入"),
      h("p", null, "本页将展示 cron / webhook 定时任务：表达式、下次触发时间、上次结果与启停开关",
        "（接口 /api/v1/schedules 属后续票，尚未接入）。"),
      h("p", null, "现在可用等价命令：", h("code", null, "musey schedule list"), "、",
        h("code", null, "musey schedule add"), "、", h("code", null, "musey schedule rm"), "。")),
    h("div", { class: "card" },
      h("h2", { style: "margin-top:0" }, "页面预览"),
      table(["任务", "类型", "下次触发", "上次结果", "操作"],
        [emptyRow(5, "暂无定时任务数据；接入后这里按行展示每个任务。")],
        ["30%", "12%", "22%", "22%", "14%"])));
}

/* ---------- 页面：诊断 ---------- */

async function renderDiagnostics(main) {
  const health = await api("/api/v1/health");
  main.replaceChildren(
    pageHeader("诊断"),
    h("div", { class: "card" },
      h("h2", { style: "margin-top:0" }, "引擎健康探针"),
      h("div", { class: "meta-grid" },
        h("div", null, h("div", { class: "meta-label" }, "状态"),
          h("div", { class: "meta-value" }, badgeFor({ running: "运行中" }, health.status, health.status === "running" ? "ok" : "err"))),
        h("div", null, h("div", { class: "meta-label" }, "版本"),
          h("div", { class: "meta-value" }, health.version)),
        h("div", null, h("div", { class: "meta-label" }, "上次心跳"),
          h("div", { class: "meta-value" }, fmtTime(health.last_tick))))),
    h("div", { class: "card placeholder" },
      h("h2", null, "待接入"),
      h("p", null, "本页将展示 musey doctor 的完整体检输出：配置校验、凭据状态、codex 版本与登录态、",
        "git、SQLite、磁盘与内存（doctor 结果接口属后续票，尚未接入）。"),
      h("p", null, "现在可用等价命令：", h("code", null, "musey doctor"), "（加 ",
        h("code", null, "--json"), " 便于脚本消费）。")));
}

/* ---------- 启动 ---------- */

function init() {
  initThemeToggle();
  document.querySelectorAll(".nav-list a").forEach((link) => {
    link.addEventListener("click", (event) => {
      if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
      event.preventDefault();
      navigate(link.getAttribute("href"));
    });
  });
  window.addEventListener("popstate", route);
  route();
}

if (typeof document !== "undefined" && document.getElementById("page")) init();
