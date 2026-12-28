# Codex 回退握手中的连接租约标记

## 故障原因

在 `v0.10.0` 上，Codex 的 `server/discover` 失败后回退到 `initialize`。gopls 已成功协商 `2025-06-18`，但代理的恢复规则只接受空的 `extensions` 映射。只要映射里有一个键，代理就会报告 `nonempty_static_declaration`。因此即使 `codex/connection-lease` 的值是空对象，`per-call` 模式也会在向客户端交付初始化结果前断开连接。

[本地 Codex CLI 0.180.0 发出的初始化参数](../../integration/testdata/codex-0.180.0-initialize.json)中，`extensions` 的内容为 `{"codex/connection-lease":{}}`。该样本来自独立测试模块，原故障日志没有记录扩展值。

## 为什么可以恢复

Codex 在[准备协商共享连接](https://github.com/openai/codex/blob/cc8ab2ea5654c15673ca3095fee461c88429a0c3/codex-rs/codex-mcp/src/rmcp_client.rs#L1285-L1299)时就加入空标记。只有协商到 [`2026-07-28` 并启用共享](https://github.com/openai/codex/blob/cc8ab2ea5654c15673ca3095fee461c88429a0c3/codex-rs/codex-mcp/src/connection_pool.rs#L576-L591)，且[服务端也声明了租约能力](https://github.com/openai/codex/blob/cc8ab2ea5654c15673ca3095fee461c88429a0c3/codex-rs/codex-mcp/src/connection_pool.rs#L305-L343)，Codex 才会为会话打开租约。回退后的空标记不携带租约 ID，也没有需要重建的服务端租约。

- 仅在协商到 `2025-06-18` 或 `2025-11-25` 时，允许客户端在 `extensions` 中单独使用该空标记。省略字段和空映射继续有效。初始化与恢复都保留原始能力声明。
- 标记内出现任何字段、值的类型不对、混入其他扩展或服务端声明了扩展时，仍拒绝恢复。替换后端新增租约能力也会触发初始化结果不一致检查。
- 初始化 `params` 或 `result` 内有重复键时，代理报告 `duplicate_key`，避免解析时后一个空对象覆盖前一个带状态的声明。普通消息转发和现代协议的处理保持不变。
- 代理不会创建或重放 `codex/connection/open`、`codex/connection/release` 或业务工具调用。

## 验证

Linux 上使用 `codex app-server --stdio` 和独立的 Go 模块。通过 `thread/start` 新建会话，启用 `mcp_2026_07_28` 和 `mcp_connection_sharing`，通过同一线程的 `mcpServerStatus/list` 与 `mcpServer/tool/call` 验证工具。代理使用 `--refresh-mode per-call --backend-lifecycle on-demand --backend-idle-timeout 20s`。

| Codex CLI | gopls | v0.10.0 | 修复后 |
| --- | --- | --- | --- |
| 0.172.0-alpha.2 | v0.23.0 | 工具列表为空，拒绝租约标记 | 8 个工具，6 次调用成功 |
| 0.180.0 | v0.23.0 | 工具列表为空，拒绝租约标记 | 8 个工具，6 次调用成功 |
| 0.180.0 | v0.24.0 | 通过现代协议发现 8 个工具 | 8 个工具，6 次调用成功 |

gopls `v0.23.0` 走回退握手。`v0.24.0` 在本次配置下直接使用 `2026-07-28`，无需回退，作为现代协议的对照组。

使用修复后的代理读取工具列表，再等待 22 秒。日志确认后端因 `idle_timeout` 退出。依次调用 `go_workspace`、`go_search`、`go_diagnostics`，核对模块、测试符号及诊断结果。再等待 22 秒，在同一线程重复三次调用。每个组合均成功，日志中没有新的初始化恢复拒绝。

CI 中的 `TestRawOnDemandCodexConnectionLease` 使用缩短的空闲期限覆盖回退、休眠和连续唤醒。`TestRawCodexConnectionLeaseRecoveryAcrossRefreshModes` 检查两种刷新模式的原始参数和调用次数。`TestRealGoplsCodexConnectionLeaseRecovery` 用保存的握手样本连接真实 gopls，检查后端重建以及文件变化后的搜索和诊断。CI 无需运行 Codex。
