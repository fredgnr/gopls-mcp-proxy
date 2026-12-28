# 未被对端声明支持的 extensions 恢复

## 目的与范围

不同 agent 会在初始化能力中加入自己的扩展声明。代理原来的恢复规则只允许空的 `extensions`，之后又增加了 `codex/connection-lease` 客户端空标记。这样会把后端根本没有声明支持的扩展也视为不可恢复，导致 `per-call` 在成功握手后立即断开，或让 `on-change` 在第一次刷新时要求重连。

当前实现联合检查客户端和服务端的 `capabilities.extensions`，避免为每个 agent 或扩展名称维护白名单。规则适用于已支持的 `2024-11-05`、`2025-03-26`、`2025-06-18`、`2025-11-25` 四个初始化 profile；使用实际协商版本，不升级协议。`2026-07-28` 的每次请求元数据和其他现代协议行为不由这条旧版初始化恢复规则改变。

这是一条恢复资格规则。未知扩展的内容仍原样转发，代理不解释或删除它；通过本项检查也不表示任何运行中的业务状态都能跨进程恢复。

## 两端声明如何影响恢复

客户端声明取自 `initialize.params.capabilities.extensions`，服务端声明取自成功响应的 `result.capabilities.extensions`。省略字段和空对象均表示未列出扩展名称；存在字段时，容器和每个扩展的设置值都必须是对象。

| 客户端声明 | 服务端声明 | 本项恢复检查 |
| --- | --- | --- |
| 省略或 `{}` | 省略或 `{}` | 通过，保留省略与空对象的区别 |
| `{"com.example/feature":{"mode":"fast"}}` | 省略或 `{}` | 通过，设置对象可非空 |
| 省略或 `{}` | `{"com.example/feature":{"version":2}}` | 通过，服务端单边声明同样保留 |
| `{"com.example/client-feature":{}}` | `{"com.example/server-feature":{}}` | 通过，双方名称没有交集 |
| `{"com.example/feature":{}}` | `{"com.example/feature":{}}` | 保守拒绝：`unsupported_extension_recovery` |
| 容器或某个设置值为 `null`、数组、字符串、布尔值、数字 | 任意声明 | 拒绝：`invalid_type`；服务端同样检查 |

设置对象内部是扩展自己的数据，可以包含非空对象、数组、标量或 `null`；代理不对内部配置建立白名单。初始化和恢复都保留原始声明，包括设置中的未知字段和数字精度。

双方出现同名扩展，只是本实现采用的保守恢复闸门。它不证明双方配置兼容、协商已经成功、扩展已经启用，也不证明已经产生进程内状态。代理尚未实现这些扩展各自的恢复规则，因此不假设重新发送初始化就足以保持其语义。即使两端设置都是空对象、或者设置看起来相同，也仍拒绝恢复。

只要存在共同名称，本项拒绝诊断使用服务端一侧，例如：

```json
{
  "side": "server",
  "path": "result.capabilities.extensions[\"com.example/feature\"]",
  "reason": "unsupported_extension_recovery",
  "actual_type": "object"
}
```

诊断不包含扩展的设置值。`per-call` 仍在收到成功但不可恢复的初始化结果后返回 `protocol_restart_required`，在向客户端报告就绪前关闭连接。`on-change` 保留首次握手的原始转发行为，在确实需要恢复时拒绝；不会因为本次兼容规则跳过已经明确的恢复障碍。

## 仍需满足的恢复条件

- `experimental`、`_meta`、其他未知初始化字段和既有能力继续遵守各自规则。`codex/auth-change` 的实验能力特例没有推广为任意实验扩展许可。
- 初始化 `params` 和 `result` 内的重复键继续拒绝为 `duplicate_key`。检查发生在可能覆盖重复键的映射处理之前，设置对象内部的重复键也不能借此绕过。
- 替换后端必须满足完整初始化一致性检查，包括版本、能力、身份、instructions 和原有未知字段。即使新增的扩展仍只是单边声明，也不能在恢复时静默改变已经交付给客户端的能力。
- 目录、订阅、未完成请求、分页、任务和其他运行中状态仍按既有流程检查。通过扩展声明检查不提供跨进程业务句柄迁移能力。
- 不重放租约打开、租约释放或业务工具调用，不把未知请求方法静默吞掉，也不放宽工具 `arguments` 的业务 schema。

## 协议依据

[MCP 2025-11-25 的能力定义](https://modelcontextprotocol.org/specification/2025-11-25/schema#clientcapabilities)明确说明，已列出的客户端和服务端能力不是封闭集合，双方都可以定义附加能力。

[官方扩展概述](https://modelcontextprotocol.org/extensions/overview#initialization-based-versions)说明，`extensions` 到 `2026-07-28` 才正式进入 schema，但此前的客户端、服务端和 SDK 已在旧版 `initialize` 中使用 `capabilities.extensions`。官方鼓励 SDK 携带该字段；未声明某扩展时，应视为不支持它，并按扩展要求回退核心行为或明确拒绝必需扩展。扩展设置的含义由各扩展定义。

这些规则支持保留未知声明，并区分对端未声明支持的扩展与可能需要专门处理的扩展。它们没有规定“双方同名就已经激活”，也没有要求旧版实现支持所有扩展。本项目的共同名称检查是为后端进程替换设置的保守边界，不是 MCP 的通用扩展激活算法。

## 验证记录的使用

[空映射修复](empty-extensions-recovery.md)和[Codex 连接租约修复](codex-connection-lease.md)保留了各自原始故障、样本来源和当时的实测结果。它们用于说明历史回归，不代表这轮通用规则修改重新运行了真实 Codex CLI。当前提交的单元、raw 协议、真实 gopls 和 CI 执行结果应以对应运行记录为准。
