# FarDesk 0.8.2 规格：传输协议重构 / P2P 组网模型 / 项目整理 / 悬浮工具条

## 1. 目标

1. 传输协议固定为 **TCP / UDP / QUIC / 自动** 四种，删除把 P2P 当作传输协议的所有写法。
2. P2P 重新定义为**组网模型**（对等通信模式、跨层架构概念、对等网络），写入文档与设置提示：受控端主动反向直连主控端，点对点通信，不经过中继服务器。
3. 新增可用的 UDP 传输（不是仅加下拉项），并保证控制、输入、视频帧可靠有序。
4. 整理 `far-desk` 项目结构与无用文件，说明 `build.bat` 的作用。
5. 远程会话工具条改为**悬浮、可拖动、可隐藏/恢复**。
6. 版本号升至 `0.8.2`，编译测试通过后打包并提交 Git。

## 2. 关键决策

### 2.1 传输协议集合

| 值 | 显示 | 行为 |
| --- | --- | --- |
| `tcp` | TCP（稳定兼容） | 仅 TCP |
| `udp` | UDP（可靠 UDP，低延迟） | 仅自研可靠 UDP |
| `quic` | QUIC（加密低延迟） | 仅 QUIC（UDP 承载，内建 TLS1.3） |
| `auto` | 自动（QUIC → UDP → TCP） | 依次尝试，成功即停 |

- 主控端始终同时监听 TCP（`ListenPort`）、QUIC（`ListenPort/UDP`）、可靠 UDP（`ListenPort + 2/UDP`）。
- agent 的 `hello.Transport` 记录用户选择的模式（`tcp/udp/quic/auto`）；连接详情 `Protocol` 显示实际承载（`TCP/UDP/QUIC`），`Mode=auto` 时显示 `AUTO / 实际协议`。
- P2P 不再出现在任何协议下拉框、`-mode` 取值、`deploy` 校验中。

### 2.2 自研可靠 UDP（`internal/transport/udp.go`）

- 端口：`transport.UDPPortOffset = 2`，即主控端口 + 2（默认 48731 → 48733）；agent 用 `transport.UDPAddr(server)` 推导。超过 65535 时不启动 UDP，日志提示，自动模式回退。
- 握手：`SYN`(客户端 16 字节 salt) → `SYNACK`(服务端 16 字节 salt) → 双方派生密钥。
- 加密：`AES-256-GCM`，密钥 `SHA256("fardesk-udp-v1" | password | clientSalt | serverSalt)`；nonce = 方向字节 + 序号；AAD = session ID。明文不落网。
- 包头 16 字节：magic `0x4644` / version / type / session(4) / seq(4) / len(2) / reserved(2)。
- 可靠性：序号 + 逐包 ACK、乱序缓存按序交付、未确认重传（150ms 起指数退避，最多 10 次）、发送窗口 256 包、分片 1100 字节、`FIN` 关闭、重复包去重。
- 接口：`ListenUDP(addr, password)` / `(*UDPListener).Accept()` / `UDPListener.Close()`、`DialUDP(addr, password, timeout)`、`Method() == "udp"`，实现 `proto.FrameConn`。
- 限制：无拥塞控制，定位局域网/可控网络；UDP 端口需放行。

### 2.3 悬浮工具条

- 会话窗口网格改为两行：视频容器 + 底部信息栏；工具条不再占固定行。
- 视频容器无布局，手动定位：远程画面铺满，工具条作为其子控件悬浮在上层。
- 工具条含拖动手柄（`⠿`）、画质、声音、设置、文件、隐藏（`✕`）、断开。
- 拖动：手柄或工具条空白处按下 → `SetCapture` + 屏幕坐标差移动 → 限制在视频区域内；会话窗口缩放时自动夹取。
- 隐藏：`✕` 隐藏工具条；底部信息栏新增「工具条」按钮恢复/再次隐藏。
- 位置在本次运行内记忆；新会话默认顶部居中，重置为显示状态。
- 主题切换时同步工具条底色（`Surface`）。

### 2.4 项目整理

- 保留 `build.bat`：它是唯一同时产出 `internal/deploy/agentbin/*.exe`（内嵌 agent，单文件分发）与 `dist/FarDesk.exe`/`FarDesk-x86.exe` 的构建入口；IDE 的 `cmd/build`（`.run/build.run.xml`）也调用它。**有用，保留。**
- 删除 `assets/app.png`（代码/构建均未引用，仅设计母版），README 同步删除该说明；保留 `assets/app.ico`（rsrc 图标源）。
- `.idea/` 已被 `.gitignore` 忽略，保留为用户本地 IDE 配置；`dist/` 与 `agentbin/*.exe` 为构建产物，构建时覆盖。
- README 更新项目结构树、传输说明、`-mode` 表、UDP 端口规则、P2P 组网模型章节。

## 3. 精确改动清单

### 新增

- `internal/transport/udp.go`：可靠 UDP 实现（含监听、拨号、加密、重传、有序交付、端口推导）。
- `internal/transport/udp_test.go`：回环测试（握手、双向帧、大帧完整性与关闭）。

### 修改

- `internal/transport/tcp.go`：包注释去掉「仅 TCP/阶段一」表述。
- `internal/proto/proto.go`：`FrameConn` 注释改为「TCP / UDP / QUIC 均实现」。
- `internal/ui/app.go`
  - `Version = "0.8.2"`；`App` 增加 `udpLn *transport.UDPListener`、`sessVideo`、工具条手柄/隐藏/恢复按钮、位置与显隐字段。
  - `initNetwork()` 监听 UDP（`ListenPort + transport.UDPPortOffset`，密码 `settings.PairKey`）；`startAcceptLoops` 增加 `go accept(a.udpLn)`；`shutdown()` 关闭。
  - `buildSessionWindow()` 改为「视频容器 + 悬浮工具条 + 信息栏」；新增 `layoutSessionVideo()`、拖动与显隐方法。
  - `applyTheme` 刷新工具条底色；`retranslate` 刷新新增按钮文字。
- `cmd/agent/main.go`
  - `agentVersion = "0.8.2"`；`-mode` 说明改为 `tcp / udp / quic / auto`。
  - 校验放行 `udp`；连接顺序：单协议直连，`auto` 为 `quic, udp, tcp`；拨号分支增加 `transport.DialUDP(transport.UDPAddr(...), *pass, 5s)`。
- `internal/store/store.go`：`Transport` 注释与校验改为 `tcp/udp/quic/auto`。
- `internal/deploy/deploy.go` / `internal/deploy/share.go` / `cmd/agent/autostart_windows.go`：模式校验放行 `udp`，删除 `p2p`。
- `internal/agentcfg/agentcfg.go`：`Mode` 注释同步。
- `internal/ui/dialogs.go`：设置页协议列表 `tcp/udp/quic/auto`；`formatDetails` 删除 `p2p` 分支，保留 `auto` 前缀。
- `cmd/agent/ui_windows.go`：协议下拉改为四选项（TCP/UDP/QUIC/自动）。
- `internal/i18n/assets/i18n/zh-CN.json`、`en-US.json`
  - 删除 `settings.transport.p2p`；新增 `settings.transport.udp`；更新 TCP/QUIC/自动文案与 `settings.transport.tip`（P2P 组网模型 + UDP 端口 +2）。
  - 新增 `session.toolbar.show`、`session.toolbar.hide`、`session.toolbar.drag`。
- `README.md`：传输特性、设置项、`-mode` 表、项目结构、构建说明、P2P 组网模型章节、UDP 限制。

### 删除

- `assets/app.png`。

## 4. 验收与验证

1. `gofmt -w` 所有改动文件；`go build ./...` 通过（Go 1.20.14，`CGO_ENABLED=0`）。
2. `go test ./internal/transport ./internal/... ./cmd/...` 通过；UDP 回环测试覆盖 >=1MB 数据双向传输。
3. `zh-CN.json` / `en-US.json` JSON 解析通过。
4. `.\build.bat` 成功产出 `dist/FarDesk.exe`、`dist/FarDesk-x86.exe`，并刷新 `internal/deploy/agentbin/`。
5. 手动/静态检查：
   - 全局搜索 `p2p` 仅存在于 README 的「组网模型」章节与历史提交说明；
   - 设置页与受控端界面下拉为 TCP/UDP/QUIC/自动；
   - 会话窗口工具条可拖动、可隐藏、可由底部「工具条」恢复。
6. `git add -A` 提交，提交信息不含弯引号；`git status --short`、`git log --oneline -2`、`git fsck` 复核。

## 5. 风险

- 可靠 UDP 为自研实现，不做拥塞控制；弱网/高丢包下可能吞吐下降，默认 `tcp` 不受影响。
- UDP 使用 `ListenPort + 2`，防火墙需同时放行该 UDP 端口；端口冲突时仅 UDP 不可用，自动模式回退 TCP。
- UDP 加密为口令派生 PSK，口令本身不传输；口令为空时等同无身份校验（握手仍会失败）。
