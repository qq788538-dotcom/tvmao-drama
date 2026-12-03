# .ratchet/

棘轮 Ratchet 的工作目录。

| 路径 | 内容 | 入库 | 谁能改 |
|---|---|---|---|
| `policy/` | 旧版的 G1–G6 关卡、批准记录、预算；新流程不再用，留着不动 | 是 | 只有 James（闸拦截 agent） |
| `state/` | notes.md、decisions.tsv、events.jsonl | 否 | 协调者、闸、脚本 |
| `evidence/<任务号>/` | 验收证据 | 否 | worker、评审 |
| `local/` | 本机启动器配置 | 否 | 只有 James |

任务书和回报不再放这里：格式见 Ratchet 的 Orchestrate 操作手册，派单台账、任务书副本和回报由 `orca_dispatch.py` 存在 `~/.local/state/ratchet/orca-dispatch/`（不在仓库里）。
