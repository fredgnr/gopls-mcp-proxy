# Codex 回退握手中的连接租约标记

本文保留连接租约空标记的故障分析和原修复验证记录。当前实现已将客户端专用规则推广为[未被对端声明支持的 extensions 恢复规则](unnegotiated-extensions-recovery.md)；下面的 Codex CLI 实测来自原修复，不代表通用规则这轮修改重新进行了同样的实测。

## 故障原因

在 `v0.10.0` 上，Codex 的 `server/discover` 失败后回退到 `initialize`。gopls 已成功协商 `2025-06-18`，但代理的恢复规则只接受空的 `extensions` 映射。只要映射里有一个键，代理就会报告 `nonempty_static_declaration`。因此即使 `codex/connection-lease` 的值是空对象，`per-call` 模式也会在向客户端交付初始化结果前断开连接。

[本地 Codex CLI 0.180.0 发出的初始化参数](../../integration/testdata/codex-0.180.0-initialize.json)中，`extensions` 的内容为 `{"codex/connection-lease":{}}`。该样本来自独立测试模块，原故障日志没有记录扩展值。

## 原修复的依据

Codex 在[准备协商共享连接](https://github.com/openai/codex/blob/cc8ab2ea5654c15673ca3095fee461c88429a0c3/codex-rs/codex-mcp/src/rmcp_client.rs#L1285-L1299)时就加入空标记。只有协商到 [`2026-07-28` 并启用共享](https://github.com/openai/codex/blob/cc8ab2ea5654c15673ca3095fee461c88429a0c3/codex-rs/codex-mcp/src/connection_pool.rs#L576-L591)，且[服务端也声明了租约能力](https://github.com/openai/codex/blob/cc8ab2ea5654c15673ca3095fee461c88429a0c3/codex-rs/codex-mcp/src/connection_pool.rs#L305-L343)，Codex 才会为会话打开租约。回退后的空标记不携带租约 ID，也没有需要重建的服务端租约。

最初的修复只允许协商到 `2025-06-18` 或 `2025-11-25` 的客户端单独声明这个空标记；非空设置、其他扩展、服务端扩展均未放行。这解决了当时的 Codex 回退故障，但需要为新 agent 逐项增加规则。

## 当前恢复边界

当前规则覆盖代理已支持的四个旧版初始化 profile：`2024-11-05`、`2025-03-26`、`2025-06-18`、`2025-11-25`。只要 `extensions` 容器和每个扩展设置都是对象，且客户端、服务端没有共同声明的扩展名称，就允许按既有流程恢复。扩展可以有非空设置、可以有多个名称，也可以只由服务端声明；代理原样保留这些内容，不解释设置。

双方同时声明 `codex/connection-lease` 或其他同名扩展时，仍保守拒绝恢复，诊断为 `unsupported_extension_recovery`。同名只说明需要该扩展自己的协商与恢复规则，不能据此认定租约已经打开，也不能假定重放初始化足以恢复租约。

初始化 `params` 或 `result` 内有重复键时，代理继续报告 `duplicate_key`，避免后一个空对象掩盖前一个声明。替换后端新增租约能力或改变其他初始化信息，仍须通过完整初始化一致性检查。代理不会创建或重放 `codex/connection/open`、`codex/connection/release` 或业务工具调用。

## 原修复验证记录

本节是推广通用扩展规则之前的验证记录，不是本轮修改的运行结果。

当时在 Linux 上使用 `codex app-server --stdio` 和独立的 Go 模块。通过 `thread/start` 新建会话，启用 `mcp_2026_07_28` 和 `mcp_connection_sharing`，通过同一线程的 `mcpServerStatus/list` 与 `mcpServer/tool/call` 验证工具。代理使用 `--refresh-mode per-call --backend-lifecycle on-demand --backend-idle-timeout 20s`。

| Codex CLI | gopls | v0.10.0 | 原修复后 |
| --- | --- | --- | --- |
| 0.172.0-alpha.2 | v0.23.0 | 工具列表为空，拒绝租约标记 | 8 个工具，6 次调用成功 |
| 0.180.0 | v0.23.0 | 工具列表为空，拒绝租约标记 | 8 个工具，6 次调用成功 |
| 0.180.0 | v0.24.0 | 通过现代协议发现 8 个工具 | 8 个工具，6 次调用成功 |

gopls `v0.23.0` 走回退握手。`v0.24.0` 在当时的配置下直接使用 `2026-07-28`，无需回退，作为现代协议的对照组。

使用原修复后的代理读取工具列表，再等待 22 秒。日志确认后端因 `idle_timeout` 退出。依次调用 `go_workspace`、`go_search`、`go_diagnostics`，核对模块、测试符号及诊断结果。再等待 22 秒，在同一线程重复三次调用。每个组合均成功，日志中没有新的初始化恢复拒绝。

原修复加入的 `TestRawOnDemandCodexConnectionLease` 使用缩短的空闲期限覆盖回退、休眠和连续唤醒。`TestRawCodexConnectionLeaseRecoveryAcrossRefreshModes` 检查两种刷新模式的原始参数和调用次数。`TestRealGoplsCodexConnectionLeaseRecovery` 用保存的握手样本连接真实 gopls，检查后端重建以及文件变化后的搜索和诊断。这些测试继续作为回归用例；CI 无需运行 Codex，使用握手样本的测试也不等同于真实 Codex CLI 验收。
