# RelayPilot

为每台 Syncthing 客户端单独选择 Tailscale 路径。默认优先使用 **Peer Relay**，中继不可用时尝试直连，两者都不可用时保留 DERP。中继恢复后自动切回。也可以让某些设备始终使用 Tailscale 默认选路，或按延迟选择。

RelayPilot 在发起连接的一端运行，只处理交给它的 TCP 流量。支持 Windows、Linux 和 Docker。无需修改宿主机的 Tailscale、路由或防火墙。

![使用模拟设备展示的 RelayPilot 路径控制台](docs/demo.png)

[展开查看双通道](docs/detail.png) · [手机界面](docs/mobile.png) · [带宽测速](docs/speed.png)

## Docker 快速启动

新安装用一份 [compose.yaml](https://raw.githubusercontent.com/tim4431/relaypilot/v0.3.0/compose.yaml) 启动 RelayPilot 和独立的 Syncthing 实例。**已有部署请先看[升级说明](#已有部署如何升级)**，直接切换到空目录会让两个服务以全新身份启动。

~~~sh
mkdir relaypilot && cd relaypilot &&
curl -fL https://raw.githubusercontent.com/tim4431/relaypilot/v0.3.0/compose.yaml -o compose.yaml &&
docker compose up -d
~~~

打开 [RelayPilot 控制台](http://127.0.0.1:18787/) 和 [Syncthing 管理页](http://127.0.0.1:18384/)。请先为 Syncthing 设置管理密码。两个容器共享网络命名空间，Syncthing 可直接通过 `127.0.0.1` 访问代理。只向宿主回环地址发布管理端口，无需发布各设备的代理端口。

默认将数据直接写到 Compose 文件旁的两个目录，无需创建命名卷。

| 主机目录 | 容器目录 | 保存内容 |
|---|---|---|
| `./data/relaypilot` | `/data` | 两个 Tailscale 节点的身份与转发规则 |
| `./data/syncthing` | `/var/syncthing` | Syncthing 配置、设备身份和该目录下的同步文件 |

自定义路径时修改对应挂载行冒号左侧的目录，例如 `/srv/relaypilot:/data`。

默认模板用 `user: "0:0"` 初始化目录，随后降权运行 RelayPilot。仅当 `/data` 为空且属于 root 时，启动程序会把该目录设为 `10001:10001`、权限 `0700`。预建目录若由普通用户拥有，程序沿用该用户的 UID。已有数据的 root 目录需允许 UID 10001 读写。

**不要公开、提交或同步整个 `data` 目录**，其中有设备私钥。使用远程 Docker 或独立虚拟机时，请在运行 Docker 引擎的机器上准备目录，详见 [Docker 绑定挂载](https://docs.docker.com/engine/storage/bind-mounts/)。

[GHCR 镜像](https://github.com/tim4431/relaypilot/pkgs/container/relaypilot) 提供 `ghcr.io/tim4431/relaypilot:0.3.0` 和 `:latest`，支持 Linux amd64 和 arm64。模板固定使用 0.3.0。执行 `docker compose down` 停止项目，映射目录会保留。

只想体验界面时，可单独启动演示容器。它不会注册节点、创建真实转发、主动测速或保存模拟规则。

~~~sh
docker run --rm -p 127.0.0.1:18787:18787 -e RELAYPILOT_DEMO=true ghcr.io/tim4431/relaypilot:0.3.0
~~~

## Windows 和 Linux

从 [Releases](https://github.com/tim4431/relaypilot/releases) 下载对应系统的压缩包并解压。在 PowerShell 中运行 `.\relaypilot.exe`，在 Linux 中运行 `./relaypilot`。打开 <http://127.0.0.1:18787/>。加上 `--demo` 可体验演示模式。原生程序与 Syncthing 在同一台机器上运行时，代理地址与新版 Compose 相同。

## 接入第一台设备

假设本地 Syncthing 要连接远程 NAS，NAS 的 Tailscale IPv4 为 `100.80.0.21`，同步端口为 TCP 22000。

1. 点击控制台右上角的节点菜单，分别登录 `relaypilot-auto` 和 `relaypilot-relay`，让两个节点加入 NAS 和 Peer Relay 所在的 tailnet。按需批准新节点。
2. 允许两个节点访问 NAS 的 TCP 22000。检查 [Peer Relay 授权和 UDP 端口](https://tailscale.com/docs/features/peer-relay)，确认中继授权覆盖新节点或目标，且双方均可访问中继实际监听的 UDP 端点。中继授权与业务端口权限需要分别配置。
3. 点击「添加客户端」，填写 NAS 的地址 `100.80.0.21`、目标端口 `22000` 和本地监听端口 `23001`。保留默认的优先 Peer Relay 策略，保存后点击代理端口即可复制完整地址。每个目标分配一个未使用的本地端口，例如下一台用 `23002`。
4. 在**发起连接的 Syncthing** 中，编辑 NAS 对应的远程设备。将「高级 → 地址」改为刚复制的 `tcp://127.0.0.1:23001`，移除 `dynamic`、QUIC 和其他候选。再到「操作 → 高级 → 设备」找到该设备的 `Allowed Networks`，只填 `127.0.0.1/32`，限制其他来源反向连入。此设置仅用于该设备，详见 [Syncthing 网络限制](https://docs.syncthing.net/advanced/device-allowednetworks.html)。
5. 暂停再恢复该设备，传输一个测试文件。确认 Syncthing 显示代理地址，控制台的连接数和流量也在变化。两端仍使用原有 Syncthing Device ID 和 TLS。以后切换策略只需操作 RelayPilot。

目标必须是当前通道中可见的 Tailscale 对端，使用 `100.64.0.0/10` 范围内的 IPv4。远端若设置了来源限制，需允许两个 RelayPilot 节点的 Tailscale 地址。

## 查看路径与切换策略

在客户端列表按名称、IP 或端口搜索，也可以按 Peer Relay、直连或 DERP 筛选。展开设备行，比较中继通道与标准通道的最近探测结果和往返延迟。路径来自采样，连接数和累计流量来自实际 TCP 转发。规则重建或程序重启会重置流量计数。

| 策略 | 选择方式 |
|---|---|
| 优先 Peer Relay | 依次选择 Peer Relay、直连、DERP。首选通道 TCP 拨号失败时尝试另一通道。 |
| 最低延迟 | 比较两个通道的往返延迟，DERP 也会参与。常规自动切换要求新通道至少快约 15%。 |
| 自动选路 | 只使用标准通道，由 Tailscale 选择路径。 |
| 禁止直连 | 只使用中继通道，Peer Relay 不可用时仍可能走 DERP。 |

**切换通道会断开该规则已有的 TCP 流，应用需要重连。** 默认每轮探测后等待 15 秒，自动切换通常需要连续两轮确认。手动探测可以立即改变选择。首选通道 TCP 拨号失败、备用通道成功时有 45 秒冷却期。

两个独立的 [tsnet](https://tailscale.com/docs/reference/tsnet-server-api) 进程分别运行标准通道和中继通道。中继通道使用实验性 [`TS_DEBUG_NEVER_DIRECT_UDP`](https://github.com/tailscale/tailscale/blob/v1.106.6/wgengine/magicsock/debugknobs.go#L63-L66)，升级后请复测。Tailscale 仍可在通道内部更换路径。当前不锁定特定中继，不禁止 DERP，也不转发 UDP 或 QUIC。

## 查看吞吐量与主动测速

**日常传输**　面板按相邻两次刷新之间的转发字节数和实际间隔，计算每台设备的上传与下载速率（Mbps）。无需安装接收器。空闲时速率为零，单次同步速度还会受磁盘、文件大小和应用限速影响。

**主动测速**　可以点击行末的仪表盘图标，分别测试中继通道和标准通道，比较实际 TCP 吞吐量。

1. 在远端设备上确认系统 Tailscale 已连接，并允许两个 RelayPilot 节点通过 tailnet 访问远端 TCP 18788。只向需要测速的节点授权，无需对公网开放端口。
2. 在**远端设备**上运行本机版接收器，将示例 IP 替换为远端自己的 Tailscale IPv4。Linux 使用 `./relaypilot --speed-server 100.80.0.21`，Windows PowerShell 使用 `.\relaypilot.exe --speed-server 100.80.0.21`。接收器使用现有 Tailscale 地址，不会注册新节点。运行 5 分钟后自动退出，也可按 `Ctrl+C` 提前停止。
3. 在发起端选择一个通道测试上传和下载，再测试另一通道。每个通道单向最多传输 16 MiB，两个通道双向合计最多 64 MiB。测速会占用链路带宽，建议避开大文件同步。

对照测速前后的探测结果判断路径。通道内部可能换路，前后结果一致也不能保证全程使用同一路径。测速不会主动切换业务通道，结果仅供手动选路参考，当前不按带宽自动排名。

## 已有部署如何升级

### 沿用原命名卷

先备份配置和数据，确认原项目名、卷名和自定义挂载。按原部署方式选择一个模板，在原项目目录中执行 `docker compose -f 文件名 up -d`，后续操作沿用同一文件和原项目名（如有 `-p`）。

| 原部署 | 0.3.0 升级模板 | Syncthing 设备地址示例 |
|---|---|---|
| 0.2 共享网络 | [compose.volumes.yaml](https://raw.githubusercontent.com/tim4431/relaypilot/v0.3.0/compose.volumes.yaml) | `tcp://127.0.0.1:23001` |
| 0.1 固定网桥 | [compose.legacy.yaml](https://raw.githubusercontent.com/tim4431/relaypilot/v0.3.0/compose.legacy.yaml) | `tcp://172.29.247.11:23001` |

两个兼容模板均保留 `pilot-state` 和 `syncthing-data` 命名卷。不要同时运行多份模板，也不要使用 `docker compose down -v` 删除原卷。

### 将命名卷迁移到目录

1. 备份原卷，停止两个服务。核对实际挂载的卷名，分别将 `pilot-state` 和 `syncthing-data` 的全部内容复制到空的 `./data/relaypilot` 和 `./data/syncthing`。保留隐藏文件、属主和权限，并单独处理自定义挂载。
2. 使用新版 [compose.yaml](compose.yaml) 启动两个服务。若从固定网桥迁移，将设备地址中的 `172.29.247.11` 改为 `127.0.0.1`，保留端口，并将 `Allowed Networks` 改为 `127.0.0.1/32`。
3. 核对两个 Tailscale 节点身份、转发规则、Syncthing 设备 ID 和同步目录，确认传输正常后再考虑清理原卷。若状态缺失，停止新服务并用原模板和原卷恢复。

### 接入自己的 Syncthing 容器

已有独立的 Syncthing Compose 项目时，保留原服务、数据卷、用户权限及其他设备配置。对于普通桥接网络，可以让 RelayPilot 共享现有 Syncthing 的网络。

1. 从 [默认模板](compose.yaml) 仅复制 `relaypilot` 服务到现有项目，并确认 `./data/relaypilot` 指向独立的私有目录。
2. 删除 `relaypilot` 的整个 `ports` 配置，加入 `network_mode: service:syncthing`，其中 `syncthing` 替换为现有服务名。在原 Syncthing 服务的 `ports` 下追加 `"127.0.0.1:18787:18787"`，保留原管理页端口。
3. 执行 `docker compose up -d`，再按首次接入步骤为所需设备设置回环代理地址。

共享网络的容器可以互访本地端口，请只与受信任的服务共享。不要把正在使用的 8384、18787 或 22000 分配给新规则。若原 Syncthing 使用 `network_mode: host`，建议在宿主机原生运行 RelayPilot。容器的 `--container` 参数会让管理页监听所有容器接口，直接共享宿主网络可能将管理页暴露到局域网。

## 管理与安全

- 控制台能够显示登录链接和更改规则。多用户环境建议设置 `RELAYPILOT_PASSWORD_FILE`，指向至少 12 字节的私有密码文件，用户名为 `admin`。远程管理请用 SSH 本地转发。容器健康检查访问 `/healthz`，仅表示管理进程响应正常。
- 无人值守部署可分别设置 `RELAYPILOT_AUTO_KEY_FILE`、`RELAYPILOT_RELAY_KEY_FILE`。容器中的密码和注册密钥应只读挂载，确保运行用户可读。已有节点身份优先使用持久化状态。
- `--dir` 指定私有状态目录，默认在系统用户配置目录下的 `relaypilot`，容器内为 `/data`。不要共享或公开此目录。无需挂载 Docker 套接字、宿主 Tailscale 套接字或 TUN 设备。
- `--listen-host` 指定 TCP 代理监听地址，默认为 `127.0.0.1`。`--interval` 设置探测间隔，允许 `3s` 至 `10m`。`--hostname` 设置节点名称前缀。

## 开发与验证

源码构建需要 Go 1.27.4 或更高版本。在源码目录运行以下命令。

~~~sh
go build .
go test ./...
go vet ./...
go test -tags integration -count=1 -timeout 180s -v .
~~~

集成测试使用临时控制器、DERP、STUN、Peer Relay、TCP 回显端和两个独立的 tsnet 子进程，验证双通道测速、中继优先、失效回退直连和恢复中继，无需账号。浏览器测试需先运行 `./relaypilot --demo`，再在另一终端执行 `npm install --ignore-scripts --no-save playwright-core@1.58.2` 和 `node tests/browser.cjs`。默认使用 Chrome，可通过 `CHROME_BIN` 指定 Chromium。

本地构建镜像使用 `docker build -t relaypilot:local .`。如已有目标架构的静态 Linux 二进制，将其放在 `dist/relaypilot`，执行 `docker build --build-arg ARTIFACT=prebuilt -t relaypilot:local .`。
