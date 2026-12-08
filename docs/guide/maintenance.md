# 升级和维护

## 在面板里升级

「设置 → 系统」的「系统更新」一栏支持**在线升级**与**离线包升级**，可一次性升级整套 atom（atomdns、两种内核、安装器和面板）：

- **在线升级**：更新清单和升级包优先经本机的代理下载，失败时依次改用 GitHub 直连和内置的加速地址；
- **离线包升级**：从 GitHub Release 或 Telegram「Atom发布频道」下载对应平台的 `.tar.gz` 后，点击「离线包升级」直接上传，无需登录 SSH；
- 在线升级清单和离线安装包均带有官方 Ed25519 签名，且离线包仅允许升级到比当前更新的版本，防止平台选错或包被篡改；
- 升级前先用新版本检查现有配置和数据，检查不通过就不升级；
- 新版本服务自检失败时，自动恢复升级前的备份。

有新版本时，面板左下角版本号上方会出现「有可用更新」，点开可以看到新版本号和发布说明链接，点「确认更新」即开始在线升级，和在「设置 → 系统」里点升级一样（容器版不显示这个提示）。

升级过程中服务可能短暂中断。升级完成后重新打开面板，可以看到这次任务的结果。

较早版本（尚未带「离线包升级」按钮）可先用下方命令行升级一次，之后即可直接在面板上传离线包。

## 用安装命令升级、降级

再运行一次在线安装命令，或解压从 Release / Telegram 频道下载的离线包运行包内 `install.sh`，脚本发现已经安装过，就会走升级流程：

```bash
# 在线升级
curl -fsSL https://github.com/jasonxtt/atom/releases/latest/download/install.sh | sudo bash

# 离线升级（只需 1 个 .tar.gz）
tar -xzf atom-<版本>-linux-<后缀>.tar.gz && sudo bash atom-<版本>/install.sh
```

版本相同时什么也不做；要装更旧的版本，或者重装同一版本来修复，加 `--force`：

```bash
curl -fsSL https://github.com/jasonxtt/atom/releases/latest/download/install.sh | sudo bash -s -- --force
# 离线包同理：
sudo bash atom-<版本>/install.sh --force
```

升级会覆盖程序和自带的配置模板，保留规则、节点、节点组、订阅、DNS 上游、面板设置和缓存。每次升级前都会备份到 `/opt/atom/backup/`，保留最近 3 份。

### 降级到不支持 Mixed 入站规则的旧版本

若当前配置了 **Mixed 入站直出规则**（`match.mixed_inbound`），降级到更早版本之前，请先在「设置 → 系统」导出一份配置备份，然后在「规则」页将所有 Mixed 入站规则**删除**并保存（仅停用仍会在 `webinfo/atom_rules.json` 中保留 `mixed_inbound` 字段，旧版 AtomDNS 会因未知字段拒绝加载，旧版 sing-box 也会拒绝 `route.atom_fakeip_inbounds`）。

### 降级到 v0.4.1 的兼容性说明

若在规则的客户端 IP 或目标 IP 条件中使用了 `起始IP-结束IP` 范围写法，降级到 v0.4.1 之前请先将其改为单个 IP 或 CIDR 并保存（未使用的规则不受影响；「污染域名识别」开关在旧版本中会被忽略）。清理后可用固定版本的脚本降级到 v0.4.1：

```bash
curl -fsSL https://github.com/jasonxtt/atom/releases/download/v0.4.1/install.sh | sudo bash -s -- --force
```

### 降级到 v0.4.0 及更早版本的兼容性说明

若当前配置了**纯客户端代理规则**（只有客户端条件且动作为代理），降级到 v0.4.0 或更早版本之前，请先在「规则」页将所有纯客户端代理规则**删除或改为直连/屏蔽**并保存（建议先在「设置 → 系统」导出一份配置备份）：

- v0.4.0 及更早版本的 atomdns 会将带 `client` 条件的代理规则视作非法（400）并拒绝加载；
- 旧版 sing-box 严格校验 JSON，会因不认识 `route.atom_fakeip_clients` 字段而无法启动。

如果没有配置纯客户端代理规则，生成的代理配置中不会写入该字段，不受影响。清理后可用固定版本的脚本降级到 v0.4.0：

```bash
curl -fsSL https://github.com/jasonxtt/atom/releases/download/v0.4.0/install.sh | sudo bash -s -- --force
```

### 从 v0.4.0 降级到 v0.3.2 的兼容性说明

v0.3.2 读取 `webinfo/atom_proxy.json` 时会拒绝未知字段（`deny_unknown_fields`）。v0.4.0 的两个新字段（`settings.auto_disconnect` 与 `nodes[].dialer_proxy`）在保持默认关闭且未配置链式代理时**不会写入文件**，此时可直接运行下面的 v0.3.2 降级命令（需指向固定版本 `v0.3.2` 的脚本，不能用 `latest`）：

```bash
curl -fsSL https://github.com/jasonxtt/atom/releases/download/v0.3.2/install.sh | sudo bash -s -- --force
```

如果没有清理这两个字段就直接降级，v0.3.2 的安装器在替换文件前运行 `atomdns check` 检查时会报错并停下来，不会装坏当前服务。

如果你在 v0.4.0 上**开启过「切换节点时自动断开连接」**或**给任意节点设置过「前置代理」**，降级到 v0.3.2 之前请先按下面任一方式清理新字段（建议先在「设置 → 系统」导出一份配置备份）：

1. **在面板中清理（推荐）**：
   - 进入「设置 → 代理」，关闭「切换节点时自动断开连接」并保存；
   - 进入「节点」，编辑所有配置了「前置代理」的节点，将前置代理改为「无（直连）」并保存；
   - 然后执行上面的 v0.3.2 `--force` 降级命令。
2. **命令行离线清理**（适合面板已不可用或需直接离线修改文件的情况）：
   先备份原文件（数据目录为 `/opt/atom/data`，`python3` 与 `jq` 两种方式均依赖这份备份）：
   ```bash
   cp -a /opt/atom/data/webinfo/atom_proxy.json /opt/atom/data/webinfo/atom_proxy.json.v040.bak
   ```
   然后按系统环境任选一种方式移除这两个字段：
   - **Debian / Ubuntu / Armbian（使用 `python3`）**：
     ```bash
     python3 -c '
     import json, pathlib
     p = pathlib.Path("/opt/atom/data/webinfo/atom_proxy.json")
     d = json.loads(p.read_text())
     d.get("settings", {}).pop("auto_disconnect", None)
     for n in d.get("nodes", []):
         n.pop("dialer_proxy", None)
     p.write_text(json.dumps(d, ensure_ascii=False, indent=2) + "\n")
     '
     chmod 600 /opt/atom/data/webinfo/atom_proxy.json
     ```
   - **Alpine（默认不带 `python3`，优先用面板清理；离线清理可先 `apk add jq` 后执行）**：
     ```bash
     jq 'del(.settings.auto_disconnect) | .nodes |= map(del(.dialer_proxy))' \
       /opt/atom/data/webinfo/atom_proxy.json.v040.bak > /opt/atom/data/webinfo/atom_proxy.json
     chmod 600 /opt/atom/data/webinfo/atom_proxy.json
     ```
   清理完成后再执行上面的 v0.3.2 `--force` 降级命令（若已手动替换了二进制，也可直接重启 `atom-dns`：systemd 用 `systemctl restart atom-dns`；Alpine 用 `rc-service atom-dns restart`）。

## 配置导出与导入

「设置 → 系统」的「配置管理」卡片提供 **导出配置** 与 **导入配置…**（与「重置所有设置…」同排）：

- 导出为单个 JSON 文件，包含代理节点、节点组、订阅、分流规则、自建规则集（本地规则集含完整条目；远程/目录规则集仅存定义）、内置规则集来源、DNS 设置、重写规则、定期刷新计划与查询日志容量；
- 不包含机器网络拓扑（`etc/install.json`）、面板登录密码（`webinfo/atom_auth.json`）与运行态缓存/已学域名名单；
- 导入前会展示内容摘要，以及内核切换和 FakeIP 网段变更提醒；若备份与本机的 FakeIP 网段不同，导入后主路由的静态路由（或通过 DHCP option 121 下发给客户端的路由）要同步调整为新网段；来源未变的远程/目录规则集直接复用本地缓存，新增或改址的规则集在后台自动下载。

## 修改网络

「设置 → 网络」可以修改拓扑、网卡、网关、客户端网段、回包方式和面板端口。为了防止改完连不上面板：

1. 应用前，页面会显示新旧两个地址；
2. 应用后会先自检，然后在新地址打开「设置 → 网络」，点「确认并保留」；
3. 3 分钟内没有确认，自动恢复原来的网络配置。

## 面板登录

面板的用户名和密码在「设置 → 面板」的「面板登录」里修改。没有设置密码时，局域网里的任何人都能打开面板。

## 卸载

```bash
/opt/atom/bin/atom-installer uninstall          # 保留数据（规则、节点、设置）
/opt/atom/bin/atom-installer uninstall --purge  # 连数据一起删除
```

卸载会按安装时的记录还原系统设置：nft 规则、策略路由、`ip_forward`、被停用的 53 端口服务和 resolv.conf。保留了数据的话，下次重装时向导会沿用原来的规则和设置，跳过 DNS 和代理两步。

## 文件位置

```text
/opt/atom/
  bin/      atomdns、sing-box、mihomo、atom-installer
  etc/      nft 规则、install.json（安装信息）、changes.json（改过的系统设置）
  data/     配置和数据：规则、节点、内核配置、面板
  backup/   升级和重新配置前的备份（保留最近 3 份）
  run/      维护服务的 socket 和任务记录
```

## 服务和日志

| 服务 | 作用 |
|---|---|
| `atom-dns` | DNS、规则和控制面，同时托管面板 |
| `atom-sing-box` / `atom-mihomo` | 代理内核，配置由 atom-dns 生成，只运行当前选中的那个 |
| `atom-maintenance` | 执行面板里的升级和网络修改任务。机器重启时检查有没有未完成的变更，必要时恢复备份 |

「设置 → 系统」的「组件」里可以看到这几个服务是否在运行，并逐个重启。升级、修改网络或重置进行中时不能重启。

systemd 上用 `journalctl -u atom-dns` 等命令查看日志；Alpine（OpenRC）的日志在 `/var/log/atom/`。

## 应急恢复

- 面板打不开、升级后服务异常：用带 `--force` 的安装命令重装当前版本或旧版本，数据会保留；
- 面板升级或网络修改中途机器重启：`atom-maintenance` 启动后会检查未提交的变更，自动恢复备份。恢复失败时，备份和任务记录都留在本机，修好原因后重启 `atom-maintenance` 会再试一次。
