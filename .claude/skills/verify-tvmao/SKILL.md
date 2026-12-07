---
name: verify-tvmao
description: 在喵剧（tvmao-drama）上验证一项改动或一个功能时使用：起一个临时的验证实例（sidecar + 浏览器验证模式），用 miaoju CLI 和 Playwright 驱动，留下至少三类证据，绝不触发计费生成。棘轮的 verifier 和 worker 自测都用它。
---

# verify-tvmao：真跑应用、留证据

验收看证据，不看自述。这份 skill 告诉你怎么在不碰用户数据、不花钱的前提下把喵剧跑起来、操作它、拿到证据。

## 0. 红线（先读）

- **绝不跑 `miaoju node run`、`miaoju run`、界面上的“生成”按钮**。一提交就计费且不可取消（关卡 G5），闸会拦，但你也不要试。
- **永远用临时验证实例**。`miaoju` 不设 `MIAOJU_ENDPOINT_DIR` 时连的是用户正在用的喵剧，会改到他的真实数据。
- 证据放 `.ratchet/evidence/<任务号>/`（不入库）。cleanup 时不要删它。

## 1. Launch：起验证实例

```sh
node scripts/ratchet/browser-mode.mjs > /tmp/ratchet-browser.out &   # 后台跑
```

环境：Node 22、`pnpm install` 过；Go 要 1.26。本机 Go 更老时保持 `GOTOOLCHAIN=auto`（默认值），go 会按 go.mod 自动下载 1.26，需要网络；`GOTOOLCHAIN=local` 会构建失败。

**等就绪**：启动时它先删掉旧的 `.ratchet/state/browser-mode.json`，就绪后才重新写。所以等这个文件出现即可（首次要构建 sidecar，给 3 分钟）：

```sh
for i in $(seq 180); do [ -f .ratchet/state/browser-mode.json ] && break; sleep 1; done
```

超时没出现就看 `/tmp/ratchet-browser.out` 的报错；启动失败时 browser-mode 会以非零退出码退出。就绪后 stdout 打一行 JSON 摘要（`url` 里的 token 已换成 `***`）；带 token 的完整地址和 `cliToken` 只在 state 文件里（权限 0600，不要贴进证据）：

| 字段 | 用途 |
|---|---|
| `url` | 浏览器打开的地址（带 `ratchet_port` / `ratchet_token`，前端据此连 sidecar） |
| `endpointDir` | `export MIAOJU_ENDPOINT_DIR=<它>`，之后的 `miaoju` 都连这个临时 sidecar |
| `dataDir` | 临时数据目录，退出时自动删除 |
| `pid` | browser-mode 自己的进程号，收尾时用 |

已经编译好 sidecar 时可以加 `--sidecar-bin <路径>` 省掉构建。端口 5173 被占用时用 `--web-port`。

## 2. Doctor：确认实例健康

```sh
export MIAOJU_ENDPOINT_DIR=$(python3 -c "import json;print(json.load(open('.ratchet/state/browser-mode.json'))['endpointDir'])")
(cd cli && go build -o /tmp/miaoju ./cmd/miaoju) && export MIAOJU_BIN=/tmp/miaoju   # PATH 里已有 miaoju 可跳过
"${MIAOJU_BIN:-miaoju}" project list                                   # 退出码 0 即 sidecar 可用；8 = 实例没起来
node scripts/ratchet/browser-smoke.mjs --task <任务号> --sub doctor     # 前端连上 sidecar、无页面错误
```

`verify-*.sh` 脚本认 `MIAOJU_BIN`，没设时先找 PATH，再自己构建一份到证据目录。

冒烟需要 Playwright：先按 Node 的规则从仓库和当前目录找，再找 `NODE_PATH` 里每个目录的 `playwright` 和 `node_modules/playwright`，最后找 `npm root -g`（最多等 3 秒，超时或失败就跳过；Homebrew 全局安装不用手工设 `NODE_PATH`）；都找不到时提示里会列出找过的目录（一个都没有就说明没有可查的目录）和安装命令。

冒烟打开 `/` 时前端会自动建一个默认项目，所以实例不再是空的。断言要按自己建的项目算，不要假设“实例里只有我的数据”。

## 3. Drive：怎么操作

按优先级：

1. **`miaoju` CLI**：项目、节点、连线、模型、素材。输出 JSON，最稳定。手册在 `cli/skill/`（只读参考，不要改）。
2. **sidecar REST**：`/api/v1/...`，CLI 没覆盖的接口。地址和 token 在 `.ratchet/state/browser-mode.json`。
3. **浏览器**：Playwright 打开 `url`，用于 UI-only 的行为和截图。参考 `scripts/ratchet/browser-smoke.mjs` 的写法。

每个功能的具体步骤在功能图里：先读 [features/README.md](features/README.md)，再按对应的功能文件操作。功能图沿用 pstack `create-verification-skill` 的格式，补新功能或核对漂移用 `/pstack:maintain-verification-skill`。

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

有任务书（`.ratchet/briefs/<任务号>.md`）时，收尾之后按 ratchet-report skill 写回传书并跑 `check-report`；没有任务书（临时自查）就只停实例。

## 6. 假云端：验证实例的云端

桌面端的云端（登录、模型接口）约定在 [docs/cloud-contract.md](../../../docs/cloud-contract.md)。验证时用本机假云端，不连真实云端，也不花钱。

```sh
FC_DIR=$(mktemp -d "${TMPDIR:-/tmp}/ratchet-fake-cloud.XXXXXX")   # 每次运行一个唯一目录，不用固定的 /tmp 路径
node scripts/ratchet/fake-cloud.mjs --log "${FC_DIR}/requests.log" > "${FC_DIR}/stdout.txt" &   # 后台跑
sleep 1 && cat "${FC_DIR}/stdout.txt"
# fake cloud listening on http://127.0.0.1:<端口>
# request log: <路径>
export MIAOJU_CLOUD_ORIGIN=http://127.0.0.1:<端口>   # 在起 browser-mode.mjs 之前设
```

- **不设 `MIAOJU_CLOUD_ORIGIN` 不起验证实例。** 起 `browser-mode.mjs` 之前先确认它指向本机假云端（`http://127.0.0.1:…`），设成别的地址就可能碰到真实云端。sidecar 从 `browser-mode.mjs` 继承环境变量。现状（带上游模式的代码，即 PR 46 之后）：sidecar 已经接入云端账号，设了这个变量，全新数据目录默认是**云端模式**；没设时账号接口报「未配置云端」，上游模式恒为自填。更早的代码（例如没合并 PR 46 之前的 `main`）不读这个变量，设不设都不改变 sidecar 的行为。`browser-mode.mjs` 本身不检查这个变量，所以「先设成本机假云端地址再起」靠验证者自觉。
- **云端模式下没有本地模型可选**（`miaoju model list` 返回 `[]`），所以要走建图、选模型的验证（F1 等）得先把实例切到自填模式。`scripts/ratchet/verify-f1.sh` 在建图前自己做了这件事（`scripts/lib/ratchet-upstream-mode.mjs`）：读 `GET /api/v1/settings/general` 的 `upstreamMode`，是 `cloud` 才发 `PUT /api/v1/settings/upstream-mode {"mode":"custom"}`（只写这一个设置，不建任务）；已是自填、或旧代码没有这个字段时什么都不写。结果存在证据的 `upstream-mode.json`。手工验证别的功能需要自填模式时，直接调同一个辅助脚本（`REPO` 是本仓库根目录的绝对路径，`MIAOJU_ENDPOINT_DIR` 按第 2 节设好）：`MIAOJU_ENDPOINT_DIR="$MIAOJU_ENDPOINT_DIR" node "$REPO/scripts/lib/ratchet-upstream-mode.mjs" --state "$REPO/.ratchet/state/browser-mode.json"`，输出里的 `action` 是 `switched`、`none` 或 `skipped-no-upstream-mode`。它只对 browser-mode **自己新建的临时数据目录**上的验证实例写：state 里 `ownDataDir` 必须为 true（用 `--data-dir` 指到已有目录起的实例是 false，脚本拒绝、退出码 1，F1 也随之失败，提示手工确认后自己切换，避免改到日常库）；必须设了 `MIAOJU_ENDPOINT_DIR` 且等于 state 的 `endpointDir`，端口和网页令牌取自 `.ratchet/state/browser-mode.json`；不设 `MIAOJU_ENDPOINT_DIR` 时 `miaoju` 连的是用户正在用的喵剧，辅助脚本在那种情况下也会拒绝写入。F1 跑完后会检查这个脚本的退出码、输出非空且 `action` 是认得的值，否则不建图。
- 要验证云端模式本身，就不要切；切到自填会把这个实例的模式存成「显式自填」，之后不再推断。
- 登录页自动放行，授权码一次有效，PKCE 和回调地址都校验。手工拿令牌：先 `GET /api/v1/desktop/auth/login?redirect_uri=http://127.0.0.1:<端口>/cb&state=<s>&code_challenge=<base64url(sha256(verifier))>&code_challenge_method=S256`，从 302 的 `Location` 里取 `code`，再 `POST /api/v1/desktop/auth/exchange`，body 是四个字符串字段 `code`、`state`、`redirectUri`、`codeVerifier` 的 JSON（有效示例见契约 `auth.exchange.request`，例如 `{"code":"<上一步取到的 code>","state":"<s>","redirectUri":"http://127.0.0.1:<端口>/cb","codeVerifier":"<verifier>"}`，尖括号处换成真实值；`redirectUri` 要与登录时一字不差），响应里的 `accessToken` 就是令牌。没经登录页签发的码、用过的码都返回 `CODE_INVALID`。
- 余额从 1000 起，图 10、视频 100、音频 20、对话 1。生成返回假云端自己托管的极小固定产物。视频是占位字节，不能播放。
- 故障注入有两种：请求加查询参数 `?fault=<名字>`（只对这一个请求），或者启动参数 `--fault <名字>`（对之后所有受影响的请求生效；sidecar 经 `cloud.Client` 发的请求带不了查询参数，用这个）。名字是 `insufficient_balance`、`upstream_error`、`token_expired`、`stuck`、`idempotency_in_progress`、`stream_abort`，语义见契约文档末节。要造过期令牌可以用 `--token-ttl-ms 0`。
- 请求日志（启动时打印的路径）只记时间、方法、路径、状态码、耗时、故障名，不记令牌和请求体；上传文件的下载路径是凭据，日志里是 `/tmp/up_<redacted>`。把「日志里搜不到令牌」的 grep 结果也放进证据。
- 收尾：`kill -INT` 假云端进程。证据目录保留。
- 本节只覆盖假云端本身。sidecar 接入云端之后的功能验证，写进对应功能的功能图。

## 已知边界

- 浏览器验证模式只替代了“取端口和 token”；数据目录切换、系统对话框、打开外链等壳功能测不了，这部分要在 macOS 桌面端人工看。
- 网页 token 会存在该页面的 sessionStorage（刷新后还能连上 sidecar）。它是这次临时实例的一次性凭据，不是上游 API key，实例一停就失效；但同源脚本能读到它，所以只在开发构建、只连临时实例。
- 内置 Python 运行时在验证实例里找不到，脚本节点任务会失败（sidecar 启动时有警告），F1 不受影响。
