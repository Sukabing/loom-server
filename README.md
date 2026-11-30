# Loom Server

Loom 的 Go 服务端，使用 SQLite 存储消息与账号数据，并在磁盘上存储附件。

```sh
cd server
go test ./...
go build -trimpath -o ../loom-server .
cd ..
umask 077
./loom-server -addr 127.0.0.1:18080 -db server/data/loom.db
```

部署、备份和恢复见 [单机部署指南](deploy/cloud/README.md)。账号 API 见 [接口说明](docs/account-id-api.md)。

- [首次启动、创建账号与联调](docs/quickstart.md)
- [AI 协作入口](AGENTS.md)
