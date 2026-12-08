# 容器版部署（Docker 与 RouterOS）

Atom 容器版以单网卡旁路由形态运行，内置 AtomDNS、sing-box 与 mihomo，支持 `linux/amd64` 和 `linux/arm64`。

- 数据目录：`/opt/atom/data`（所有规则、节点、订阅和设置均持久化在此目录）
- 镜像来源：[Atom 发布频道](https://t.me/+G8jNQeGFNgE3YzZk)（Telegram）中的离线容器包 `atom-<版本>-container-{amd64,arm64}.tar`

---

## Docker（macvlan）

先导入离线容器包，导入后的镜像名为 `jasonxtt/atom:<版本>-<架构>`（如 `jasonxtt/atom:0.5.3-amd64`）：

```bash
docker load -i atom-<版本>-container-amd64.tar
```

```yaml
services:
  atom:
    image: jasonxtt/atom:<版本>-amd64          # 与上一步导入的镜像名一致
    container_name: atom
    restart: unless-stopped
    cap_add: [NET_ADMIN]
    sysctls:                                   # 启用“回包经主路由”时需要；保留无害
      - net.ipv4.conf.all.accept_redirects=0
      - net.ipv4.conf.eth0.accept_redirects=0  # 网卡名按容器内实际名称填写（通常为 eth0）
    volumes:
      - ./data:/opt/atom/data
    networks:
      lan:
        ipv4_address: 192.168.1.250
networks:
  lan:
    driver: macvlan
    driver_opts: {parent: eth0}
    ipam:
      config: [{subnet: 192.168.1.0/24, gateway: 192.168.1.1}]
```

按实际环境修改镜像标签、`parent`（宿主机网卡名）、局域网网段、网关和容器 IP 后启动：

```bash
docker compose up -d
docker logs atom    # 查看安装向导地址和 6 位安装码
```

在浏览器打开向导地址并输入 6 位安装码完成安装，装完会自动跳转到面板。然后在**主路由**上做两步配置：

1. 添加静态路由：将 FakeIP 网段（默认 `198.18.0.0/15`）指向容器 IP。
2. 将客户端的 DNS 服务器设为容器 IP（通常在主路由 DHCP 设置中修改）。

---

## RouterOS Container

要求 RouterOS 7.21 及以上版本（并已启用 `container` 软件包）。容器离线镜像约 255 MiB，展开后的 `root-dir` 约 256 MiB，建议将镜像与目录放在独立数据盘（如 `sata1` / `usb1`）。

支持两种接入方式：

| 接法 | 说明 | 回包特性 |
|---|---|---|
| 路由接法（推荐） | 为 `veth` 分配独立网段，客户端经 RouterOS 路由访问容器 | 去程与回程均经过 RouterOS，不会触发防火墙 `drop invalid` 误拦，无需开启“回包经主路由” |
| 网桥接法 | 将 `veth` 加入 LAN 网桥，容器拥有 LAN 同网段 IP | 与标准单网卡旁路由一致；若遇到主路由丢弃 `invalid` 回包，可在向导中开启“回包经主路由”并填 RouterOS LAN 地址 |

### 路由接法示例

```routeros
/interface veth add name=atom address=172.31.233.2/30 gateway=172.31.233.1
/ip address add address=172.31.233.1/30 interface=atom
/file add name=sata1/atom-data type=directory
/container mounts add list=atom src=/sata1/atom-data dst=/opt/atom/data
/container add name=atom file=sata1/atom-<版本>-container-amd64.tar interface=atom \
    root-dir=sata1/atom mountlists=atom logging=yes start-on-boot=yes
/container start atom

# 添加 FakeIP 静态路由（默认 198.18.0.0/15，按安装向导实际网段调整）
/ip route add dst-address=198.18.0.0/15 gateway=172.31.233.2
# 将 DHCP 下发的 DNS 指向容器地址
/ip dhcp-server network set [find] dns-server=172.31.233.2
```

### 网桥接法示例

```routeros
/interface veth add name=atom address=192.168.88.250/24 gateway=192.168.88.1
/interface bridge port add bridge=bridge interface=atom
# 其余 mounts、container add 与静态路由同上，地址替换为 192.168.88.250
```

容器启动后在 RouterOS 日志中查看安装向导地址和 6 位安装码，在浏览器打开完成配置。装完后面板地址即容器地址（如 `http://172.31.233.2/`）。

---

## 升级与重新配置

- **Docker 升级**：从频道下载新版 `.tar` 并 `docker load -i` 导入，把 compose 里的 `image` 改成新版本标签后执行：
  ```bash
  docker compose up -d
  ```
- **RouterOS 升级**：停止并删除旧容器（保留数据目录 `/sata1/atom-data`），用新版 `.tar` 重新 `/container add` 并挂载同一数据目录后启动。
- 新版本容器启动时会自动备份并迁移配置数据；若迁移失败会自动恢复原数据并退出。不支持直接用旧版本镜像回退覆盖新版本数据。
- **重新配置网络**：
  - Docker：`docker exec -it atom atom-installer reconfigure`
  - RouterOS：通过 `/container shell atom` 进入容器后执行 `atom-installer reconfigure`

---

## 限制与要求

- 宿主机内核需支持 `nft_tproxy` 与 `nft_socket` 模块（Debian / Ubuntu 默认内核和 RouterOS 7 均已包含；部分精简 NAS 内核可能缺失，启动向导的环境检测会提示）。
- Docker `macvlan` 模式下，宿主机本机默认无法直接访问容器 IP，属 Linux macvlan 正常特性。
- 只需 `NET_ADMIN` 权限，不需要 `privileged`。
