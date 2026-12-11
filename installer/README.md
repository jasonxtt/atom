# atom 安装器

## 用户怎么装

支持 Debian 12+ / Ubuntu 22.04+（systemd）和 Alpine 3.19+（OpenRC），x86_64（支持 `amd64-v3` 自动识别并回退 `amd64`）或 aarch64，物理机、虚拟机或 LXC 容器（Docker / RouterOS 请改用容器镜像，见 [../docs/guide/container.md](../docs/guide/container.md)）。脚本按架构、CPU 特性和系统自动选包。

```bash
curl -fsSL <install.sh 的地址> | sudo bash
```

Alpine 上（脚本是 bash）：

```bash
apk add bash curl && curl -fsSL <install.sh 的地址> | bash
```

脚本下载精简包（不带代理内核；先 GitHub，慢或不通时依次换加速前缀）、校验 sha256、解到 `/opt/atom/` 下的临时目录，起安装向导并打印地址。向导里选了哪个代理内核，安装时就下载哪个（同样的下载来源，按签名升级清单校验）：

```text
atom 安装器已就绪，请在浏览器打开：
  http://10.0.0.77:9996/

  =======================================
    安装码  012345
    请在浏览器输入此码。仅本次启动有效。
  =======================================
```

在网页输入终端显示的 6 位安装码，再依次设置：环境（53 端口被占时有"停用"按钮）→ 网络（单网卡旁路由 / 双网卡网关、面板端口，默认 80，可选的面板用户名和密码，留空就不需要登录）→ DNS → sing-box（FakeIP 网段、mixed 端口、可选导入节点）→ 安装。装完自动跳到面板。安装器启动 30 分钟后停止接收新任务，进行中的安装可以继续完成。

## 安装后在面板维护

- 「设置 → 系统更新」可以检查正式版本、查看发布说明和升级整套 Atom。更新清单与升级包优先通过当前 mixed 端口走本机 SOCKS5，依次回退到 GitHub 直连和内置加速源。升级前先下载、校验并检查配置，服务自检通过后提交新版本。
- 「设置 → 网络」可以编辑拓扑、网卡、网关、客户端网段、回包方式和面板端口。应用前页面显示新旧地址。自检完成后，在新地址打开「设置 → 网络」，按「确认并保留」。3 分钟内未确认会恢复原配置。
- 「设置 → 系统 → 重置所有设置」把 Atom 恢复成新装：确认后面板跳到安装向导（自动带上安装码），浏览器打开向导后才开始重置。数据先复制到 `backup/reset-<时间>/`（不自动清理），然后像 `uninstall --purge` 一样还原系统设置、删除服务、nft 规则和数据，只留下安装用的程序，接着走完整的安装向导。3 分钟内没有浏览器打开向导就取消，什么都不改。重置后 30 分钟内没有装好，向导按原来的网络（拓扑、网卡、面板端口、面板登录）和默认配置自动安装，局域网的 DNS 能恢复。
- 「设置 → 系统」的「组件」显示维护服务、DNS 和代理内核是否在运行，可以逐个重启；有维护任务时不能重启。
- 以上功能沿用面板现有登录模式。升级和网络试用期间，服务可能短暂中断。重新打开面板可以查看任务结果。
- 较早版本用同一条安装命令升级一次以安装维护服务。应急降级可以运行 `curl -fsSL <install.sh 的地址> | sudo bash -s -- --force`。

```bash
/opt/atom/bin/atom-installer uninstall          # 卸载，数据（规则、节点、设置）保留在 /opt/atom/data
/opt/atom/bin/atom-installer uninstall --purge  # 连数据一起删
```

脚本支持 `--pkg <本地包或地址>`（等同环境变量 `ATOM_PKG`），其余环境变量：`ATOM_MIRRORS`（加速前缀，空格分隔，设成空串就只直连）、`ATOM_REPO`（owner/name）、`ATOM_SHA256`（包必须有的 sha256，`skip` 关闭校验）。`--pkg` 接受同版本的全量包或精简包。每个 `.tar.gz` 内部也自带 `install.sh`，解压后运行 `sudo bash atom-<版本>/install.sh` 即可安装或升级；离线环境用全量包（Telegram 频道发的就是全量包），精简包还要联网下载内核。

## 装到哪里

```text
/opt/atom/
  bin/      atomdns  atom-installer  sing-box、sing-box-ref1nd 或 mihomo（只有用过的内核；升级只更新正在用的，其余删除）
  etc/      atom.nft  atom-gateway.nft（网关形态）  install.json  changes.json
  lib/      policy-route.sh
  data/     配置根（atomdns -d）：config_custom.yaml  sub_config/  webinfo/  sing-box/  ui/main/ …
  share/    已装版本的自带配置、面板包和 manifest.json（面板重置时用它和 bin/ 重新安装）
  backup/   升级和重配前的备份（成功后按时间保留最近 3 份）；面板重置前的数据在 reset-<时间>/，不自动清理
  run/      维护服务的 Unix socket、锁和最近一次任务记录
```

OpenRC（Alpine）上还有 `lib/reload-sing-box.sh`。安装器为 `/var/log/atom/*.log` 安装轮转规则，Alpine 的定时任务检查到文件超过 5 MB 时轮转，最多保留 3 份压缩旧日志。停用 53 端口的服务后若改写了 resolv.conf，原内容在 `etc/resolv.conf.orig`。

`atom-maintenance` 在 DNS 重启期间继续执行任务。设备重启时，维护服务检查未提交的变更并恢复备份。服务日志使用 `journalctl -u atom-maintenance` 或 Alpine 的 `/var/log/atom/atom-maintenance.log`。如果恢复失败，备份和任务记录留在本机，修复原因后重启维护服务会重试。

systemd 服务定义位于 `/etc/systemd/system/`。使用"停用系统 DNS 占用"按钮时，安装器可能写入 `/etc/systemd/resolved.conf.d/atom.conf` 并修改 `/etc/resolv.conf`。OpenRC 服务定义位于 `/etc/init.d/`，日志在 `/var/log/atom/`，轮转规则在 `/etc/logrotate.d/atom-installer`，两者随卸载移除。双网卡网关还会加载 `ip atom_nat` 和 `inet atom_wan`，阻止 WAN 访问本机的面板、DNS 和代理端口。`changes.json` 记录安装器改过的系统设置。卸载前会先验证恢复记录，记录缺失或损坏时停止并保留现场。

## 升级时哪些文件被覆盖

升级和降级前，安装器会用候选版本检查即将使用的配置及已有数据，检查失败时当前服务继续运行。

升级会更新程序、单元、nft 规则、`config_custom.yaml`、`sub_config/` 中的程序配置、`rule/atom_catalog.json` 和 `ui/main/`。已有的 DNS 上游文件（`sub_config/forward_local.yaml`、`sub_config/forward_nocn.yaml`、`sub_config/forward_nocn_ecs.yaml`）会保留，缺失时才从安装包补齐。面板保存的上游和其他 `webinfo/` 数据、每日更新下载的规则和名单、缓存也会保留。新版本新增的数据文件会补上。升级后 atom-dns 起不来（或 sing-box 没有处于最新配置）就自动恢复备份。

## 开发

```bash
go vet ./... && go test ./...        # 纯函数的测试，Mac 上就能跑
scripts/build-package.sh --version 0.1.0 --atomdns-dir DIR   # 六个平台的全量包、精简包、内核文件，install.sh、SHA256SUMS
```

DIR 里是 atomdns 的发布产物 `atomdns-linux-<变体>.tar.gz` 和 `atom-webui.tar.gz`；包与变体对应：amd64←`amd64`、arm64←`arm64-gnu`、amd64-musl←`amd64-musl`、arm64-musl←`arm64`。`atom-installer` 和 mihomo 由脚本按架构编（静态，不带 cgo）。`install.sh.in` 是模板，`build-package.sh` 把版本和四个包的 sha256 写进去。包里的 `atom-installer` 是 Go 标准库写的单个静态文件，向导页面内嵌在里面（`web/index.html`）。

### sing-box 的 naive 出站

naive 依赖 cronet，要用 cgo 静态链接，需要在 Linux 构建机上用 cronet-go 下载的 Chromium 工具链编。直接交叉编译（不给 `--sing-box-bin`）得到的 sing-box 不含 naive，只适合开发。

```bash
# 在 Linux 构建机上；源码目录是父仓库固定的 sing-box 提交，go 需要 1.25 以上
installer/scripts/build-sing-box.sh --sing-box-dir /path/to/sing-box --out /path/to/sing-box-bin
# 打包时指定
scripts/build-package.sh --version 0.1.0 --atomdns-dir DIR --sing-box-bin /path/to/sing-box-bin
```

`out` 里有 `sing-box-{amd64,amd64-v3,arm64,amd64-musl,amd64-v3-musl,arm64-musl}` 和记录源码提交的 `sing-box-commit`；提交和 `--sing-box-dir` 不一致时打包会拒绝。glibc 版链接 Debian bullseye sysroot（glibc 2.31），musl 版用 OpenWrt sysroot 并带 `with_musl` 标签。`manifest.json` 的 `sing-box.naive` 表示这个 sing-box 是否带 naive。首次运行要下载 Chromium 工具链和 sysroot（每个目标约几个 GB），之后复用 `--work` 目录。


## 发布支持在线升级的版本

用固定的 Ed25519 发布密钥给连续版本签名。首次可以在发布环境中生成 PKCS#8 PEM 密钥。

```bash
openssl genpkey -algorithm Ed25519 -out /secure/path/atom-release.pem
installer/scripts/build-package.sh --version 0.2.0 --atomdns-dir DIR \
  --signing-key /secure/path/atom-release.pem
```

也可在发布环境设置 `ATOM_RELEASE_SIGNING_KEY_FILE`。私钥保存在发布环境，打包命令会把对应公钥嵌入安装器，为每个 `.tar.gz` 内部写入 `package-signature.json`（用于面板离线包上传验签），并生成 `atom-update-manifest.json`（用于面板在线升级验签）。将 `dist/` 里的全部文件附在 `jasonxtt/atom` 的正式 `vX.Y.Z` Release 上：每个平台的全量包 `atom-<版本>-linux-<平台>.tar.gz`（带全部内核，老版本在线升级、离线安装和 Telegram 用它）、精简包 `atom-<版本>-linux-<平台>-lite.tar.gz`（`install.sh` 和新版本在线升级用它）、内核文件 `atom-<版本>-kernel-<内核>-linux-<平台>.gz`，以及清单、`install.sh` 与 `SHA256SUMS`。清单登记全部文件的大小和 sha256，内核文件靠它校验。面板通过上个已安装版本中的公钥验证签名，因此下一版须使用同一密钥签名。

### 同步发布到 Telegram 频道

由于官方 Bot HTTP API 单文件上传限制为 50 MB，而 Linux 安装包约 58–65 MB、容器包约 255 MB，仓库提供了基于 MTProto（Telethon + Bot Token，支持最大 2 GB）的自动发布工作流 `.github/workflows/publish-telegram.yml` 和脚本 `installer/scripts/publish-telegram.py`（同步发布 6 个 Linux 主机全量包 + 2 个 RouterOS 容器离线包）：

- **自动联动发布**：在 GitHub 仓库 Secrets 配置 `TG_API_ID`、`TG_API_HASH`（来自 my.telegram.org）、`TG_BOT_TOKEN`（`@BotFather`，需将 Bot 设为频道管理员并授予发消息权限）与 `TG_CHANNEL`（频道 `@用户名` 或 `-100...` ID）。正式 Release 发布后运行 `.github/workflows/docker.yml`（默认 `publish_telegram=true`），会在上传容器 `.tar` 到 Release 后自动联动推送 6 个安装包到频道；也可在 Actions 中单独手动触发 `publish-telegram.yml`（支持 `dry_run` 演练）。
- **本地手动发布**：
  ```bash
  pip install telethon cryptg
  TG_API_ID=... TG_API_HASH=... TG_BOT_TOKEN=... TG_CHANNEL=@your_channel \
    python3 installer/scripts/publish-telegram.py --dist /path/to/dist --version 0.4.5
  ```

开发包可省略签名参数，保留 Shell 安装和面板网络设置功能。
