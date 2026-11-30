# 账号 ID（custom_id）· 服务端与客户端接口

日期：2026-11-27
范围：`application/server`、`application/app`、`loom-agent`、`loom-bridge`

## 一、身份模型

| 字段 | 用途 | 约束 |
| --- | --- | --- |
| `uid` | 数据库主键、消息/好友/群关系 | 永不变；不对外当账号名 |
| `custom_id` | 找人、分享、@ 提及、Agent 寻址 | 3–24 位 `[a-z0-9_-]`，唯一，小写规范 |
| `display_name` | 气泡、会话、成员列表的主要显示名 | 1–24 个字符，可重复 |
| `alias` | 旧 4 位短码 | 兼容期保留；可继续解析与搜索 |
| 访问密钥 | 登录认证 | 仍是唯一凭证，`custom_id` 不能换 token |

## 二、数据库迁移

`server/schema.go` 的 `migrate()` 在启动时增量执行，全部可重复：

```sql
ALTER TABLE users ADD COLUMN custom_id TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN custom_id_changed_at INTEGER NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX idx_users_custom_id ON users(custom_id) WHERE custom_id <> '';

CREATE TABLE user_id_history (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  custom_id TEXT NOT NULL,
  uid INTEGER NOT NULL,
  retired_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
```

- 旧账号 `custom_id` 为空，登录后自行领取；`uid`、消息、好友、群、设备、附件不动。
- 改名时旧 ID 写入 `user_id_history`，保留 90 天：期间不能被别人注册。
  切换前继续解析到原 `uid`；执行旧 alias 停用后，history 也不再参与公开解析。
- 首次领取无冷却；之后 30 天最多改一次。
- 新生成的 4 位 `alias` 会避开已领取的 `custom_id` 和保留期内的旧 ID。

## 三、HTTP

### 登录

`POST /api/auth/login` 的响应新增：

```json
{ "custom_id": "alice" }
```

空串表示该账号还没领取 ID。登录校验仍然只看密钥；`custom_id` 不能登录。

### 领取 / 修改

```http
PATCH /api/me
{ "custom_id": "Alice" }
```

- 保存为小写 `alice`；返回完整的 `User`。
- 错误码：`1009` 格式 / `1010` 保留词 / `1011` 被占用 / `1012` 冷却中。
- `GET /api/me` 额外返回 `custom_id_next_change_at`（毫秒，0 = 无冷却）。

### 可用性检查

```http
GET /api/ids/check?value=alice
→ { "ok": true, "custom_id": "alice", "available": true }
```

被占用返回 409 / `1011`，格式错误 400 / `1009`，不暴露占用者信息。

### 查找

- `GET /api/users/by-id/{id}`：新入口。
- `GET /api/users/by-alias/{alias}`：兼容入口，现在也接受 `custom_id`。
- `POST /api/peers/resolve {"alias": "alice"}`：字段名保留，值可以是 `custom_id` 或旧 `alias`；响应新增 `custom_id`。
- 好友申请、拉黑、群邀请的 `alias` 字段同样走新解析（`custom_id` → 90 天内旧 ID → 旧 `alias`）。

### 响应里的身份字段

| 位置 | 新增字段 |
| --- | --- |
| 用户对象 / `/api/me` / `/api/bootstrap` | `custom_id` |
| 消息 | `from_custom_id` |
| 会话列表 | `peer_custom_id` |
| 好友列表、黑名单 | `custom_id` |
| 群成员 | `custom_id` |
| 动态 / 评论 | `author_custom_id` / `custom_id` |
| 好友申请 | `from_custom_id` / `to_custom_id` |

老客户端忽略未知字段即可。

## 四、客户端

- 登录后 `Me.customId` 为空时，主页提示一次领取；设置页「账号 ID」负责领取/修改，显示冷却天数。
- 资料页、好友申请、群成员和会话标题优先显示 `@custom_id`，未领取时退回旧短码。
- 加好友 / 发起对话的输入框接受账号 ID，也接受旧短码。
- 展示名仍是列表和气泡的主标题；账号 ID 只作次级标识。

## 五、Agent / Bridge

- 登录时保存 `custom_id` 与 `display_name`；`loom_status`、`/api/loom-agent/state` 返回 `myCustomId` / `myDisplayName`。
- `allow` 白名单同时接受旧 `alias` 与 `custom_id`。
- 找人、绑定、发消息的 `to` / `alias` 字段由服务端解析，两种 ID 都认。
- 不把 `custom_id` 当密钥，也不改 `LOOM_ACCESS_KEY` 的存储方式。

## 六、旧 alias 停用（一次性切换）

切换状态存在 `server_settings.legacy_alias_disabled`，由 CLI 原子写入，服务端重启后生效。
切换状态以数据库为准。服务启动时若显式设置的 `LOOM_DISABLE_LEGACY_ALIAS` 与数据库状态冲突会拒绝启动；切换/回滚命令也会拒绝与目标状态冲突的环境值。切换前应 unset 该变量或设为 `1`；回滚前应 unset 或设为 `0`。

```bash
# 预检：账号总数、未领取数、冲突数、uid → custom_id 映射；不写状态
./loom-server -db data/loom.db -alias-cutover-dry-run

# 正式切换：必须有可验证的备份，未领取/冲突时拒绝
./loom-server -db data/loom.db -alias-cutover -alias-cutover-backup /path/to/backup.db

# 回滚开关
./loom-server -db data/loom.db -alias-rollback
```

停用后的服务端行为：

- `ResolveIdentifier` 只查 `custom_id`；旧 `alias` 和 `user_id_history` 一律返回
  `ErrLegacyAliasDisabled`，公开接口回 410 / `4009`。
- `/api/users/by-alias/*` 直接返回升级提示，不再解析任何值。
- `/api/peers/resolve`、好友申请、拉黑、群邀请只接受账号 ID。
- 登录仍然只认访问密钥，不受切换影响。
- 数据库里的 `alias`、`user_id_history`、账号、关系、消息全部保留，供回滚与审计。

客户端与 Agent：

- 新版客户端只显示 `@custom_id`；未领取时显示「请先设置账号 ID」。
- `loom-agent` 的 `allowLegacyAlias` 设为 `false` 后，白名单只按 `from_custom_id` 匹配。

## 七、兼容与回滚

- 服务端在旧客户端升级完成前保留 `alias` 查询和字段；切换后旧客户端仍能登录，
  但用 alias 找人/加好友会收到升级提示。
- 回滚代码不需要回滚数据库：新增列、索引和历史表对旧代码无影响；
  旧代码只是不读 `custom_id`，账号仍按 `alias` 正常工作。
- 回滚切换开关后，旧 alias 与旧 ID history 恢复解析，新 `custom_id` 保留。
