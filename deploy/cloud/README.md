# Loom 单机上云与升级

## 一键部署、停用和卸载

在运行 systemd 的 Linux 主机上，从 [GitHub Releases](https://github.com/Sukabing/loom-server/releases) 下载与主机架构匹配的 `loom-server-linux-amd64-systemd.tar.gz` 或 `loom-server-linux-arm64-systemd.tar.gz`。完整解压，进入解压目录后运行对应命令。安装和启动需要 `curl`，首次安装还需要 `openssl`。

| 操作 | 命令 |
| --- | --- |
| 安装或升级 | `sudo bash deploy.sh` |
| 查看服务状态 | `sudo bash deploy.sh status` |
| 停止并关闭开机启动 | `sudo bash deploy.sh stop` |
| 重新启动并恢复开机启动 | `sudo bash deploy.sh start` |
| 卸载程序和 systemd 服务 | `sudo bash deploy.sh uninstall` |

安装会创建专用运行账号，配置并启动服务，检查 `http://127.0.0.1:18080/health`。首次安装生成独立的服务端密钥，升级复用现有配置。停用和卸载保留 `/etc/loom` 和 `/var/lib/loom`，包括账号、消息、附件和快照。保留解压目录里的 `deploy.sh`，便于后续管理。

已有备份后再升级。标准布局可用脚本升级，自定义 systemd unit、反向代理、域名和迁移请按下文处理。启动检查失败时，脚本会停用服务并保留数据和上一份程序，回退仍须使用配套的数据快照。

已有 Docker Compose 环境也可以使用本仓库的现有配置。按 `deploy/cloud/server.env.example` 配置服务端密钥，并提供实际的 `LOOM_DOMAIN`。

```sh
docker compose --env-file /path/to/loom.env -f deploy/docker-compose.yml up -d --build
docker compose --env-file /path/to/loom.env -f deploy/docker-compose.yml stop
docker compose --env-file /path/to/loom.env -f deploy/docker-compose.yml down
```

`down` 移除容器，保留 `deploy/data/` 中的绑定目录。

## 手工部署与迁移

按 [README](../../README.md) 构建服务端，使用 [systemd unit](../loom.service) 和本目录模板。首选 Linux amd64、4 vCPU、4 GB RAM、SSD，云主机若已有其他服务，切流前保留约 500 MB 可用内存并复测。Loom 使用单机 SQLite 和本地附件目录。DSH 与模型可以在另一台机器，通过 HTTPS 连到 Loom。

## 准备

- 配置公网域名的 A 记录。有可用 IPv6 再配置 AAAA。安全组允许 TCP 80/443，SSH 仅向维护网络开放；18080 只在回环监听。
- 新建用户和独立目录。数据盘使用本地块存储。默认附件配额为 10 GB，另需容纳数据库、WAL、上传临时文件和两份周快照。按实际用量预留空间并监控磁盘。用 `-attachment-limit-bytes` 可在 systemd 的 ExecStart 中调整配额。

以下命令在云主机运行。需要把已构建的服务端和部署模板先传到主机，命令从仓库根目录或已解包的源码目录执行。

```sh
getent passwd loom >/dev/null || sudo useradd --system --user-group \
  --home-dir /var/lib/loom --shell /usr/sbin/nologin loom
sudo install -d -m 0755 /opt/loom
sudo install -d -m 0700 /etc/loom
sudo install -d -o loom -g loom -m 0700 /var/lib/loom
sudo install -m 0755 loom-server /opt/loom/loom-server
sudo install -m 0644 deploy/loom.service /etc/systemd/system/loom.service
```

### 全新安装

检查 `/etc/loom/server.env` 尚未存在后执行一次。两个值分别独立生成。文件由 root 专用，避免在终端、日志或 Git 中输出。

```sh
sudo sh -eu -c '
  test ! -e /etc/loom/server.env
  umask 077
  secret=$(openssl rand -hex 32)
  pepper=$(openssl rand -hex 32)
  printf "LOOM_SECRET=%s\nLOOM_KEY_PEPPER=%s\n" "$secret" "$pepper" > /etc/loom/server.env
'
```

### 从旧服务器迁移

1. 查清现网二进制、systemd unit、启动参数、真实 DB 路径及附件目录。保留原来生效的 `LOOM_SECRET` 与 `LOOM_KEY_PEPPER`。沿用旧 pepper 才能继续验证既有访问密钥。如果旧实例依赖开发默认值，确认原来的实际值后再迁移。管理令牌可在新环境单独重置。
2. 排练时使用服务生成的已完成快照。快照目录同时包含 `loom.db` 和 `files/`。正式切流时停掉旧服务并确认没有写入者，再把数据库、仍存在的 `-wal` 文件及附件一起制作最终备份。保留原服务的完整静止快照及密钥，避免只复制在线数据库主文件。
3. 用加密传输将最终备份送到新机。将数据库放在 `/var/lib/loom/loom.db`，其 WAL 文件如果存在则放在同目录，附件放在 `/var/lib/loom/files/`。在启动前将这些数据交给 `loom:loom`，目录限制为 0700。将生产变量写入权限为 0600 的 `/etc/loom/server.env`。可在服务未启动时用 `sudo -u loom sqlite3 /var/lib/loom/loom.db 'PRAGMA quick_check;'` 检查恢复库，预期返回 `ok`。

## 启动、代理和验收

```sh
sudo systemd-analyze verify /etc/systemd/system/loom.service
sudo systemctl daemon-reload
sudo systemctl enable --now loom
curl -fsS http://127.0.0.1:18080/health
```

使用发行版安装的 Caddy。把 [Caddyfile](Caddyfile) 的示例域名换成实际域名，合入现有 Caddy 配置，验证后加载。Caddy 为公网域名终止 TLS 并转发 WebSocket。公网 `/admin` 及子路径返回 404。 [Caddy 反向代理文档](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy)

```sh
sudo caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile
sudo systemctl enable --now caddy
sudo systemctl reload caddy
curl -fsS https://loom.example.com/health
curl -sS -o /dev/null -w '%{http_code}\n' https://loom.example.com/admin
```

管理优先使用 `loom-server-tui`。可 SSH 登录服务器，用有权读取 `/var/lib/loom/admin-token` 的运维账号运行控制台。也可建立下面的 SSH 转发，在本机运行 TUI，并指定本地密钥存储中的令牌文件。浏览器入口默认关闭。

```sh
ssh -N -L 18080:127.0.0.1:18080 operator@loom.example.com
# 另一个本机终端
loom-server-tui --url http://127.0.0.1:18080 --token-file /path/to/admin-token
```

切换 DNS 或客户端地址前，用两个测试账号验证登录、已登录客户端的能力探测、实时消息双向收发、历史每次加载 10 条、上传下载、输入状态和在线状态。将 DSH 的 Loom 服务端地址切换为 `https://实际域名`，用专用 Agent 账号验证文字和附件合并回复，确认离线状态会拦截主动搭话。后台推送若启用，在真实 Android 设备上单独验收。

```sh
sudo systemctl show loom -p MemoryCurrent -p MemoryPeak -p NRestarts
sudo journalctl -u loom --since today
df -h /var/lib/loom
free -m
```

[低内存基准和上传限制](../arch-low-memory.md) 可在预生产复跑。现有 unit 使用 `GOMEMLIMIT=128MiB`、`GOMAXPROCS=2`、`MemoryHigh=200M`、`MemoryMax=300M`。验收时同时观察反代、服务端、上传临时目录和 WAL。使用目标机上的数据盘做基准，读写和附件并发时均需满足测试的消息 p95 小于 100 ms，且服务进程无重启或 OOM。达到这些条件再安排生产切流。

## 备份、恢复和回退

服务器的周快照默认位于 `/var/lib/loom/backups`，保留两个完整快照。异地备份只同步已完成的时间戳目录，使用独立的加密存储，并另外保管生产密钥。安排定期恢复演练，至少验证 SQLite 完整性、登录、历史和抽样附件下载。备份任务有磁盘和 I/O 开销。

切流失败时，先停止新机写入。新机尚无新数据时，可把 DNS 或客户端地址切回仍保留完整数据的旧机并恢复旧服务。新机已接收消息时，先保留新机的一致性备份，再决定迁回新数据还是恢复切流前快照。旧二进制使用其配套的数据库和附件快照，避免直接对新版数据库降级启动。
