# macOS 切换项目后的监听 FD 泄漏

首次确认：2026-12-15。并发关闭修复：2026-12-16。

## 问题确认

用户报告在 `--project-routing --refresh-mode per-call --backend-lifecycle on-demand`
下反复切换项目后出现 `too many open files`，随后在默认 60 秒刷新期限到达时关闭 MCP 连接。
核对时 `main` 为 `863361dee037c326ae0170a90fd4653ed365bf4c`，与报告中的 v0.9.0 相同，
仍依赖 `github.com/fsnotify/fsnotify v1.9.0`。

附件内 9 个文件的 SHA256 均匹配。附件在同一 Go 1.26.11 工具链下的 macOS 对照数据为：

| 依赖 | 初始化 A | B | A | B | A | 子进程 FD 上限 1,024 |
|---|---:|---:|---:|---:|---:|---|
| fsnotify v1.9.0 | 657 | 1,301 | 1,947 | 2,593 | 3,239 | 首次切换约 60 秒后 EOF，代理退出码 1 |
| fsnotify v1.10.1 | 657 | 655 | 655 | 655 | 655 | 四次切换成功，无 EMFILE，代理退出码 0 |

这些数字来自用户提供的 macOS 实测附件；本次开发环境为 Linux，不将附件数字描述成本地重新运行的结果。
本 PR 的 macOS CI 另外运行下文的旧依赖负向对照及修复后的回归，并保存独立结果。

## 根因与修复

`internal/proxy/projects.go` 在项目切换时取消旧 Tracker 的监听；
`internal/workspace/tracker.go` 的 `Watch` 退出时已经通过 `defer` 调用 `Close()`。
问题出在 [fsnotify v1.9.0 的 kqueue 实现](https://github.com/fsnotify/fsnotify/blob/v1.9.0/backend_kqueue.go)：
`Close()` 先标记监听器已关闭，再逐项调用 `Remove()`；`remove()` 发现已关闭后提前返回，
跳过每个 watch FD 的 `unix.Close()`。

上游 [PR #740](https://github.com/fsnotify/fsnotify/pull/740) 改为在 `Close()` 中直接关闭各个 watch FD。
[更新记录](https://github.com/fsnotify/fsnotify/blob/v1.10.1/CHANGELOG.md)确认修复首次进入 v1.10.0。
PR 的第一版将依赖更新为 v1.10.1；该版的静态目录回归通过，但审查进一步发现了下面的并发关闭问题。

### 关闭与文件事件并发时的重复释放

在 [v1.10.1 的 kqueue 实现](https://github.com/fsnotify/fsnotify/blob/v1.10.1/backend_kqueue.go) 中，
`Close()` 与内部 `readEvents()` 都可能取出同一个 watch FD 并分别关闭它。
如果其中一个关闭后，FD 数字已经被新监听或后端管道复用，第二次关闭就会破坏新资源。
关闭快照之后才加入的 watch 也可能遗漏回收。这与上游 [issue #788](https://github.com/fsnotify/fsnotify/issues/788)
及尚未合并的 [PR #789](https://github.com/fsnotify/fsnotify/pull/789) 描述的时序一致。

项目现在使用 `internal/fsnotify` 中可追溯的内部副本，以 v1.10.1 为基线回移并审查关闭同步修复：

- 监听集合的注册、移除及最终释放使用同一个操作锁；递归路径调用内部 helper，避免重复加锁。
- `Close()` 标记关闭并唤醒事件线程，事件线程退出时统一清空监听集合并释放 FD。
- 所有 `Close()` 调用都等待清理完成，包括重复或并发调用。
- 向事件/错误 channel 发送数据时不持有操作锁，避免消费者调用关闭或移除时互相等待。
- 重新注册已有监听失败时，只关闭本次新建的 FD，不关闭原来仍属于监听集合的 FD。

完整来源、许可证、上游提交及本地差异记录在 [internal/fsnotify/UPSTREAM.md](../../internal/fsnotify/UPSTREAM.md)。
内部包随主模块一起构建，不使用本地 `replace` 或嵌套模块，保留 `go install ...@main` 的安装方式。
二进制压缩包同时包含 `LICENSE.fsnotify`，Homebrew 安装会将其保留在文档目录中。
项目的 Go 1.25.0 最低要求和其他依赖版本保持不变。

### 项目切换的监听交接

relay 同时最多运行一个实际 Tracker watcher，并记录最新的待启动目标。
切换项目后先取消旧 watcher，等待它返回后才启动新 watcher，避免受限 FD 上限下两套监听短暂重叠。
等待在事件循环中非阻塞推进，仍处理取消、队列变化及客户端消息；连续切换更新待启动目标，
不会绕过尚未完成的旧监听清理。watcher 的回调使用自身 context 解除事件队列背压。
清理沿用 `CleanupTimeout` 的有界预算，超时终止连接，不继续启动新监听；连接退出也等待监听释放。

此次修改恢复旧监听退出时应有的资源回收，不改变输入匹配规则、项目路由语义、后端生命周期或刷新期限。
`--include` 限制内容扫描，但 kqueue 仍可能为被监听目录中的每个子文件打开 FD；
因此单个大型工作区本身仍可能占用较多 FD。确认不含输入的数据目录可用 `--exclude` 排除，
或按需使用 `--disable-watcher` 保留轮询与请求时扫描。

原 DSH 会话没有保存代理 stderr，不能将其中每次断连或 `UNKNOWN_TOOL` 都逐条归因于本问题。

## 回归验证

### Tracker 关闭回收

`TestWatcherCloseReleasesFileDescriptors` 仅在 macOS 编译执行：

- 创建 128 个不匹配 `Include` 的 `.dat` 文件，确认全部预期目录注册成功，并实际增加至少 128 个 FD。
- 连续四次创建、扫描、启动和取消 Tracker，每次等待 `Watch` 返回后再计数。
- 每次关闭后的 FD 必须回落至初始基线加最多 8，避免将少量运行时常驻 FD 误判为泄漏。

CI 在一个 macOS job 中运行 `scripts/check-macos-watcher-baseline.py`，使用独立临时 `-modfile`
引入发布版 v1.9.0，并通过 Go source overlay 将 workspace 包的监听导入临时切回该版本。
脚本校验模块版本、没有替换项，以及 Tracker 的实际导入路径，避免误用生产补丁作为负向对照。
只有该目标测试实际运行、失败，且命中 `watcher leaked file descriptors after close` 断言，
才算成功重现旧问题；编译失败、跳过或其他错误均不能通过负向对照。
临时 mod/sum/overlay 文件不会修改仓库源文件或生产依赖文件。
修复版及内部 fsnotify 的上游测试在现有 race 单元测试流程中执行。

同一脚本还将发布版 v1.10.1 的原始 `Close()` 函数临时覆盖到内部副本上，保留确定性测试设施，
要求 `TestKqueueCloseWaitsForOperations` 精确失败于未完成操作期间提前返回的断言。
这是针对被审查关闭实现的负向控制，不将它描述为未修改 v1.10.1 完整模块的压力复现。
该控制证明新增同步测试能拒绝原始不安全关闭实现，结果记录在 `watcher-close-baseline*.json` 中。

`TestWatcherCloseDuringFileChurnPreservesDescriptors` 补充实际文件事件与关闭重叠的组合回归：
先确认旧监听收到事件，确认新建的 `.dat` 文件实际获得 watch FD，再持续创建、重命名和删除文件。
取消旧 Tracker 的同时创建 guard pipes 和后续 Tracker，验证管道读写、后续文件事件及每轮 FD 回落。
各阶段有握手与超时，六轮用例不使用无限重试。内部 fsnotify 另有确定性的关闭同步测试；
组合回归不把调度偶然命中竞态作为唯一验证手段。

### 真实 gopls 跨项目切换

`scripts/check-macos-project-routing-fds.py` 使用合成 Go 模块和真实 gopls，
通过同一代理进程、同一 stdio 连接切换项目，检查实际返回模块、FD 回落、监听错误和最终退出码。
默认运行正常上限与仅对子进程设置 1,024 soft/hard 上限的两组用例。
CI 启用 `--check-shrink`，在 A/B 往返后切至没有数据文件的小项目，再返回 A，检查旧项目 FD 实际释放。
同时启用 `--check-churn`：先确认旧项目中新建的 `.dat` 文件被 kqueue 监听，再在项目切换请求期间持续
创建、重命名和删除它，要求请求期间实际发生完整文件变动周期；停止变动后才采样稳定 FD。
任何提前 EOF、RPC 错误、观察线程异常、FD 累积或代理非零退出都会使脚本失败。

现有 macOS CI 的 gopls v0.23.0、v0.24.0 两个矩阵均执行此脚本，
结果保存在各自 `test-results` artifact 的 `project-routing-fds.json`。
旧依赖对照日志为 `watcher-fd-baseline.json`，修复版 Tracker 日志在 `unit.json` 中。

```sh
go test -race ./cmd/... ./internal/... -count=1
go test -race ./integration -run '^TestRaw' -count=1
go vet ./...

# 以下检查需要 macOS；端到端脚本还需要 PATH 中的 go 和 gopls。
python3 scripts/check-macos-watcher-baseline.py
go test -race ./internal/workspace \
  -run '^TestWatcherClose(ReleasesFileDescriptors|DuringFileChurnPreservesDescriptors)$' -count=1 -v
go build -o gopls-mcp-proxy ./cmd/gopls-mcp-proxy
python3 scripts/check-macos-project-routing-fds.py --proxy "$PWD/gopls-mcp-proxy" --check-shrink --check-churn
```

部署修复后的二进制后，需要重新建立 MCP 连接；已经泄漏的旧进程 FD 由旧进程退出回收。
