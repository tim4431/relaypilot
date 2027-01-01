# RelayPilot

为每台 Syncthing 客户端单独选择 Tailscale 路径。默认优先使用 **Peer Relay**，中继不可用时尝试直连，两者都不可用时保留 DERP。中继恢复后自动切回。也可以让某些设备始终使用 Tailscale 默认选路，或按延迟选择。

RelayPilot 在发起连接的一端运行，只处理交给它的 TCP 流量。支持 Windows、Linux 和 Docker。无需修改宿主机的 Tailscale、路由或防火墙。

![使用模拟设备展示的 RelayPilot 路径控制台](docs/demo.png)

[展开查看双通道](docs/detail.png) · [手机界面](docs/mobile.png)

## Docker 快速启动

新安装只需 Docker Compose 和一份 [compose.yaml](https://raw.githubusercontent.com/tim4431/relaypilot/v0.2.0/compose.yaml)。它会启动 RelayPilot 和一个独立的 Syncthing 实例。**已经部署过 RelayPilot 或已有 Syncthing 数据的用户，请先看下方的迁移说明。**

~~~sh
mkdir relaypilot && cd relaypilot &&
curl -fL https://raw.githubusercontent.com/tim4431/relaypilot/v0.2.0/compose.yaml -o compose.yaml &&
docker compose up -d &&
docker compose ps
~~~

打开 [RelayPilot 控制台](http://127.0.0.1:18787/) 和 [Syncthing 管理页](http://127.0.0.1:18384/)。请先为 Syncthing 设置管理密码。两个容器共享网络命名空间，Syncthing 可直接通过 `127.0.0.1` 访问代理。只向宿主回环地址发布管理端口，无需发布各设备的代理端口。

[GHCR 镜像](https://github.com/tim4431/relaypilot/pkgs/container/relaypilot) 提供 `ghcr.io/tim4431/relaypilot:0.2.0` 和 `:latest`，支持 `linux/amd64` 与 `linux/arm64`。示例固定使用 0.2.0。停止项目用 `docker compose down`，保留命名卷。**不要加 `-v`**，卷内有登录身份、转发规则和同步数据。

只想体验界面时，可单独启动演示容器。它不会注册节点、创建真实转发或保存模拟规则。

~~~sh
docker run --rm -p 127.0.0.1:18787:18787 -e RELAYPILOT_DEMO=true ghcr.io/tim4431/relaypilot:0.2.0
~~~

## Windows 和 Linux

从 [Releases](https://github.com/tim4431/relaypilot/releases) 下载对应系统的压缩包并解压。在 PowerShell 中运行 `.\relaypilot.exe`，在 Linux 中运行 `./relaypilot`。打开 <http://127.0.0.1:18787/>。加上 `--demo` 可体验演示模式。原生程序与 Syncthing 在同一台机器上运行时，代理地址与新版 Compose 相同。

## 接入第一台设备

假设本地 Syncthing 要连接远程 NAS，NAS 的 Tailscale IPv4 为 `100.80.0.21`，同步端口为 TCP 22000。

1. 在控制台分别登录 `relaypilot-auto` 和 `relaypilot-relay`，让两个节点加入 NAS 和 Peer Relay 所在的 tailnet。按需批准新节点。
2. 允许两个节点访问 NAS 的 TCP 22000。检查 [Peer Relay 授权和 UDP 端口](https://tailscale.com/docs/features/peer-relay)，确认中继授权覆盖新节点或目标，且双方均可访问中继实际监听的 UDP 端点。中继授权与业务端口权限需要分别配置。
3. 点击「添加客户端」，填写 NAS 的地址 `100.80.0.21`、目标端口 `22000` 和本地监听端口 `23001`。保留默认的优先 Peer Relay 策略，保存后点击复制地址。每个目标分配一个未使用的本地端口，例如下一台用 `23002`。
4. 在**发起连接的 Syncthing** 中，编辑 NAS 对应的远程设备。将「高级 → 地址」改为刚复制的 `tcp://127.0.0.1:23001`，移除 `dynamic`、QUIC 和其他候选。再到「操作 → 高级 → 设备」找到该设备的 `Allowed Networks`，只填 `127.0.0.1/32`，限制其他来源反向连入。此设置仅用于该设备，详见 [Syncthing 网络限制](https://docs.syncthing.net/advanced/device-allowednetworks.html)。
5. 暂停再恢复该设备，传输一个测试文件。确认 Syncthing 显示代理地址，控制台的连接数和流量也在变化。两端仍使用原有 Syncthing Device ID 和 TLS。以后切换策略只需操作 RelayPilot。

目标必须是当前通道中可见的 Tailscale 对端，使用 `100.64.0.0/10` 范围内的 IPv4。远端若设置了来源限制，需允许两个 RelayPilot 节点的 Tailscale 地址。

## 查看路径与切换策略

按名称、IP 或端口搜索设备，或用路径筛选查看哪些设备正在使用 Peer Relay、直连或 DERP。点击设备行末的展开按钮，对比中继通道与标准通道的最近探测结果和往返延迟。路径来自采样，连接数和累计流量来自实际 TCP 转发。面板每 3 秒刷新一次，规则重建或程序重启会重置流量计数。

| 策略 | 选择方式 |
|---|---|
| 优先 Peer Relay | 依次选择 Peer Relay、直连、DERP。首选通道 TCP 拨号失败时尝试另一通道。 |
| 最低延迟 | 比较两个通道的往返延迟，DERP 也会参与。常规自动切换要求新通道至少快约 15%。 |
| 自动选路 | 只使用标准通道，由 Tailscale 选择路径。 |
| 禁止直连 | 只使用中继通道，Peer Relay 不可用时仍可能走 DERP。 |

**切换通道会断开该规则已有的 TCP 流，应用需要重连。** 默认每轮探测后等待 15 秒，自动切换通常需要连续两轮确认。手动探测可以立即改变选择。首选通道 TCP 拨号失败、备用通道成功时有 45 秒冷却期。

两个独立的 [tsnet](https://tailscale.com/docs/reference/tsnet-server-api) 进程分别运行标准通道和中继通道。中继通道使用实验性 [`TS_DEBUG_NEVER_DIRECT_UDP`](https://github.com/tailscale/tailscale/blob/v1.106.6/wgengine/magicsock/debugknobs.go#L63-L66)，升级后请复测。Tailscale 仍可在通道内部更换路径。当前不锁定特定中继、不禁止 DERP、不按带宽排名，也不转发 UDP 或 QUIC。

## 已有部署如何升级

### 保留 0.1 版网桥与地址

如果设备已经使用 `tcp://172.29.247.11:23001`，可下载 [compose.legacy.yaml](https://raw.githubusercontent.com/tim4431/relaypilot/v0.2.0/compose.legacy.yaml)。该文件沿用原来的网桥、固定地址和命名卷，可继续使用 `172.29.247.11/32`。先备份数据和原配置，确认原项目名、卷名与自定义挂载一致，再在原项目目录中执行以下命令。

~~~sh
curl -fL https://raw.githubusercontent.com/tim4431/relaypilot/v0.2.0/compose.legacy.yaml -o compose.legacy.yaml &&
docker compose -f compose.legacy.yaml up -d
~~~

后续操作也使用 `-f compose.legacy.yaml`。如果之前指定过项目名 `-p`，继续使用原项目名。两种模板默认都使用项目名 `relaypilot` 和卷 `pilot-state`、`syncthing-data`，请勿同时运行或删除原卷。

迁移到新版共享网络时，在原项目上切换模板并一起重建两个容器。逐个把设备地址中的 `172.29.247.11` 改成 `127.0.0.1`，保留端口，同时将 `Allowed Networks` 改为 `127.0.0.1/32`。暂停并恢复设备后验证连接。

### 接入自己的 Syncthing 容器

已有独立的 Syncthing Compose 项目时，保留原服务、数据卷、用户权限及其他设备配置。对于普通桥接网络，可以让 RelayPilot 共享现有 Syncthing 的网络。

1. 从 [默认模板](compose.yaml) 复制 `relaypilot` 服务和 `pilot-state` 卷声明到现有项目，不复制示例 Syncthing 服务。
2. 删除 `relaypilot` 的整个 `ports` 配置，加入 `network_mode: service:syncthing`，其中 `syncthing` 替换为现有服务名。在原 Syncthing 服务的 `ports` 下追加 `"127.0.0.1:18787:18787"`，保留原管理页端口。
3. 执行 `docker compose up -d`，再按首次接入步骤为所需设备设置回环代理地址。

共享网络的容器可以互访本地端口，请只与受信任的服务共享。不要把正在使用的 8384、18787 或 22000 分配给新规则。若原 Syncthing 使用 `network_mode: host`，建议在宿主机原生运行 RelayPilot。容器的 `--container` 参数会让管理页监听所有容器接口，直接共享宿主网络可能将管理页暴露到局域网。

## 管理与安全

- 控制台能够显示登录链接和更改规则。多用户环境建议设置 `RELAYPILOT_PASSWORD_FILE`，指向至少 12 字节的私有密码文件，用户名为 `admin`。远程管理请用 SSH 本地转发。容器健康检查访问 `/healthz`，仅表示管理进程响应正常。
- 无人值守部署可分别设置 `RELAYPILOT_AUTO_KEY_FILE`、`RELAYPILOT_RELAY_KEY_FILE`。容器中的密码和注册密钥应只读挂载，确保 UID 10001 可读。已有节点身份优先使用持久化状态。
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

集成测试使用临时控制器、DERP、STUN、Peer Relay、TCP 回显端和两个独立的 tsnet 子进程，验证中继优先、失效回退直连和恢复中继，无需账号。浏览器测试需先运行 `./relaypilot --demo`，再在另一终端执行 `npm install --ignore-scripts --no-save playwright-core@1.58.2` 和 `node tests/browser.cjs`。默认使用 Chrome，可通过 `CHROME_BIN` 指定 Chromium。

本地构建镜像使用 `docker build -t relaypilot:local .`。如已有目标架构的静态 Linux 二进制，将其放在 `dist/relaypilot`，执行 `docker build --build-arg ARTIFACT=prebuilt -t relaypilot:local .`。
