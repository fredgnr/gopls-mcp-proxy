# 恢复后相同目录不再触发工具重注册

日期：2026-12-04。

## 问题与复现

用户报告的组合是 DSH Desktop `0.2.2-rc.5`、代理 `v0.8.0`、gopls `v0.23.0`，启用 `--project-routing --refresh-mode per-call --backend-lifecycle on-demand`。部分步骤返回 `unknown tool "mcp__gopls__go_diagnostics"`，下一独立步骤使用相同参数可以成功。

复现时的 `main` 为 `79a939377503179bc16e2536c3b0c8a6f01d8e01`。其 `internal/proxy/recovery.go` 与报告对应的 `v0.8.0`（`2204bbc73b0147bbab0c8739d7e8c8045493108e`）相同：恢复时，已观察目录只要声明 `listChanged` 就直接通知，不检查内容是否发生变化。

本次先保留旧代理二进制，再运行新增回归，最后修改生产代码。独立 raw 后端只在启动时读取输入，三个业务调用后分别读取目录，得到以下结果：

| 场景 | 修复前的工具目录通知 | 修复后的工具目录通知 | 完整目录 |
|---|---:|---:|---|
| `per-call + resident` | 3 | 0 | 始终相同 |
| `per-call + on-demand` | 6 | 0 | 始终相同 |

真实 gopls `v0.23.0` 也完成了修复前后对照，顺序为 A 的 `go_workspace`、B 的 `go_search`、A 的 `go_diagnostics`。每次业务调用后根据实际后端停止事件确认进程退出，再读取目录。旧代理累计通知为 **2 → 4 → 6**，修复版为 **0 → 0 → 0**。两组均提供 8 个工具，完整增强目录一致，项目识别、符号查找与诊断均成功。这个计数属于该受控序列，不能推导成任意客户端每次调用固定产生两条通知。

## DSH 的派发前身份失效

固定 DSH commit [`9c2670d3bce5275e0d1610272958121af87787bb`](https://github.com/deepseek-ai/deepseek-harness/tree/9c2670d3bce5275e0d1610272958121af87787bb) 的代码构成以下链路：

1. [`syncTools`](https://github.com/deepseek-ai/deepseek-harness/blob/9c2670d3bce5275e0d1610272958121af87787bb/packages/mcp/mcp-client/src/tools.ts) 每次成功刷新目录都创建新定义，注销旧注册并注册新定义，包括内容相同的情况。
2. [`ToolsService`](https://github.com/deepseek-ai/deepseek-harness/blob/9c2670d3bce5275e0d1610272958121af87787bb/packages/core/tools/src/index.ts) 对步骤捕获的工具集合检查 definition 和 registration 对象身份。目录刷新后，同名工具的新身份不能替代旧步骤持有的身份。
3. [`dispatchToolBody`](https://github.com/deepseek-ai/deepseek-harness/blob/9c2670d3bce5275e0d1610272958121af87787bb/packages/core/tools/src/pipeline.ts) 在工具体执行前检查可执行工具；找不到时返回 [`ToolNotFoundError / UNKNOWN_TOOL`](https://github.com/deepseek-ai/deepseek-harness/blob/9c2670d3bce5275e0d1610272958121af87787bb/packages/core/tools/src/contracts.ts)。

本次下载上述固定版本，核对文件哈希，并执行其原始同步、注册、解析和派发函数。仅模拟 Cordis 存储、SDK transport 等基础设施。结果是：同内容同步后旧步骤返回 `UNKNOWN_TOOL`，工具体未执行、上游 MCP 调用数为零；新步骤捕获工具集合后成功；没有重新同步时旧步骤也成功；真实删除后仍正确拒绝旧步骤。

这属于原始函数级确定性复现，没有启动完整 DSH Desktop，也没有在用户 macOS GUI 环境完成端到端验收。此次修改位于代理，未修改 DSH 对真实工具变化的身份隔离行为。

## 实现与保守边界

恢复现在使用与严格目录检查相同的完整分页比较，区分三种结果：

| 比较结果 | 有合法 `listChanged` 的 legacy 连接 | 无合法通知能力或现代协议 |
|---|---|---|
| 完整目录可以证明相同 | 不发送恢复合成通知 | 继续恢复 |
| 内容变化或无法证明相同 | 保留合法失效通知 | 要求重新连接 |
| I/O、取消、恢复 RPC 或响应类型失败 | 恢复失败，不发布候选后端 | 恢复失败，不发布候选后端 |

比较仅去除请求 ID 和后端代次内的分页 cursor；描述、输入/输出 schema、annotations、execution、未知字段、数字精度、缺失与 `null`、数组顺序及分页边界均参与比较。JSON 对象键顺序和空白不影响结果。分页使用新后端提供的 cursor，不重用旧进程游标。分页分布或顺序变化可能触发保守通知，即使工具集合在其他意义上等价。

不完整或冲突的历史目录不能由一次内部读取补成“客户端已看过的完整目录”。内部比较也不更新客户端基线；只有实际交付的目录响应才能更新它。所有目录检查成功后才发送恢复合成通知。

恢复快照在 map 解码前检查各层 JSON 对象的重复字段。重复字段不能在规范化时被覆盖并当作相等证据，否则可能把 `projectTools` 会拒绝的新目录误判为原目录。这里限制的是恢复证据，正常协议转发继续保留原始字节。

启用项目路由时，ledger 仍保存原生目录。`projectTools` 是一次连接内固定的纯转换，不读取当前项目路径；在目录没有重复字段的前提下，完整原生目录相等足以证明添加 `project_dir` 后的有效目录相等。集成测试另外比较实际交付给客户端的完整增强目录。

后端主动发出的目录通知仍原样转发。资源订阅的恢复和资源更新通知保持原规则。真实变更仍可触发 DSH 重注册，此修复消除的是代理后端重建产生的无变化通知，不保证任意 `UNKNOWN_TOOL` 都因此消失。业务请求不被改写或自动重放。

代价是恢复时对已完整观察的目录增加内部枚举，耗时计入既有启动与刷新预算。未观察的目录不会被预热，也没有新增配置开关。

## 回归与运行方法

`internal/proxy/recovery_directory_notifications_test.go` 覆盖四个 legacy 修订、完整契约差异、分页及新 cursor、不完整历史视图、失败传播、选择性通知、客户端基线，以及重复字段在 legacy/modern 分支的处理。原有无通知能力和现代协议的严格恢复用例继续执行。

`integration/directory_notifications_test.go` 包含：

- `TestRawRecoveryUnchangedToolsDoesNotNotify`：两种生命周期及项目路由开关、A → B → A、完整目录相同、后端退出、业务调用不重放。
- `TestRawRecoveryChangedToolsStillNotifies`：真实工具删除仍通知，排队请求保持原样，原生错误保留。
- `TestRealGoplsRecoveryUnchangedToolsDoesNotNotify`：真实 gopls 的跨项目工作区、搜索、诊断与零冗余通知；本地已在 `v0.23.0` 和 `v0.24.0` 执行。

```sh
go test -race ./cmd/... ./internal/... -count=1
go test -race ./integration -run '^TestRaw' -count=1
GOPLS_INTEGRATION=1 GOPLS_BIN=/absolute/path/to/gopls \
  GOPLS_EXPECTED_VERSION=v0.23.0 \
  go test -race ./integration \
  -run '^TestRealGoplsRecoveryUnchangedToolsDoesNotNotify$' -count=1
go vet ./...
```

新用例由现有 `./internal/...`、`^TestRaw` 和 `^TestRealGopls` CI 范围自动收录；真实后端矩阵在 Linux/macOS 使用 gopls `v0.23.0`、`v0.24.0`。
