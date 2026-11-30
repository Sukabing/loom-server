# Arch Linux 低内存部署

此配置以宿主约有 500 MB 可用内存为起点。Loom 运行 Go 服务与 SQLite。DSH、模型和 Go 编译留在其他机器。

## 安装与切换

1. 在构建机用 `CGO_ENABLED=0 go build -buildvcs=false -trimpath -o loom-server .` 构建本目录配套的新版服务端。若目标架构不同，设置匹配的 `GOOS=linux` 和 `GOARCH`。将二进制安装到 `/opt/loom/loom-server`。
2. 在 Arch 上创建专用系统账号和组 `loom`。复制 [loom.service](loom.service) 到 `/etc/systemd/system/loom.service`。先在新机准备好 SQLite 快照与同一批附件，在旧服务停写后做最终同步。将快照放在 `/var/lib/loom/loom.db`，附件放在 `/var/lib/loom/files/`，目录及数据交给 `loom:loom`。保留原机数据和凭据供回退。
3. 新版生产环境从 `/etc/loom/server.env` 读取 `LOOM_SECRET`、`LOOM_KEY_PEPPER` 及所需推送设置。文件由 root 持有，权限设为 `0600`。迁移旧库时沿用旧签名值与旧版实际使用的 pepper。FCM 配置引用的文件应放在服务可读的受限位置。旧版二进制需要对应旧变量名。
4. 该 unit 监听 `127.0.0.1:18080`。从本机 HTTPS 反代转发 HTTP API 与 `/ws`，在代理入口限制 `/admin` 及其子路径只对维护网络可达。日志保留状态与延迟，省略凭据、Authorization 头和含会话凭据的查询参数。若沿用以前写过管理令牌的日志，按原环境权限处置旧日志并轮换该令牌。
5. 确认 `/var/lib/loom` 位于磁盘文件系统，给附件与临时文件预留空间。multipart 溢出文件写入 `/var/lib/loom/upload-tmp`，每路大文件的峰值磁盘空间可能接近两份文件大小。正常请求结束时自动清理暂存。若进程异常终止，停机期间清理确认无进程使用的残留。
6. 执行 `sudo systemctl daemon-reload`、`sudo systemctl start loom`，用 `curl -fsS http://127.0.0.1:18080/health` 验证，并在切流成功后执行 `sudo systemctl enable loom`。实际运行的二进制应包含本次两路上传限制。

上传最多同时处理两路，超过时返回 HTTP 503 和 `Retry-After`，客户端可稍后重试。单文件上限仍为 64 MiB。整个 multipart 请求额外允许 256 KiB，其中单个大文件超过 256 KiB 会转入磁盘暂存。服务端保留 30 秒请求读取时限。若客户端链路较慢，先用 16 MiB 附件验证，并在已有反代上配置合适的上传请求上限。共享带宽与磁盘缓存仍会影响消息延迟。

## 复跑基准

在测试机的 Loom `server/` 目录执行，使用磁盘上的临时目录：

```sh
run_dir=$(mktemp -d /var/tmp/loom-load.XXXXXX)
TMPDIR="$run_dir" LOOM_LOAD_TEST=1 GOMEMLIMIT=128MiB GOMAXPROCS=2 \
  go test -v -count=1 -run '^(TestUploadLimitsWithoutNetwork|TestLowMemoryChatLoad)$' .
```

基准使用临时 SQLite 及测试账号。先发 150 条消息，再发 300 条消息并行跑两路上传。发送间隔为 100 ms（每秒 10 条）。每路持续上传 8 个 16 MiB 对象，每路限速 4 MiB/s。测试检查每条消息的 ACK 和接收者推送，并报告处理延迟和测试进程峰值 RSS。图片与普通文件在这个基准中都使用合成字节，重点是传输与落盘。

目标 Arch 上另用真实客户端确认两路上传、图片预览、文件下载和断线重连。用 `systemctl show loom -p MemoryCurrent -p MemoryPeak -p NRestarts` 查看服务 cgroup 内存（包含计入该组的文件缓存），同时用 `free -m` 检查宿主余量。若连续出现内存节流或 OOM，先降低上传并发或体积，并重新测量。

### 本次模拟结果

宿主为 Linux amd64，测试数据与暂存写入本地 Btrfs。Go 运行时软目标为 128 MiB，`GOMAXPROCS=2`。校验 ACK 和接收者推送均成功。

| 阶段 | 消息数 | p50 | p95 | p99 | 最大 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 仅消息 | 150 | 0.52 ms | 0.88 ms | 2.06 ms | 64.20 ms |
| 消息加两路上传 | 300 | 0.50 ms | 0.89 ms | 19.98 ms | 160.05 ms |

450 条消息均收到 ACK 和推送。16 次上传共写入 256 MiB，测试进程峰值 RSS 约 24.9 MiB。并行上传阶段最大延迟超过 100 ms 的送测间隔，目标机验收时须复测这一尾延迟。延迟从消息帧进入处理器量到 ACK 和推送入队。此模拟使用真实 SQLite、消息处理器和 HTTP 路由，但不经过 TCP/TLS，也未施加 500 MB 的宿主或 cgroup 限额。目标机验收需要观察反代、网络、真实磁盘缓存和服务 cgroup 的峰值。
