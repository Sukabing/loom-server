# Loom Server

Loom 的 Go 服务端，使用 SQLite 存储消息与账号数据，并在磁盘上存储附件。

在 Linux 云主机上，从 [GitHub Releases](https://github.com/Sukabing/loom-server/releases) 下载带部署脚本的 `loom-server-linux-*-systemd.tar.gz`。完整解压后进入解压目录，运行 `sudo bash deploy.sh`。同一脚本也支持 `stop`、`start` 和 `uninstall`，停用或卸载会保留数据与配置。[一键部署说明](deploy/cloud/README.md)

## 从源码运行

```sh
cd server
go test ./...
go build -trimpath -o ../loom-server .
cd ..
umask 077
./loom-server -addr 127.0.0.1:18080 -db server/data/loom.db
```

默认使用终端控制台。安装 Node.js 22.13 或更高版本，在另一终端从仓库根目录运行 `./bin/loom-server-tui`。如需浏览器管理台，启动服务端时加 `-admin-web-ui`。

部署、备份和恢复见 [单机部署指南](deploy/cloud/README.md)。账号 API 见 [接口说明](docs/account-id-api.md)。

- [首次启动、创建账号与联调](docs/quickstart.md)
- [AI 协作入口](AGENTS.md)
