---
name: verify-tvmao
description: 在喵剧（tvmao-drama）上验证一项改动或一个功能时使用：起一个临时的验证实例（sidecar + 浏览器验证模式），用 miaoju CLI 和 Playwright 驱动，留下至少三类证据，绝不触发计费生成。棘轮的 verifier 和 worker 自测都用它。
---

# verify-tvmao：真跑应用、留证据

验收看证据，不看自述。这份 skill 告诉你怎么在不碰用户数据、不花钱的前提下把喵剧跑起来、操作它、拿到证据。

## 0. 红线（先读）

- **绝不跑 `miaoju node run`、`miaoju run`、界面上的“生成”按钮**。一提交就计费且不可取消，闸会拦，但你也不要试。`miaoju compliance verify` 同样不跑：它占上游配额，闸没拦它。
- **永远用临时验证实例**。`miaoju` 不设 `MIAOJU_ENDPOINT_DIR` 时连的是用户正在用的喵剧，会改到他的真实数据。
- **每一条 `miaoju` 命令都自己带 `MIAOJU_ENDPOINT_DIR=`**。变量不跨工具调用，`export` 一次之后另起一步跑的 `miaoju` 等于没设，连的就是用户的应用。下面每个例子都是照这个写的，照抄时别把前缀抹掉。
- **命令名里不要放变量。** 闸拦下任何命令名靠变量展开的调用（`pawl.py:264-265`），所以写 `/tmp/miaoju`，不写 `"${MIAOJU_BIN:-miaoju}"`。`miaoju` 的参数里也不要带 `$`（`pawl.py:267-268`），要用具体的 id。
- 证据放 `.ratchet/evidence/<任务号>/`（不入库）。cleanup 时不要删它。

## 1. Launch：起验证实例

```sh
node scripts/ratchet/browser-mode.mjs > /tmp/ratchet-browser.out &   # 后台跑
```

环境：Node 22、`pnpm install` 过；Playwright 全局装（`npm i -g playwright && npx playwright install chromium`），跑冒烟和 `verify-*.sh` 时带 `NODE_PATH="$(npm root -g)"`；Go 要 1.26。本机 Go 更老时保持 `GOTOOLCHAIN=auto`（默认值），go 会按 go.mod 自动下载 1.26，需要网络；`GOTOOLCHAIN=local` 会构建失败。

**等就绪**：启动时它先删掉旧的 `.ratchet/state/browser-mode.json`，就绪后才重新写。所以等这个文件出现即可（首次要构建 sidecar，给 3 分钟）：

```sh
for i in $(seq 180); do [ -f .ratchet/state/browser-mode.json ] && break; sleep 1; done
```

超时没出现就看 `/tmp/ratchet-browser.out` 的报错；启动失败时 browser-mode 会以非零退出码退出。就绪后 stdout 打一行 JSON 摘要（`url` 里的 token 已换成 `***`）；带 token 的完整地址和 `cliToken` 只在 state 文件里（权限 0600，不要贴进证据）：

| 字段 | 用途 |
|---|---|
| `url` | 浏览器打开的地址（带 `ratchet_port` / `ratchet_token`，前端据此连 sidecar） |
| `endpointDir` | 每条 `miaoju` 命令自己带 `MIAOJU_ENDPOINT_DIR=<它>`，这样才连这个临时 sidecar |
| `dataDir` | 临时数据目录，退出时自动删除 |
| `pid` | browser-mode 自己的进程号，收尾时用 |

已经编译好 sidecar 时可以加 `--sidecar-bin <路径>` 省掉构建。端口 5173 被占用时用 `--web-port`。

## 2. Doctor：确认实例健康

```sh
(cd cli && go build -o /tmp/miaoju ./cmd/miaoju)                        # 本仓库的 CLI，之后都用这个绝对路径
MIAOJU_ENDPOINT_DIR="$(python3 -c "import json;print(json.load(open('.ratchet/state/browser-mode.json'))['endpointDir'])")" /tmp/miaoju project list
NODE_PATH="$(npm root -g)" node scripts/ratchet/browser-smoke.mjs --task <任务号> --sub doctor
```

第二条退出码 0 即 sidecar 可用，8 = 实例没起来；第三条看前端有没有连上 sidecar、有没有页面错误。

**之后每一条 `miaoju` 都照第二条的样子写**：`MIAOJU_ENDPOINT_DIR="$(…读 state 文件…)" /tmp/miaoju <子命令>`。每次重新读 state 文件，不要把 `endpointDir` 抄成字面值留着用。

`verify-*.sh` 脚本内部自己 `export`，所以整条脚本可以一次跑完：`MIAOJU_BIN=/tmp/miaoju NODE_PATH="$(npm root -g)" bash scripts/ratchet/verify-f1.sh <任务号>`。不设 `MIAOJU_BIN` 时它先找 PATH，再自己构建一份到证据目录。

冒烟打开 `/` 时前端会自动建一个默认项目，所以实例不再是空的。断言要按自己建的项目算，不要假设“实例里只有我的数据”。

## 3. Drive：怎么操作

按优先级：

1. **`miaoju` CLI**：项目、节点、连线、模型、素材。输出 JSON，最稳定。手册在 `cli/skill/`（只读参考，不要改）。
2. **sidecar REST**：`/api/v1/...`，CLI 没覆盖的接口。地址和 token 在 `.ratchet/state/browser-mode.json`。
3. **浏览器**：Playwright 打开 `url`，用于 UI-only 的行为和截图。参考 `scripts/ratchet/browser-smoke.mjs` 的写法。

每个功能的具体步骤在功能图里：先读 [features/README.md](features/README.md)，再按对应的功能文件操作。功能图沿用 `create-verification-skill` 的格式，补新功能或核对漂移用 `/ratchet:maintain-verification-skill`。

功能图里的命令还写成 `${MIAOJU_BIN:-miaoju} <子命令>`，那个写法闸会拦，而且不带端点前缀。照抄时按第 2 节改写成 `MIAOJU_ENDPOINT_DIR="$(…)" /tmp/miaoju <子命令>`。

## 4. Evidence：至少三类

| 类别 | 例子 |
|---|---|
| 命令与退出码 | `commands.log`，每行 `<命令> exit=<码>` |
| 结构化输出 | `canvas.json`、`node get` 的 `derivedInputs` |
| 截图 / 录屏 | `smoke.png` |
| 日志 | `console.log`（浏览器 console）、sidecar stderr |
| 测试输出 | 本地检查命令的输出 |

断言要写在证据里（“断言通过：…”），不要只放截图让人猜。

同一任务跑多次冒烟时用 `--sub` 分子目录（`doctor/`、`f1/`…），否则后一次会覆盖前一次。

冒烟的 `ok` 只看页面错误（pageerror）和是否连上 sidecar。`console.log` 里的 `[error]` 行要读一遍：已知无害的有 antd `destroyOnClose` 废弃警告；其他新出现的 error 写进回传书的「未解决风险」。

截图里的视觉期望（feature map 里写的“能看到…”）脚本断言不了，要自己打开 `smoke.png` 看，并在回传书里写看到了什么。

## 5. Cleanup

结束 `browser-mode.mjs`（Ctrl-C / `kill -INT <pid>`，pid 在 state 文件里）：它会关 sidecar、关 Vite、删临时数据目录和 state 文件。证据目录保留。`/tmp/miaoju` 可以留着下次用。

是派来的 worker（手里有任务书）时，收尾之后按 Orchestrate 操作手册第 5 步写回报，`验证：` 那行写清楚跑在什么界面上、命令是什么、输出或证据在哪；协调者用 `orca_dispatch.py collect` 核它。临时自查就只停实例。

## 已知边界

- 浏览器验证模式只替代了“取端口和 token”；数据目录切换、系统对话框、打开外链等壳功能测不了，这部分要在 macOS 桌面端人工看。
- 网页 token 会存在该页面的 sessionStorage（刷新后还能连上 sidecar）。它是这次临时实例的一次性凭据，不是上游 API key，实例一停就失效；但同源脚本能读到它，所以只在开发构建、只连临时实例。
- 内置 Python 运行时在验证实例里找不到，脚本节点任务会失败（sidecar 启动时有警告），F1 不受影响。
