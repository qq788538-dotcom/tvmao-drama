# AGENTS.md

本仓库的项目规则在 [CLAUDE.md](CLAUDE.md)，**整份适用于你**：提交约定、本地检查表、验证办法、三套 skill 的边界、棘轮 Ratchet 的流程、规则强制表。你的 harness 不一定会自动读 `CLAUDE.md`（Codex 就不读），所以先把它读完再动手。

下面只重复不能漏的硬规则。

## 不许花钱

`miaoju run <节点ID>`、`miaoju node run`，以及直接向 sidecar 生成接口（`/api/v1/canvas-tasks` 等）发写请求，都是一提交就计费且不可取消，任何会话都不许跑。只读的 `miaoju run get`、`miaoju run wait` 可以用。`miaoju compliance verify <节点ID>…` 也不许跑：它占上游配额。界面上的「生成」按钮同样不点。

## 跑 `miaoju` 必须指到临时实例

不设 `MIAOJU_ENDPOINT_DIR` 的 `miaoju` 连的是 James 正在用的那个喵剧，会改他的真实数据。所以：**每一条 `miaoju` 命令都在它自己的命令行上带 `MIAOJU_ENDPOINT_DIR=<临时验证实例的 endpointDir>`。** 变量不跨工具调用，`export` 一次之后另起一步跑的 `miaoju` 等于没设。没有临时实例就不跑 `miaoju`，也不要启动桌面端或 sidecar 去凑一个。

## 不许改的路径

红线路径只有 James 能改，权威名单是闸里的 `PROTECTED_PATHS`（`scripts/ratchet/hooks/pawl.py`）加 `.claude/settings.json` 的 deny 列表：`.claude/settings.json` 和 `.claude/settings.local.json` 自己、`scripts/ratchet/hooks/`、`.ratchet/policy/`、`.github/workflows/`，以及预留的 `eval/holdout/`、`eval/rubrics/`（这两个目录现在还没建）。另外 `cli/skill/` 的 CLI 手册和 `seed/` 的官方 skill 数据不改，要改另立任务并由 James 批。认为红线需要改，就写进回报的未解决风险里，不要自己动手。

## 不合并、不碰 main

不合并 PR（`gh pr merge` 一律不跑），不推 `main` 或 `master`，不强推，不删分支。PR 直接开 ready，做到可合并就交给 James。

## 验证

按 `.claude/skills/verify-tvmao/SKILL.md` 做：临时验证实例 + CLI/浏览器驱动 + 至少三类证据。Codex 和 pi 不加载 `.claude/skills/`，按这个路径自己读它和 `.claude/skills/verify-tvmao/features/README.md`。
