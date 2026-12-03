# CLAUDE.md

给在本仓库工作的 agent 会话（棘轮 Ratchet 的协调者、worker、评审）看的项目规则。Claude Code 读本文件；Codex 只读 [AGENTS.md](AGENTS.md)，pi 两份都读。AGENTS.md 指回这里，规则是同一套。人类贡献者的约定见 [CONTRIBUTING.md](CONTRIBUTING.md)，开发环境见 [docs/development.md](docs/development.md)。

## 基本约定

- 一个 PR 只做一件事；提交信息用 `<类型>(<范围>): <说明>`，类型见 CONTRIBUTING。
- 跟着周围的代码写，注释以中文为主。
- 修 bug 先写一个能复现问题的失败测试。
- PR 按 Ratchet 的 `opening-a-pr` 直接开 ready（不再开 draft）。agent 一律不合并（闸会拦）。协调者把 PR 做到可合并就停：5 项 CI 全绿、分支与 main 同步、异族评审在当前 head 通过；然后交给 James 合并。

## 本地检查（与 CI 一致，按改动路径跑）

| 改动路径 | 命令 |
|---|---|
| `server/` | `gofmt -l .`、`go vet ./...`、`go test -race ./...`（在 `server/` 下） |
| `cli/` | 同上，在 `cli/` 下 |
| `web/` | `npx tsc --noEmit`、`npx vitest run`、`npx vite build`（在 `web/` 下，先 `pnpm install --frozen-lockfile`） |
| `src-tauri/` | `cargo test --locked` |
| `scripts/` | `bash scripts/version.sh check`、`node --test scripts/lib/*.test.mjs` |

没跑的检查不要写"通过"；CI 没出结果写「CI 待核」。

## 验证（verify-tvmao）

验证改动或功能时按 `.claude/skills/verify-tvmao/SKILL.md` 做：临时验证实例 + CLI/浏览器驱动 + 至少三类证据。F1（建图与连线）可以一键跑：`scripts/ratchet/verify-f1.sh <任务号>`。

## 浏览器验证模式（取证用）

macOS 的 Tauri WebView 驱动不了，验证 UI 时走浏览器验证模式（只在开发构建生效）：

```sh
node scripts/ratchet/browser-mode.mjs            # 临时数据目录起 sidecar + Vite，打印带 ratchet_port/ratchet_token 的地址
node scripts/ratchet/browser-smoke.mjs --task T-0001   # 另开终端：打开页面、截图、记 console，证据进 .ratchet/evidence/T-0001/
```

- 冒烟脚本要用 Playwright，仓库没把它列为依赖：`npm i -g playwright && npx playwright install chromium`。全局装的包 Node 默认找不到，跑 `browser-smoke.mjs` 和 `verify-*.sh` 时要带上 `NODE_PATH="$(npm root -g)"`。
- **端点规则：worker 和子代理跑 `miaoju`，只能在同一条命令行上带着 `MIAOJU_ENDPOINT_DIR=<就绪 JSON 里的 endpointDir>` 跑，没有这个值就不跑。** 不设它的 `miaoju` 连的是 James 正在用的那个喵剧，会改到他的真实数据（`cli/internal/app/root.go` 的 `resolveEndpoint`：目录为空就用 `endpoint.DefaultDir()`）。变量不跨工具调用，`export` 一次后另起一步跑的 `miaoju` 等于没设。
- 永远用临时数据目录，不要传日常使用的数据目录给 `--data-dir`。
- 只连 sidecar 的端口和 token；数据目录、对话框等壳命令在这个模式下不可用。
- 冒烟取证不点任何生成按钮（不计费）。

## 三套 skill 不要混

| 位置 | 是什么 | 能不能改 |
|---|---|---|
| `cli/skill/` | `miaoju` CLI 手册（给外部 agent 用） | 不改，另立任务并由 James 批 |
| `seed/skills.jsonl` 等 seed 数据 | 应用内官方 Skill（sidecar 执行） | 不改，另立任务并由 James 批 |
| `.claude/skills/` | 棘轮的开发 skill | 可以通过自改进 PR 提议，James 合并 |

## 棘轮 Ratchet：按插件装，每家 agent 各自入口

Ratchet 是土豆姐（poteto）开源的 [pstack](https://github.com/cursor/plugins/tree/main/pstack)（MIT）的下游分支，补上 pstack 没有、而 James 的红线需要的那一层。它和 pstack 一样装成插件 `ratchet@ratchet-stack`，按用户装，不按项目装；仓库是 `qq788538-dotcom/ratchet-stack`（私有），装法、更新、三个 GitHub App 和分支规则都写在它的 `docs/install.md` 里。

每个会话先读自己 harness 的对照说明（插件里的 `ratchet/docs/harness/claude-code.md`、`codex.md`、`pi.md`），再读 `ratchet/docs/harness/ratchet.md`（Ratchet 在 pstack 原文之外自己加的规矩）。进入方式：

| harness | 怎么进 |
|---|---|
| Claude Code | `/ratchet:poteto-mode` |
| Codex | `$ratchet:poteto-mode` |
| pi | `/skill:poteto-mode` |

`.claude/settings.json` 里还按项目启用着 pstack 0.15.36（锁 `cursor/plugins@6b03002`）。那是旧流程留下的，本仓库的会话一律用 `/ratchet:` 开头的命令，不要用 `/pstack:`。那条启用由 James 自己卸（`settings.json` 是红线文件，agent 不改）。

| 要做的事 | 用什么 | 来源 |
|---|---|---|
| 任何要严谨的工程活（修 bug、做功能、重构、调研） | `/ratchet:poteto-mode`，它会自己选操作手册 | Ratchet |
| 协调者调度多个 worker、多个 PR | poteto-mode 的 Orchestrate 操作手册，派单用 `orca_dispatch.py`：`run` 派活、`status` 看状况、`collect` 读回报并核证据、`cleanup` 收尾 | Ratchet |
| 任务书和回报的格式 | Orchestrate 第 2 步（任务书）和第 5、6 步（回报与评审）。检查是机械的：`run` 跑 `brief_check.py`，`collect` 核对提交、PR 和 `验证：` 行 | Ratchet |
| 验证 skill 的生成与维护 | `/ratchet:create-verification-skill`、`/ratchet:maintain-verification-skill`（本仓库的产物是 `verify-tvmao`） | Ratchet |
| 把反复出现的错误变成机制、维护下面的规则表 | `/ratchet:correct` | Ratchet |
| 复盘一次运行、提出改进 | `/ratchet:reflect` | Ratchet |
| 刷一个指标 / 跑 eval | poteto-mode 的 hillclimb / eval 操作手册 | Ratchet |
| 拦计费、合并、push main、密钥、红线文件 | 闸 hook `scripts/ratchet/hooks/pawl.py` + 权限 deny | 本仓库 |
| macOS WebView 驱动不了时的取证 | 浏览器验证模式（上一节） | 本仓库 |

Ratchet 的流程和本仓库的红线冲突时，红线优先。Ratchet 的 Babysit 操作手册本来就是「做到可合并就停」，和这里一致；别的操作手册里出现「合并」「land the stack」时，一律按这里办：agent 不合并，James 合并。Cursor 专有的功能（Automations、Bugbot、cloud agent）按 harness 对照说明跳过；`control-ui`、`control-cli`、`/deslop` 按 `ratchet.md` 的「Skills that steps name and Ratchet does not ship」一节办，本仓库的替代就是 `verify-tvmao`。

- 协调者就是在 Orca 终端里正常开的一个会话，不要用 `RATCHET_ROLE=coordinator` 启动。实测：带着这个变量时，闸把 `python3 …/orca_dispatch.py` 的 `run`/`status`/`collect`/`cleanup` 全当成「主轴直接执行代码」拦下（`pawl.py:613`、`:637-641`），连改 `CLAUDE.md`、`AGENTS.md` 都拦（`pawl.py:709-725`），协调者什么也派不出去。不带这个变量时闸不认协调者身份，所以「协调者不写代码」在本仓库只是文字规则。
- 写代码的 worker 默认派给 Codex 或 pi（`run --agent codex` / `--agent pi`），Claude 这边做只读评审（`run --agent claude --read-only`）。原因：`orca_dispatch.py` 给每个 worker 的固定说明让它用 `"$RATCHET_GH"`，而闸拦下任何命令名是变量的调用（`pawl.py:264-265`）。真要派 Claude worker，任务书里必须写明两条绕法——把 `"$RATCHET_GH"` 写成 `gh`（身份包装把同一个 gh shim 放在 `PATH` 最前，两者是同一个程序），PR 正文用 `--body-file`，不要写 `--body "$(cat …)"`（`pawl.py:267-268`，身份包装也拒绝从标准输入读正文）。等 James 改闸之后这两条才能省。
- 每个 PR 要有一个不是作者、而且模型家族不同的评审（Orchestrate 第 6 步）。评审只能在当前 head 上带命令和输出才算阻断。
- 多 PR 的计划用 poteto-mode 的 multi-phase-plan 操作手册的骨架（Ratchet 不带 `check-plan.mjs`，按手册第 4 步的勾选框自己核）。一份任务书只对一个仓库的一个 PR。
- `miaoju run <节点ID>`、`miaoju node run`，以及直接向 sidecar 生成接口（`/api/v1/canvas-tasks` 等）发写请求，都是一提交就计费且不可取消，任何会话都不许跑。只读的 `miaoju run get`、`miaoju run wait` 可以用。`miaoju compliance verify <节点ID>…` 也不许跑：它把素材提交到上游做合规校验，占上游配额（`cli/internal/app/compliance.go`）。闸没拦它，只靠这条文字。

## 规则 ↔ 由什么强制执行

`/ratchet:correct` 和自改进 PR 维护这张表。只靠文字的规则要标出来，能变成 hook、lint 或测试的优先变。

| 规则 | 强制手段 |
|---|---|
| 不跑 `miaoju run <节点ID>` / `miaoju node run`、不直接打 sidecar 生成接口 | 闸 hook（`scripts/ratchet/hooks/pawl.py`）；`miaoju node run` 另有权限 deny（`miaoju run` 不加 deny，免得误拦只读的 `run get`/`run wait`） |
| 不跑 `miaoju compliance verify` | **仅文字**（候选：加进闸拦的计费子命令；实测闸现在放行它） |
| worker 和子代理跑 `miaoju` 必须在同一条命令行上带 `MIAOJU_ENDPOINT_DIR` | **仅文字**（候选：CLI 自己在带 `RATCHET_AGENT_ROLE` 时拒连桌面端） |
| 不合并 PR、不 push main、不 force push | 闸 hook + 权限 deny + main 分支保护（管理员也受限；5 项 CI 必过且分支须与 main 同步） |
| 不读写 `.env` 与密钥 | 闸 hook + 权限 deny |
| 红线文件只有 James 能改 | 闸 hook + 权限 deny |
| 协调者不写代码 | **仅文字**（协调者不带 `RATCHET_ROLE=coordinator` 启动，闸因此不认它；见上一节） |
| 任务书格式齐全（第一行是 `worker.md`、有 PR 字段） | `orca_dispatch.py run` 的 `brief_check.py` |
| worker 回报有提交、PR 和 `验证：` 行，证据可核 | `orca_dispatch.py collect`（核对提交、PR 作者是机器人、`验证：` 行带命令或路径） |
| 一个 PR 只做一件事 | **仅文字**（评审把关） |
| 修 bug 先写失败测试 | **仅文字**（评审读 diff 把关） |
| 不改 `cli/skill/`、seed 数据 | **仅文字**（候选：加进闸的受保护路径） |
