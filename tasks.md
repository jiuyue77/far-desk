# FarDesk 0.8.2 任务清单

## T1 新增可靠 UDP 传输

- [x] 新建 `internal/transport/udp.go`
  - 常量：`UDPPortOffset = 2`、包头 16B、分片 1100B、窗口 256、RTO 150ms、最多重传 10 次、空闲 120s 清理。
  - `udpListener`：单 UDP socket、按 `session + remote` 复用会话、`SYN/SYNACK` 握手、Accept 队列、清理协程。
  - `udpConn`：序号/ACK、乱序缓存按序交付、重传、发送窗口阻塞、`FIN`、`SetDeadline`、`Close`。
  - AES-256-GCM：`SHA256("fardesk-udp-v1"|password|clientSalt|serverSalt)`，nonce=方向+序号，AAD=session。
  - 导出：`ListenUDP`、`DialUDP`、`UDPAddr`、`Method() == "udp"`。
- [x] 新建 `internal/transport/udp_test.go`
  - 127.0.0.1 回环：握手、双向 1MB 数据校验、帧顺序、关闭。
- 验收：`go test ./internal/transport` 通过。

## T2 接入主控端与 agent

- [x] `internal/ui/app.go`：`udpLn` 字段；`initNetwork()` 监听 `ListenPort+2`；接入 accept 协程；`shutdown()` 关闭。
- [x] `cmd/agent/main.go`：版本 `0.8.2`；`-mode` 支持 `tcp/udp/quic/auto`；`auto` 顺序 `quic→udp→tcp`；UDP 拨号使用 `UDPAddr(*server)` 与 `*pass`。
- [x] `internal/transport/tcp.go`、`internal/proto/proto.go` 注释同步。
- 验收：`go build ./...` 通过，主控端启动日志出现 UDP 监听。

## T3 移除 P2P 传输协议写法，文档改为组网模型

- [x] `internal/store/store.go`、`deploy.go`、`share.go`、`autostart_windows.go`、`agentcfg.go`：取值改为 `tcp/udp/quic/auto`。
- [x] `internal/ui/dialogs.go`：协议下拉四项；`formatDetails` 删除 `p2p` 分支。
- [x] `cmd/agent/ui_windows.go`：四项下拉。
- [x] `zh-CN.json` / `en-US.json`：删除 `settings.transport.p2p`，新增 `settings.transport.udp`，更新提示。
- [x] `README.md`：新增「P2P 组网模型」章节（对等通信、跨层概念、反向直连、无中继），删除协议表/设置里的 P2P。
- 验收：`grep -ri p2p` 仅命中 README 组网模型章节。

## T4 悬浮可拖动、可隐藏工具条

- [x] `internal/ui/app.go`：网格改两行（视频容器 + 信息栏）。
- [x] 视频容器无布局，远程画面铺满；工具条为悬浮子控件（`SetBoundsPixels`）。
- [x] 拖动手柄 `⠿` + 空白区拖动，`SetCapture` 光标差分移动，夹取到视频区域。
- [x] 新增隐藏按钮 `✕`；底部「工具条」按钮恢复/隐藏。
- [x] 位置运行期记忆、新会话重置为显示、主题刷新底色。
- [x] 新增 i18n `session.toolbar.show/hide/drag`。
- 验收：手动运行 `dist/FarDesk.exe`，工具条可拖、可隐藏、可恢复。

## T5 项目整理

- [x] 删除 `assets/app.png`，README 删除对应说明。
- [x] 保留 `build.bat`（单文件分发必需）与 `cmd/build`（IDE 打包入口）。
- [x] README 更新项目结构树与构建说明。
- 验收：结构树与磁盘一致，`go build ./...` 通过。

## T6 版本、验证、打包、提交

- [x] `internal/ui/app.go` `Version` 与 `cmd/agent/main.go` `agentVersion` = `0.8.2`。
- [x] `gofmt -w`；`go build ./...`；`go test ./internal/... ./cmd/...`；JSON 校验。
- [x] `.\build.bat` 产出双架构产物。
- [x] `git add -A` + 提交：`feat: 新增 UDP 可靠传输与可拖拽会话工具条`。
- [x] `git status --short`、`git log --oneline -2`、`git fsck` 复核。
