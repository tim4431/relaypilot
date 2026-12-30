# RelayPilot

按客户端为 Syncthing 或其他 TCP 服务选择 Tailscale 路径。默认优先使用 **Peer Relay**，中继失效后回到直连，两者都不可用时保留 DERP。中继恢复后可以自动切回。支持 Linux、Windows 和 Docker Compose。

RelayPilot 是独立的应用代理。它只控制发给本地监听端口的 TCP 流，不会修改宿主机 tailscaled、系统路由或防火墙。两个独立的 [tsnet](https://tailscale.com/docs/reference/tsnet-server-api) 进程使用两个节点身份，分别观察禁直连和标准选路下的可用路径。这是实验性实现，依赖 Tailscale 的内部调试变量。

![RelayPilot 演示界面，使用模拟节点和示例地址](docs/demo.png)

## 启动

从 [Releases](https://github.com/tim4431/relaypilot/releases) 下载对应系统的压缩包并解压，或从源码编译。打开 <http://127.0.0.1:18787/> 查看中文控制台。

| 环境 | 命令 |
|---|---|
| Windows PowerShell | `.\relaypilot.exe` |
| Linux | `./relaypilot` |
| 只体验界面，不注册节点 | 在程序后加 `--demo` |
| 本地编译 | Go 1.27.4 或更高版本，执行 `go build .` |

### Docker Compose 与 Syncthing

~~~sh
git clone https://github.com/tim4431/relaypilot.git
cd relaypilot
docker compose up -d --build
docker compose ps
~~~

- [RelayPilot](http://127.0.0.1:18787/) 和 [Syncthing](http://127.0.0.1:18384/) 仅发布到宿主回环地址。先给 Syncthing GUI 设置密码。示例创建独立的 Syncthing 实例和数据卷，不会自动导入已有配对与文件。
- 已有 Syncthing 时，可将 `relaypilot` 服务加入同一 Compose 网络，保留一个固定的代理地址。示例使用 `172.29.247.11`。如与其他网络冲突，请同时修改子网、容器地址和 `--listen-host`。转发端口不需要发布到公网。
- 只启动代理可用 `docker compose up -d --build relaypilot`。单独体验界面可先设置环境变量 `RELAYPILOT_DEMO=true`。演示模式不会监听任何转发端口，退出后不会保存模拟数据。
- 下载 Linux amd64 预编译包后，也可以把二进制放到 `dist/relaypilot`，确保可执行，在相同架构的 Linux 容器中使用 `ARTIFACT=prebuilt docker compose up -d --build`。默认 Dockerfile 从源码构建。
- 停止时使用 `docker compose down`。保留命名卷，其中存有注册身份、规则和 Syncthing 数据。

## 首次接入

1. 在控制台分别登录 `relaypilot-auto` 和 `relaypilot-relay`，加入与目标、Peer Relay 相同的 tailnet。需要审批时等待两个节点均已连接。可以使用完全独立于宿主 Tailscale 的身份。
2. 两个节点都要获得访问目标 TCP 端口的权限。确保已有 Peer Relay 的 UDP 端点对通信双方可达，且中继授权覆盖新节点或对应目标。参考 [Peer Relay 设置和 grants](https://tailscale.com/docs/features/peer-relay)。单独授予中继能力不会授予访问业务端口的权限。
3. 在“添加客户端”里选择目标设备的 Tailscale IPv4、远端端口和唯一的本地监听端口。只接受 100.64.0.0/10 范围内的真实 Tailscale 对端。代理会在实际拨号前检查当前节点的对端表。
4. 在**发起同步的 Syncthing** 中，编辑对应远程设备的“高级 → 地址”，只保留控制台显示的一个 TCP 地址，去掉 `dynamic`、QUIC 和其他候选。为该设备设置“操作 → 高级 → 设备 → Allowed Networks”，仅允许实际代理地址的 /32，限制反向连接绕过代理。远端应允许来自两个 Tailscale 身份的 TCP 连接。两端仍使用原有 Syncthing Device ID 和 TLS。
5. 暂停再恢复该设备，传输测试文件。对照本面板的连接数、累计流量和 Syncthing 的连接地址。后续修改路由策略只需操作本面板。其他设备可以保持各自的原有配置。

| 示例客户端 | 目标 | Compose 中的 Syncthing 设备地址 | 本机原生设备地址 |
|---|---|---|---|
| 远程 NAS | `100.80.0.21:22000` | `tcp://172.29.247.11:23001` | `tcp://127.0.0.1:23001` |
| 工作站 | `100.80.0.22:22000` | `tcp://172.29.247.11:23002` | `tcp://127.0.0.1:23002` |

上表示例的 Allowed Networks 在 Compose 中为 `172.29.247.11/32`，原生同机运行时为 `127.0.0.1/32`。请按实际部署确认地址。参见 [Syncthing 网络限制](https://docs.syncthing.net/advanced/device-allowednetworks.html)。

## 选路行为

| 策略 | 工作方式 |
|---|---|
| 优先 Peer Relay | 比较两个通道的探测结果，按 Peer Relay → 直连 → DERP 排序。首次 TCP 拨号失败还会尝试另一通道。 |
| 最低延迟 | 比较两个通道的探测 RTT，包含 DERP。切换要求新通道延迟至少降低约 15%。 |
| Tailscale 自动选路 | 只通过标准通道转发，由 Tailscale 选择路径。 |
| 禁止直连 | 只通过设有 `TS_DEBUG_NEVER_DIRECT_UDP=true` 的通道转发。Peer Relay 不可用时仍可能走 DERP。 |

**切换会关闭该规则原有 TCP 流。** 连接由 Syncthing 等客户端重新建立，不支持无缝迁移。默认每轮探测完成后等 15 秒，连续两次选中新通道才自动切换。手动探测可立即改变选择。首选通道 TCP 拨号失败而另一通道成功时，会有 45 秒冷却期。Tailscale 自身也需要重新发现中继，恢复可能要几十秒或更长。

面板每 3 秒更新。路径标签是 Tailscale 探测的结果，连接数和累计字节是应用代理的实测值。空闲时也有少量探测流量。流量计数随规则重建或程序重启归零。当前不主动跑带宽测试，不按带宽排名，不强制指定一台中继，不接管 UDP、QUIC 或设备间其他流量。

Tailscale 仍可能在同一通道内切换底层路径。[调试变量](https://github.com/tailscale/tailscale/blob/v1.106.6/wgengine/magicsock/debugknobs.go#L63-L66) 没有兼容性保证。请勿将路径偏好当作安全隔离或禁止 DERP 的机制。升级后请复测。

## 管理和存储

- `--dir` 控制私有状态目录，默认在系统用户配置目录的 relaypilot 子目录，容器使用 /data。该目录包含两个节点身份和 routes.json，请不要公开、提交或复用为多个并行实例。
- `--listen-host` 控制 TCP 转发监听地址，原生默认 127.0.0.1。只把监听端口交给可信应用使用。不要绑定到不受信任的网络。
- `--interval=15s` 控制探测间隔，支持 3s 到 10m。`--hostname` 设置节点名称前缀。
- 默认用浏览器完成两次登录。无人值守环境可分别设置 `RELAYPILOT_AUTO_KEY_FILE` 和 `RELAYPILOT_RELAY_KEY_FILE` 指向仅进程可读的注册密钥文件，容器中需自行只读挂载。已有节点身份优先使用持久化数据。
- 面板默认仅供受信任的单用户本机使用，能显示登录链接并更改代理规则。多用户机器建议设置 `RELAYPILOT_PASSWORD_FILE` 指向至少 12 字节的私有密码文件，以用户名 `admin` 登录。不要在公网发布面板。远程管理可用 SSH 本地端口转发。
- 应用不要求挂载 Docker socket、宿主 tailscaled socket 或 /dev/net/tun。运行环境应支持普通用户进程及 UDP 出站连接。

## 测试

~~~sh
go test ./...
go vet ./...
go test -tags integration -count=1 -timeout 180s -v .
~~~

集成测试启动临时 Tailscale 测试控制器、DERP、STUN、Peer Relay、TCP 回显端和两个独立的 tsnet 子进程。用实际 TCP 流量验证中继优先、停服回落直连和恢复中继。测试核对目标接收计数和中继双向转发字节，不需要提供账号。

浏览器测试只允许访问本机演示模式。在另一个终端启动 `./relaypilot --demo`，再运行 `npm install --ignore-scripts --no-save playwright-core@1.58.2` 和 `node tests/browser.cjs`。默认使用 Chrome，可以通过 `CHROME_BIN` 指定 Chromium 路径。测试会写出一张只含演示数据的 demo.png。
