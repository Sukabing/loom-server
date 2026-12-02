# Loom Server 快速入门

## 本机启动

安装 Go 1.26 或兼容版本。从仓库根目录运行：

```sh
(cd server && go build -trimpath -o ../loom-server .)
umask 077
mkdir -p server/data
./loom-server -addr 127.0.0.1:18080 -db server/data/loom.db
```

保留服务进程，在另一个终端运行：

```sh
curl -fsS http://127.0.0.1:18080/health
```

在另一终端用 Node.js 22.13 或更高版本运行控制台：

```sh
./bin/loom-server-tui --token-file server/data/admin-token
```

首次启动默认把管理令牌写到数据库同目录的 `admin-token`。如果服务端通过 `LOOM_ADMIN_TOKEN` 配置令牌，TUI 也可以从该环境变量读取。可将控制台安装到 PATH 后直接运行 `loom-server-tui`。通过 `Tab` 切页、↑↓ 选择、Enter 打开操作菜单。浏览器 `/admin` 默认关闭，显式传入 `-admin-web-ui` 才会开放。

## 创建测试账号并联调

1. 在管理台的「用户」页，为两个测试用户分别生成访问密钥。按 Enter 选择「生成访问密钥」，分别填入 `Alice` 和 `Bob`。明文密钥只显示一次，分别交给对应的测试人员。
2. 在两份客户端中填同一个服务端地址，用不同密钥登录。在客户端的「设置 → 账号 ID」领取各自的账号 ID。用账号 ID 添加好友，接受申请后双方各发一条消息并复查历史。[客户端安装与使用](https://github.com/Sukabing/loom-client/blob/main/docs/user-guide.md)
3. 如需验证 DSH，另外签发插件专用密钥，按插件指南验证原测试会话收到回复。[Agent 安装与联调](https://github.com/Sukabing/loom-agent/blob/main/docs/install-agent.md)

## 上云与日常维护

跨机器接入按 [单机部署指南](../deploy/cloud/README.md) 配置 HTTPS、独立的生产密钥、服务账号和数据目录。管理台通过 SSH 本地转发访问。升级前保留数据库、附件和当前生效的密钥，按部署指南验证备份与恢复。日常运维可先检查 `/health`、服务进程和磁盘容量，再用测试账号验证消息和附件。

本页的密钥登录步骤以新测试实例为准。已切换到账号 ID 登录模式的实例按照自身认证配置开户和登录，管理 API 见 [账号接口](account-id-api.md)。
