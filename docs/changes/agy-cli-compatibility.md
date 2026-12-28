# Antigravity CLI 本机兼容性验收

## 当前状态

真实 Antigravity CLI（命令名 `agy`）`1.6.4` 与 gopls `v0.23.0` 已完成用户本机验收，结果为通过。范围为 macOS arm64、提交 `b470d7974ea2ba6341fa306843f93e8baf11300d`、`per-call + on-demand (20s)` 和 eager 工具加载。真实 AGY 与 gopls `v0.24.0` 的组合仍待执行。本说明与 `scripts/check-agy-compatibility.py` 配套，按实际版本和测试范围记录结果。

## 2026-12-28 本机结果

用户提供了该脚本生成的 `summary.json`。复核确认摘要字段与已提交脚本的通过判据一致；本次收到的是摘要，未收到并重新读取原始 MCP 字节流或 AGY 日志。[整理后的验收记录](agy-cli-compatibility-20261228.json)保留原文件 SHA-256 和关键判定，省略本机绝对路径、账户工作区标识、PID、随机服务器后缀和 token 用量。

| 项目 | 实测记录 |
| --- | --- |
| AGY / gopls | `1.6.4` / `v0.23.0` |
| 系统 | macOS arm64；报告平台字符串为 `Darwin-25.2.0-arm64-arm-64bit-Mach-O` |
| 工具链 | Go `1.25.0 darwin/arm64`，Python `3.14.6` |
| 代码来源 | 干净 checkout `b470d7974ea2ba6341fa306843f93e8baf11300d`，由脚本从该 checkout 构建代理 |
| 代理二进制 SHA-256 | `8fe1c71b20e26655b39536d5ad3a4c1a44eba9535c070297d4a7d7e2505ea128` |
| MCP 版本 | 请求和协商结果均为 `2025-11-25` |
| 初始化与目录 | 通过；实际目录包含 8 个 gopls 工具 |
| 初次空闲回收 | `idle_timeout`，清理确认且进程已退出 |
| 连续业务调用 | 同一 AGY 会话、同一代理连接，7 轮模型交互中实际执行 6 次工具调用 |
| 每次调用的后端 | 六次业务调用分别使用 generation `3、5、7、9、11、13`，均有 `call_complete` 和进程退出记录 |
| 磁盘结果 | 两轮工作区、搜索和诊断均通过；按脚本断言，第二轮已观察到新符号与预期未定义名称诊断 |
| 最终清理 | AGY、代理、记录器退出码均为 0；无强制清理，无 I/O 错误 |

这次握手两端都没有声明正式 `capabilities.extensions` 的扩展名称，`unnegotiated_extensions_present` 为 `false`。摘要将字段省略和空对象都记录为空集合，不能据此区分两者，也不能据此判断 `experimental` 或 `_meta` 是否存在。这个结果支持上述真实 AGY 使用路径的兼容性结论；未知扩展放行仍由专门的单元、raw 协议和真实 gopls 合成握手测试覆盖，不能计作 AGY 本次实测覆盖。

摘要只列出业务调用所在的后端代次。中间代次的触发原因需要原始报文和代理日志才能确定；这里不把六次业务调用等同于整个会话只有六次后端启动。

## 云环境准备记录

2026-12-28 的准备验证使用官方 Antigravity CLI `1.6.4`，运行环境为 Linux 云执行环境；当时 PR #19 的代码为 `a6935d016fb052aaa5e8be9c6596c2a7e22cd2d2`。CLI 已按官方分发信息校验并运行，但该执行环境没有 AGY 登录状态：

| 检查 | 云环境结果 | 能否证明 MCP 兼容 |
| --- | --- | --- |
| CLI 版本与帮助 | 可运行官方 `1.6.4`，支持本次所需的 headless 与会话配置参数 | 只能证明程序和入口可用 |
| `agy login --status` | 未登录 | 认证前置条件未满足 |
| Headless 会话 | 被认证要求阻断 | 尚未完成真实工具发现与调用 |
| ACP `session/new` | 被认证要求阻断 | 尚未完成会话级 MCP 验证 |

这些准备阶段结果不构成代理兼容失败，也不构成通过。AGY 官方 [ACP 文档](https://antigravity.google/docs/ide/extensions/acp/#authentication)说明，无缓存凭据时会话请求会返回认证错误；[认证文档](https://antigravity.google/docs/install/?tab=cli)提供 `agy login --status` 和无浏览器环境的登录方式。后续已由用户在登录完成的本机执行脚本，结果见上节；用户的登录凭据没有复制到云执行环境。

CLI 帮助、MCP 配置列表、ACP `initialize` 的能力响应均不能代替后端 MCP `initialize`、`tools/list` 和 `tools/call` 的实际报文。已有 raw 协议测试、保存的初始化样本和真实 gopls 回归测试，也不代替真实 AGY CLI 验收。

## 运行前提

- macOS 或 Linux。
- Python `3.10` 或更高版本。
- 满足仓库 `go.mod` 及所选 gopls 要求的 Go 工具链；仓库声明的最低版本为 Go `1.25.0`。
- 本机可运行官方 `agy`，并且 `agy login --status` 成功。真实工具调用由 AGY 发起，需要该登录环境可使用模型及网络。
- 可运行的真实 gopls。默认使用本机现有的一个 gopls；完整对照需分别提供 `v0.23.0` 和 `v0.24.0`。
- 当前检出的代理代码。结果会记录实际 Git 提交、CLI 版本、gopls 版本和 Go 版本；反馈时同时注明系统平台，不能仅使用本文准备阶段的提交号。

可先确认本机前置条件：

```bash
python3 --version
go version
agy --version
agy login --status
gopls version
```

每个后端组合正常完成时会有七轮模型交互：第一轮发现工具，之后六轮各调用一个工具。脚本复用本机现有账号和默认模型，可通过 `--model` 显式选择模型；这些真实交互可能消耗现有模型额度。脚本不安装或替换 gopls。

## 配置范围

脚本在临时项目中生成小型 Go 模块，并将测试服务器放到该项目的 `.agents/mcp_config.json`。AGY 使用单个持续运行的 stream-json CLI 进程完成一个后端组合的整轮验收；`--no-server` 避免接入共享 CLI 进程，`--settings` 为当前会话提供权限与工作区信任配置。

本次验收只需要 `go_workspace`、`go_search`、`go_diagnostics` 三个工具。测试服务器的 `enabledTools` 限定这三个名称，并通过 `tools.<toolName>.eager = true` 预注册它们的 schema。eager 是 [MCP 服务器配置字段](https://antigravity.google/docs/mcp/#configure-eager-tools)，不是一个全局 `--settings` 键；它控制模型如何获取工具 schema，不提供“已经成功调用工具”的证据。

[AGY 会话设置](https://antigravity.google/docs/settings/#command-line-overrides)支持以 `--settings` 传入 JSON，当前会话生效且不写回 `settings.json`。脚本的 MCP 配置位于临时工作区；会话设置只信任该临时项目，关闭 thinking 展示，并配置本次测试权限，不改写用户的全局 MCP 配置或永久设置。AGY 仍按自身规则使用本机已有的登录状态与配置；临时工作区不等于另建一个无配置的账户环境。

本次会话使用默认交互权限模式和 `request-review`，仅为测试服务器的三个 MCP 工具配置自动允许；同时拒绝模型发起终端命令、文件读取/写入和 URL 读取。Go 文件的创建与修改由验收脚本完成，gopls 通过已允许的 MCP 调用读取测试项目。脚本还检查 CLI 的工具事件，出现其他工具或子 agent 时记为 `blocked`。这些设置不禁用 AGY 按全局配置加载其他服务器，因此不应将临时工作区描述为账户或系统级隔离。

## 运行命令

在仓库根目录运行：

```bash
python3 scripts/check-agy-compatibility.py
```

默认从 `PATH` 查找 `agy`、`go` 和 `gopls`，从当前 checkout 构建代理，将构建结果和证据写入新建的私有临时目录。控制台会打印 `Evidence:` 路径以及最终 `Result:`。默认只验证本机现有的一个 gopls，不自动下载另一个版本。

同时验收两个已经准备好的 gopls 版本时，可以重复传入 `--gopls`。将示例替换为本机真实二进制路径；`--output` 必须指向尚不存在的新目录：

```bash
python3 scripts/check-agy-compatibility.py \
  --gopls /absolute/path/to/gopls-v0.23.0 \
  --gopls /absolute/path/to/gopls-v0.24.0 \
  --output /absolute/path/to/new-agy-evidence
```

| 参数 | 用途 |
| --- | --- |
| `--agy PATH` | 使用指定的已登录官方 CLI；默认 `agy` |
| `--go PATH` | 使用指定 Go 工具链构建代理并供 gopls 使用；默认 `go` |
| `--gopls PATH` | 指定一个真实 gopls，可重复；未指定时只使用 `PATH` 中的 `gopls` |
| `--proxy PATH` | 使用已构建的代理，省略时构建当前 checkout；指定外部二进制时，报告不会假定它来自当前提交 |
| `--model MODEL` | 使用指定 AGY 模型标识；省略时保留用户默认模型 |
| `--output DIR` | 指定新的证据目录；省略时创建私有临时目录，已有目录不会被覆盖 |
| `--turn-timeout SECONDS` | 每轮模型交互的超时秒数，默认 `180`，必须为正数 |

完整参数可运行 `python3 scripts/check-agy-compatibility.py --help` 查看。脚本会先执行登录状态预检；没有登录时记录 `blocked` 并退出，不启动登录流程。

## 验收过程与判据

代理使用 `per-call + on-demand` 组合，后端普通交互的空闲期限为 `20s`。每个独立工具调用应使用按现有恢复规则启动的后端，普通交互后的空闲释放与工具完成后的释放分别核对。

| 阶段 | 需要保存和检查的证据 |
| --- | --- |
| 连接与发现 | 真实 AGY 发出的 MCP 初始化请求、成功响应和 `tools/list`；记录实际协商版本及客户端扩展声明，不人为替换成 Codex 或 fixture 的初始化参数 |
| 初次空闲 | 工具发现完成后保持同一 AGY 进程，等待后端因 `idle_timeout` 释放；仅等待一段时间不算证明释放发生 |
| 第一组三次调用 | 通过 AGY 依次调用 `go_workspace`、`go_search`、`go_diagnostics`，每轮恰好一次且参数匹配；实际 MCP 请求与响应相匹配，结果不是协议错误或工具错误，并包含临时模块的预期内容 |
| 第二组三次调用 | 脚本修改临时源文件后，保持同一 AGY 进程、会话和 MCP 连接继续调用这三个工具，验证读取到新符号与新诊断；不能通过新建 CLI 会话替代恢复 |
| 后端生命周期 | 每次调用对应不同的新后端；结合代理日志和进程状态确认启动、`call_complete` 释放、清理完成及进程退出。工具完成释放不需要再等待 `idle_timeout` |
| 最终判定 | 用实际报文、结果内容和生命周期日志共同判定；模型声称成功、输出预期文字或 CLI 退出码为零都不能单独作为通过依据 |

第一轮源码包含 `AgyRoundOneSymbol`，预期没有诊断。第二轮由脚本将其替换为 `AgyRoundTwoSymbol`，并加入未定义的 `AgyExpectedMissing`；搜索必须找到新符号，诊断必须指出这个未定义名称。第二轮的源码诊断是预期业务结果，不是 MCP 工具错误，也不要求 AGY 修复它。

初次发现和空闲阶段不应先调用业务工具。若实际 AGY 行为没有产生可观测的工具发现或空闲释放，应保留该事实并标记对应阶段未完成，不能跳过后仍记整轮通过。

AGY 的 [headless stream-json 模式](https://antigravity.google/docs/cli/headless/)允许在同一个进程内发送多个 turn。它的输出用于关联模型执行步骤；代理侧实际 `tools/call` 和结果才是工具已执行的证据。若 CLI 发生认证失败、配额耗尽、权限拒绝、超时，或者模型没有按请求调用工具，应保留原始失败阶段，先区分环境前置条件与代理协议行为。

## 后端版本矩阵

| AGY CLI | gopls | 本次真实 CLI 结果 |
| --- | --- | --- |
| `1.6.4` | `v0.23.0` | 2026-12-28 用户本机通过；macOS arm64，clean `b470d797` |
| 运行时记录版本；云环境准备版本为 `1.6.4` | `v0.24.0` | 待本机执行 |

默认单后端运行只能证明实际提供的那个版本组合。完成两行矩阵需要对两个真实 gopls 二进制分别运行，不能把其中一个版本的结果推及另一个。AGY 与各后端实际协商的 MCP 版本应从报文读取，不能仅根据以往 Codex 测试推定。

## 结果记录与范围

顶层 `summary.json` 汇总版本、代理构建来源与二进制 SHA-256、各后端结果和阶段判定。每个 `backend-N/summary.json` 保存该后端的细项；原始证据位于对应目录下，包括 `agy.stdout.jsonl`、`agy.stderr.log`、`agy.log`，以及 `mcp/` 中的报文、代理日志和进程记录。

| `summary.json` 的 `status` | 退出码 | 含义 |
| --- | --- | --- |
| `passed` | `0` | 所有指定后端均完成要求的实际报文、结果、生命周期与连接连续性检查 |
| `failed` | `1` | 已观察到不满足验收断言的结果，需要结合对应报文与日志分析 |
| `blocked` | `2` | 前置条件、模型交互或所需观测未完成，不能判定整轮兼容性通过 |

多个后端混合结果时，顶层优先报告 `failed`，其次为 `blocked`；各行结果仍保留。参数解析错误会直接打印使用说明，不产生通过记录。

先分享控制台所指向的顶层 `summary.json`，原始日志留在本机；需要定位问题时再按失败阶段提取对应证据。摘要仅提取扩展名称及值类型，不复制扩展设置值。后续审查首先核对是否确实完成工具发现、首次空闲释放、同一 CLI 进程内的两组三次调用，以及预期的后端恢复和释放。

`protocol.unnegotiated_extensions_present` 记录实际握手中是否出现仅一端声明的扩展。如果该值为 `false`，即使本轮 `passed`，它也只证明本次实际握手与调用的互通，不能单独证明 AGY 覆盖了未知扩展放行路径。原始 CLI 日志和 MCP 字节按原样记录，可能包含客户端自己的敏感字段；脚本不读取或复制凭据文件，但不把未经审查的原始日志当成可直接公开的材料。

若发生恢复拒绝，应保留诊断的 `reason`、`side`、`path`、`actual_type`，并与[当前扩展恢复规则](unnegotiated-extensions-recovery.md)核对。在当前支持的旧版初始化 profile 中，单边或名称无交集的正式 `capabilities.extensions` 声明不应单独阻止恢复；双方同名扩展仍需专门的恢复语义。`experimental`、`_meta`、重复键、替换后端初始化一致性等保护不因 AGY 验收而放宽。

验收通过只覆盖报告中明确记录的 CLI、代理提交、gopls 版本及运行模式，不表示所有 AGY 版本、扩展状态或长期业务句柄都已验证。新增本机结果时，应保留前述云环境认证阻塞记录，并另列真实执行的日期、版本与结果。
