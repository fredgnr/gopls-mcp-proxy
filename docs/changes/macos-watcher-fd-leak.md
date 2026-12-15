# macOS 切换项目后的监听 FD 泄漏

日期：2026-12-15。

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
本次将依赖更新为附件已经验证的 v1.10.1，并同步 `go.sum`。
项目的 Go 1.25.0 最低要求和其他依赖版本保持不变。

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

CI 在一个 macOS job 中使用独立临时 `-modfile` 将依赖切回 v1.9.0。
只有该目标测试实际运行、失败，且命中 `watcher leaked file descriptors after close` 断言，
才算成功重现旧问题；编译失败、跳过或其他错误均不能通过负向对照。
临时 mod/sum 文件不会修改仓库的依赖文件。修复版测试在现有 race 单元测试流程中执行。

### 真实 gopls 跨项目切换

`scripts/check-macos-project-routing-fds.py` 使用合成 Go 模块和真实 gopls，
通过同一代理进程、同一 stdio 连接切换项目，检查实际返回模块、FD 回落、监听错误和最终退出码。
默认运行正常上限与仅对子进程设置 1,024 soft/hard 上限的两组用例。
CI 还启用 `--check-shrink`，在 A/B 往返后切至没有数据文件的小项目，再返回 A，检查旧项目 FD 实际释放。
任何提前 EOF、RPC 错误、观察线程异常、FD 累积或代理非零退出都会使脚本失败。

现有 macOS CI 的 gopls v0.23.0、v0.24.0 两个矩阵均执行此脚本，
结果保存在各自 `test-results` artifact 的 `project-routing-fds.json`。
旧依赖对照日志为 `watcher-fd-baseline.json`，修复版 Tracker 日志在 `unit.json` 中。

```sh
go test -race ./cmd/... ./internal/... -count=1
go test -race ./integration -run '^TestRaw' -count=1
go vet ./...

# 以下两项需要 macOS；端到端脚本还需要 PATH 中的 go 和 gopls。
go test -race ./internal/workspace \
  -run '^TestWatcherCloseReleasesFileDescriptors$' -count=1 -v
go build -o gopls-mcp-proxy ./cmd/gopls-mcp-proxy
python3 scripts/check-macos-project-routing-fds.py --proxy "$PWD/gopls-mcp-proxy" --check-shrink
```

部署修复后的二进制后，需要重新建立 MCP 连接；已经泄漏的旧进程 FD 由旧进程退出回收。
