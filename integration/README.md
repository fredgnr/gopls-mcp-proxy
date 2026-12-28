# 原始协议与进程集成验收

`raw_proxy_test.go` 通过实际 CLI 子进程、独立换行 JSON 客户端和
`internal/testbackend` 验证代理行为。夹具不导入生产 `wire` / `protocol`，也不使用
MCP SDK。每次启动只读取一次输入清单，之后查询仅返回内存快照；输入读取次数、
随机 boot ID、真实 PID、原始接收帧和业务执行记录写到监测树之外。

先用 `TestRawFixtureNeverRefreshesItself` 自证：同进程在磁盘 A→B 后仍返回 A，
新进程才返回 B。代理刷新测试随后关联同一 proxy PID、不同 helper boot/PID、
新快照和独立执行记录。默认关闭 watcher、把轮询间隔设为 1h，确保大部分刷新
用例必须由派发前内容校验发现变化；轮询和 watcher 各有独立用例。

运行：

```sh
go test -race ./integration -run TestRaw -count=1 -v
GOPLS_INTEGRATION=1 GOPLS_BIN=/absolute/path/to/gopls \
  go test -race ./integration -run TestRealGoplsTwoProtobufUpgrades -count=1 -v
```

`-race` 构建标记同时用于实际 proxy 二进制，避免仅检测测试客户端。
夹具使用 `GORACE=atexit_sleep_ms=0`，保留竞争检测并避免每次替换附加 1s 退出等待。
测试清理检查子进程 stderr 中的竞争报告。设置 `PROXY_TEST_EVIDENCE_DIR` 后，
测试会保留每例的独立原始双向 transcript、执行记录和 proxy stderr，供 CI 上传。
100 轮刷新与固定 seed 混合故障用例在普通 CI 执行，
`-short` 时明确跳过；必需夹具其余用例不因缺少 gopls 而跳过。

## 当前用例覆盖

下表是实际断言范围，不将一个通过的测试扩展成整个设计 VAL 已完成。

| 用例 | 对应设计编号 | 实际断言 |
|---|---|---|
| RawFixtureNeverRefreshesItself | FIX-001 | 同 PID 不自刷新，读取次数固定，新 PID 才读取新内容 |
| RawProxyRefreshEachRevision | INPUT-001/002/005/007/011、GEN-001、MCP-001/005 子断言 | 四个 legacy 与 2026-07-28 分别测试 `.go` 和四类依赖文件连续两次变化；等长并恢复 mtime；现代无 initialize；任意依赖字节可通过 |
| RawProxyPayloadIdentity、FrameLimitTerminatesWithoutPartialDispatch | FIX-002、RAW-001/002/003/005、ID-001 子断言 | 未知正文、顶层字段、metadata、复杂 schema、上游错误、工具错误、大整数和字符串/数字 ID 原样；262KB 内容完整通过；超限帧关闭且不部分派发 |
| RawProxyArgvAndEnvironment、ExternalWatchRootKeepsCWD | CLI-001/002/003、INPUT-006 子断言 | 空 argv、Unicode、空格、字面 shell 字符及后端 help/version 保留；额外监测根不改变 cwd/env |
| RawProxyNeverReplaysDispatchedBusiness、DispatchedBatchNeverReplayed | NOREPLAY-001/002/004、RAW-004 子断言 | 已记录执行的阻塞、崩溃、半帧退出均不重放；副作用诊断如实反映派发状态；已写 batch 崩溃后所有请求成员不重放 |
| RawProxyWriteToolReportsSideEffects | ERROR-003 | 写入已执行、响应已收到，输入变化后明确失败；不提供安全重试承诺 |
| RawProxyReverseRootsAcrossRefresh | MCP-002、ID-002 子断言 | roots 来自真实客户端；不同后端重复的 reverse ID 映射到不同前端 ID |
| RawProxyLegacyBatch、AllQueuedBatchMembersCancelled | MCP-004、CANCEL-001 子断言 | 2025-03-26 混合请求/通知 batch 保留分组，全部排队成员取消后不发空数组、不执行 |
| RawProxyConfirmedLegacyStateRecovery | STATE-001/007 子断言 | 已确认订阅与日志级别恢复；已确认退订不复活 |
| RawProxyModernMetadataAndIDReuse | MCP-005/006、ID-003 子断言 | 首条普通请求、不插入 discovery、逐请求 metadata 原样、已完成 ID 合法复用 |
| RawProxyModernMRTRAcrossRefresh | STATE-002/003 | token 不透明传递；换代后后端真实拒绝原样返回；只有客户端发出两轮调用 |
| RawProxyModernSubscriptionRefresh、ModernMultipleSubscriptions | STATE-004 子断言 | ack 后仍长期存在；多订阅按 ID 路由、独立取消、completion；刷新有界结束且不自动重订 |
| RawProxyIdlePollRefresh | INPUT-008 子断言 | 无业务请求且 watcher 禁用时轮询主动换代 |
| RawProxyWatcherSameContentInvalidates | INPUT-004 子断言 | 已观察同内容写入也使旧进程失效 |
| RawProxyModernCancelAndReuseID、CancelQueuedRequest | CANCEL-001/003、ID-003 子断言 | 未发送取消不执行；已发送取消不额外返回响应；歧义 ID 复用先隔离旧进程 |
| RawProxyUnknownInitializeRequiresReconnect、UnknownRevisionReconnect | STATE-006、MCP-009 子断言 | 未知初始化字段/修订稳定期原样，缺少恢复规则时关闭连接 |
| RawProxyDiscoveryPreservesDifferentErrors | MCP-007 子断言 | discovery 的 -32601、-32042 与 1234 保持原样，不只处理一个旧版错误码 |
| RawProxyHundredRefreshes | LIFE-004 子断言 | 固定顺序 100 轮内容替换，101 独立 helper boot，同一 proxy PID |
| RawProxyHundredMixedFaults | LIFE-004、NOREPLAY、CANCEL、ID-003 子断言 | seed 703031 的 100 次写入/正常 ID 复用/已派发取消/崩溃/半帧退出；独立执行计数至多一次，退出后所有记录的 helper PID 均已消失 |
| RealGoplsTwoProtobufUpgrades | GOPLS-001/002、GOPLS-003 子断言 | 原生工具目录直连对照；protobuf 1.34.2→1.35.2→1.36.6；源码编辑、新增、删除、原子替换均增加发布代次 |

## 证据边界

### Linux 退出期间的 FD 采样

生命周期观测器读取进程表和 `/proc/<pid>/fd` 的时刻不同。代理退出时，FD 目录
可能先失去读取权限，而旧进程快照仍显示它存活。因此，FD 读取后会重新读取
`/proc/<pid>/stat`，核对 PID 和启动时间；确认原身份消失、PID 被复用、状态为
`Z/X`，或同一身份带有 Linux `PF_EXITING` 标记时，将该次 FD 计数记为 `-1`。
读取成功但身份已变化时，也不采用该计数。同一身份仍存活且没有退出标记时，
权限错误仍会使观测失败；无法核验的新 stat 和其他读取错误也不会被忽略。

`PF_EXITING` 只说明退出期间的 FD 指标不可用，不用于宣告代理、后端或 telemetry
已经停止或回收。原有进程归属、存活数量和退出时限检查保持独立。
`TestRawLifecycleObserverFDObservation` 用确定性的权限错误、退出状态、PID 复用
及无效 stat 覆盖这些边界，随现有 raw 测试和生命周期执行门禁一起运行。

### 恢复时的目录通知

`directory_notifications_test.go` 验证后端重建时，相同的完整工具目录不产生恢复合成通知。raw 用例覆盖 `per-call` 下的 `resident` / `on-demand`、项目路由开关、A → B → A，以及业务调用后的目录读取。它们同时确认进程确实替换、增强目录含 `project_dir`、业务调用没有重放。真实工具删除的对照用例要求通知保留、排队请求原样派发、原生错误不被掩盖。

`TestRealGoplsRecoveryUnchangedToolsDoesNotNotify` 用真实 gopls 执行跨项目工作区、搜索与诊断，并检查每次调用后的完整目录与零冗余通知。它由已有 `^TestRealGopls` CI 选择器执行。这里验证的是代理到真实后端的协议行为；DSH 原始函数的独立复现与完整桌面验收边界见[修复说明](../docs/changes/unchanged-directory-notifications.md)。

### 按调用选择项目

`project_routing_test.go` 的 `TestRawProjectRouting*` 使用两个独立目录，以及只在启动时按相对路径读取输入的 fixture。覆盖三种生命周期下 A→B→A、参数剥离、可选 schema、原生目录恢复比对、显式 roots、同项目复用、取消排队切换、非法目录和 batch 未派发、资源订阅阻塞，以及 watcher/轮询下目标项目的增删改和重命名。其新增 fixture flag 仅改变测试工具的 schema 和 listChanged 能力，不改变生产后端。

`TestRawProjectRoutingCancelledModernSubscription` 验证现代长订阅存续时阻止切换，取消后先完成同项目往返，再成功切回默认项目；同时检查旧进程退出、被拒请求未派发及无工具重放。组件测试另行验证取消消息尚未写完时仍等待，以及其他活动订阅继续阻止切换。

`project_routing_real_gopls_test.go` 的 `TestRealGoplsProjectRouting*` 用真实 gopls 验证多个独立 Go module、客户端 roots 与目标目录不同、同名符号的项目归属、诊断、文件变化、构建环境以及 `go.work`。这些测试同时在现有 `^TestRaw` / `^TestRealGopls` CI 范围中。

```sh
go test -race ./integration -run '^TestRawProjectRouting' -count=1
GOPLS_INTEGRATION=1 GOPLS_BIN=/absolute/path/to/gopls \
  go test ./integration -run '^TestRealGoplsProjectRouting' -count=1
```

### 原有互通范围

真实 gopls 可自刷新，所以其结果只作为互通证据；独立刷新因果来自无自刷新夹具。
真实互通用例不声称比较了所有原生方法，只完整比较稳定 `tools/list`，并执行
`go_file_context` / `go_search`。专用 CI 必须启用 `GOPLS_INTEGRATION=1`，缺少
二进制或依赖下载失败会失败，而不是静默跳过。

上述集成用例尚不单独证明所有扫描/原子发布调度交错、所有 discovery/fallback
分支、sampling/elicitation、所有进度 token 竞态、batch 部分写入注入、未知目录
分页组合、所有进程后代/背压组合和性能分位数。
其中帧短写、扫描根/符号链接、协议字段、目录恢复与进程生命周期还有对应模块
单元测试；完整设计门禁仍需结合实际运行结果逐项判断。

## 默认启动入口的增量测试

`default_launcher_test.go` 与 `default_launcher_boundary_test.go` 使用编译后的 proxy 和
`testdata/default-gopls` 独立程序。该程序只接受 `[mcp]`，复用 stdlib 实现的只读一次夹具，
没有给生产 resolver 增加环境覆盖或测试开关。真正零参数用例保持全部生产默认值；
带 watch-root/include/exclude/GoDiscovery 的用例明确属于仅代理选项模式。

覆盖实际安装布局、原始协议字段、五类输入连续两次等长同 mtime 修改、已派发阻塞请求不重放、
固定 PATH locator、原路径文件/symlink 升级、坏路径修复、默认恢复窗口耗尽、代理启动与当前
两份身份，以及 home/root 和本地诊断边界。直接 fixture 的负向对照先证明后端不自刷新。

```sh
go test -race -json ./integration -run '^TestRaw(DefaultLauncher|PerCall)' -count=1 > /tmp/default-launcher.json
python3 scripts/check-launcher-tests.py raw /tmp/default-launcher.json
GOPLS_INTEGRATION=1 GOPLS_BIN=/absolute/path/to/gopls \
  go test -json ./integration -run '^TestRealGopls' -count=1 > /tmp/real-gopls.json
python3 scripts/check-launcher-tests.py real /tmp/real-gopls.json
```

真实默认入口将固定 v0.24.0 gopls 与 proxy 放在 sibling 布局，运行时不传入后端路径或代理参数。
保留原显式互通测试；两者均比较完整工具目录并运行两次 protobuf 升级及四种源码变化。
默认入口还保留 application-exchanges.jsonl（应用请求/响应，不声称含所有反向请求）。
实际执行状态、Codex 客户端结果和剩余限制见[实施记录](../docs/changes/default-gopls-launcher/implementation-results.md)。

## 每次工具调用重建的增量测试

`per_call_test.go` 的 `TestRawPerCall*` 用例验证 `--refresh-mode per-call` 在无文件变化时也为每次 `tools/call` 启动新后端；默认模式仍复用进程。关闭 watcher、1h 轮询及被排除/范围外文件用于证明强制换代不依赖文件检测。其余用例覆盖现代首调用、串行排队、反向响应/进度/控制通知、排队取消、执行失败不重放，以及纯请求 batch 分组拒绝和混合 batch 转发前终止。

`TestRealGoplsPerCallFreshProcessAndFileChanges` 使用 sibling gopls v0.24.0，逐次关联 `go_search` 的新 boot/PID/generation，验证不变输入、新增、重命名、同 mtime 修改和删除；`tools/list` 仍返回相同原生目录且不单独强制换代。应用请求/响应与代理日志保留在监测树之外。上面的 raw/real 命令包含这些用例，JSON 门禁拒绝缺失、失败或跳过；默认入口的历史实施记录不代表新增模式已通过。

## Codex auth-change 初始化恢复回归

`testdata/codex-0.163.0-initialize.json` 根据 Codex `rust-v0.163.0` 的源码重建，包含
`elicitation.form/url` 和 `experimental: {"codex/auth-change": {}}`。外层
`experimental` 非空，扩展值本身为空；这是客户端的静态能力标记，并非认证令牌。
该 fixture 不是故障连接抓包，也不代表真实 Codex 客户端已在 CI 中运行。

`TestRawCodexRecoveryAcrossRefreshModes` 在 `per-call` 和 `on-change` 中验证完整初始化
参数原样恢复、旧进程退出、无业务重放，以及日志明确记录 `recoverable=true`。
`TestRawCodexAuthChangeRejectsStatefulDeclaration` 验证真正带有 `sessionToken` 字段的
未知声明仍被拒绝：`per-call` 在初始化阶段返回明确错误，`on-change` 在刷新前拒绝恢复；
均不启动替代进程或派发工具，错误和代理日志不包含令牌值。

`TestRealGoplsCodexRecovery` 在两种模式中连续调用 `go_workspace`、`go_file_context`、
`go_diagnostics`，随后执行符号增删改查，并用“修改已有文件引入未定义符号 → 新增文件
提供定义 → 删除定义文件”确认诊断随磁盘状态更新。每次必要的刷新都检查 boot/PID/generation
及旧进程退出，关闭前后工具目录保持一致。现有 CI 会在 Linux/macOS、gopls v0.23.0/v0.24.0
组合中执行这些真实后端用例。

## 空 extensions 初始化恢复回归

`testdata/empty-extensions-20261021-initialize.json` 来自 2026-10-21 报告的独立 stdio
复现请求，包含 `extensions: {}`、`experimental: {"codex/auth-change": {}}` 和
`elicitation.form/url`。该 fixture 与历史 Codex 源码 fixture 分开保存；它不代表真实
Codex 连接的完整抓包。

`TestRawEmptyExtensionsRecoveryAcrossRefreshModes` 对照仅省略 `extensions` 的请求与
空对象请求，在 `per-call` / `on-change` 两种模式下验证：初始转发和每次恢复后的参数
字节一致，连续工具调用正常，文件变化触发必要的进程替换，旧进程退出，且没有业务重放。
`TestRawExtensionsRejectsMalformedDeclaration` 确认错误的容器或 settings 类型，以及
重复键仍会阻止恢复；拒绝仍发生在原定阶段，且错误和日志不泄露 settings 值。

`TestRealGoplsEmptyExtensionsRecovery` 使用报告输入，在两种模式下复用真实后端验收，
连续执行 `go_workspace`、`go_file_context`、`go_diagnostics`，再验证文件增删改后的
搜索与诊断。现有 Linux/macOS、gopls v0.23.0/v0.24.0 CI 矩阵及执行门禁包含这些用例。

## 未协商扩展的通用恢复回归

`testdata/unnegotiated-extensions-initialize.json` 是合成请求，组合 Codex 空标记、
未知扩展名称和非空 settings，包含嵌套对象、数组、中文、null 和大整数。
它用于验证通用兼容规则，不是任何 agent 的实测握手记录。

`TestRawUnnegotiatedExtensionsRecoveryAcrossRefreshModes` 覆盖客户端单边声明、
服务端空映射、服务端单边声明和两端扩展名称不相交。在 `per-call` / `on-change`
下检查初始化参数字节保留、连续工具调用、输入变化后的进程替换、旧进程退出及无业务重放。
服务端声明由测试后端的 `--server-extensions` 参数配置，生产后端没有对应开关。
`TestRawOnDemandUnnegotiatedExtensions` 进一步验证 discovery 回退、空闲回收和连续两次唤醒。

`TestRawExtensionsRejectsSharedDeclaration` 验证双方同名扩展仍需要明确的恢复规则，
无论双方 settings 为空、非空或内容不同，均报告 `unsupported_extension_recovery`；
`per-call` 在初始化交付前拒绝，`on-change` 在需要刷新时拒绝。用例核对错误与日志中的
side/path/reason、未创建替代进程、未派发工具，以及 settings 值未泄露。
`TestRawExtensionsRejectsMalformedServerDeclaration` 覆盖服务端 settings 类型错误。

`TestRealGoplsUnnegotiatedExtensionsRecovery` 使用同一合成请求，在两种刷新模式下复用
真实 gopls 的工作区、搜索、诊断及文件增删改验收；它由现有 `^TestRealGopls` CI 选择器执行。
历史 Codex CLI 实测与本轮通用扩展测试的证据范围见[修复说明](../docs/changes/codex-connection-lease.md)。

## 真实 Antigravity CLI 本机验收

`python3 scripts/check-agy-compatibility.py` 复用本机已登录的官方 `agy`，在临时工作区注册代理，
由同一 CLI stream-json 会话完成真实 MCP 初始化、工具发现、20 秒空闲回收，以及两轮
`go_workspace` / `go_search` / `go_diagnostics`。第二轮修改测试符号并引入确定的诊断，
结果必须匹配新磁盘状态。证据包含客户端原始报文、代理生命周期日志和精确版本。

脚本的证据判定单元测试在 CI 中运行；它们不调用模型，不代表真实 AGY 验收通过。
2026-12-28 用户提交的本机 `summary.json` 已通过复核：AGY 1.6.4 + gopls v0.23.0，
macOS arm64，干净提交 `b470d797`，同一会话完成空闲回收和六次实际调用。
协商协议为 `2025-11-25`，两端均未声明正式扩展名称，因此本次真实 CLI 结果没有覆盖
未知扩展放行。AGY + gopls v0.24.0 仍待本机执行；云环境认证阻塞记录保留。
本次复核依据用户提供的摘要，未重新读取本机原始报文。运行选项和证据边界见
[AGY 本机验收说明](../docs/changes/agy-cli-compatibility.md)。
