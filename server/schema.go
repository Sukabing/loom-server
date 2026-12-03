package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// ─── M1 schema ───────────────────────────────────────────
//
// 相较早期数据库的三处结构变化：
//
//  1. users 不再挂设备字段。设备单独成表，一把密钥能绑多台。
//     这解决了「手机和桌面必须用两把密钥」的别扭。
//  2. 好友关系独立建模。双向 = 两条单向记录成对存在，
//     删除留 tombstone，防止"删了再加"绕过申请。
//  3. 会话状态（未读/置顶/免打扰/隐藏）按用户存，
//     不再是"一个会话一份全局状态"。

const schemaV1 = `
CREATE TABLE IF NOT EXISTS users (
    uid           INTEGER PRIMARY KEY AUTOINCREMENT,
    key_hash      TEXT    NOT NULL UNIQUE,
    alias         TEXT    NOT NULL UNIQUE,
    display_name  TEXT    NOT NULL,
    avatar        TEXT    NOT NULL DEFAULT '',  -- file_id（复用 files 表），空表示用首字兜底
    bio           TEXT    NOT NULL DEFAULT '',  -- 个性签名
    status        INTEGER NOT NULL DEFAULT 0,   -- 0 未激活 1 正常 2 吊销
    created_at    INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS devices (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    uid          INTEGER NOT NULL,
    device_id    TEXT    NOT NULL UNIQUE,       -- 服务端分配
    device_fp    TEXT    NOT NULL,              -- 设备指纹
    device_class TEXT    NOT NULL DEFAULT '',   -- 设备类型：phone/tablet/linux/windows/macos/web
    device_name TEXT,
    platform    TEXT,
    created_at  INTEGER NOT NULL,
    last_seen   INTEGER
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_devices_uid_class_fp ON devices(uid, device_class, device_fp);
CREATE INDEX IF NOT EXISTS idx_devices_uid ON devices(uid);

CREATE TABLE IF NOT EXISTS friend_requests (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    from_uid   INTEGER NOT NULL,
    to_uid     INTEGER NOT NULL,
    message    TEXT,
    status     INTEGER NOT NULL DEFAULT 0,      -- 0 待处理 1 同意 2 拒绝 3 过期 4 撤回
    created_at INTEGER NOT NULL,
    updated_at INTEGER
);
CREATE INDEX IF NOT EXISTS idx_fr_to ON friend_requests(to_uid, status);
CREATE UNIQUE INDEX IF NOT EXISTS idx_fr_pending
    ON friend_requests(from_uid, to_uid) WHERE status = 0;

CREATE TABLE IF NOT EXISTS friendships (
    uid        INTEGER NOT NULL,
    peer_uid   INTEGER NOT NULL,
    status     INTEGER NOT NULL DEFAULT 1,      -- 1 好友 2 已删除（tombstone）
    remark     TEXT,
    is_starred INTEGER NOT NULL DEFAULT 0,
    is_muted   INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    deleted_at INTEGER,
    PRIMARY KEY (uid, peer_uid)
);
CREATE INDEX IF NOT EXISTS idx_fs_uid_status ON friendships(uid, status);

CREATE TABLE IF NOT EXISTS blocks (
    uid        INTEGER NOT NULL,
    target_uid INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (uid, target_uid)
);

CREATE TABLE IF NOT EXISTS conversations (
    id   TEXT PRIMARY KEY,
    kind INTEGER NOT NULL DEFAULT 1,
    seq  INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS user_conversations (
    uid             INTEGER NOT NULL,
    conversation_id TEXT    NOT NULL,
    last_read_seq   INTEGER NOT NULL DEFAULT 0,
    unread          INTEGER NOT NULL DEFAULT 0,
    is_pinned       INTEGER NOT NULL DEFAULT 0,
    is_muted        INTEGER NOT NULL DEFAULT 0,
    hidden          INTEGER NOT NULL DEFAULT 0,
    updated_at      INTEGER NOT NULL,
    PRIMARY KEY (uid, conversation_id)
);

CREATE TABLE IF NOT EXISTS messages (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    conversation_id TEXT    NOT NULL,
    seq             INTEGER NOT NULL,
    from_uid        INTEGER NOT NULL,
    from_device     TEXT,
    client_msg_id   TEXT    NOT NULL,
    kind            INTEGER NOT NULL,
    content         TEXT    NOT NULL,
    created_at      INTEGER NOT NULL,
    UNIQUE(conversation_id, from_uid, client_msg_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_msg_seq ON messages(conversation_id, seq);
CREATE INDEX IF NOT EXISTS idx_msg_time ON messages(conversation_id, id);

-- 离线事件：消息之外的那些变更（好友、会话状态）。
-- 消息本身靠 seq 增量拉，不需要进这张表。
CREATE TABLE IF NOT EXISTS offline_events (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    uid        INTEGER NOT NULL,
    kind       INTEGER NOT NULL,
    payload    TEXT    NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_oe_uid ON offline_events(uid, id);

-- ─── M3：文件 ───────────────────────────────────────────

CREATE TABLE IF NOT EXISTS files (
    id         TEXT PRIMARY KEY,          -- f_ + hash 前 16 字节
    md5        TEXT    NOT NULL,
    size       INTEGER NOT NULL,
    mime       TEXT    NOT NULL,
    width      INTEGER,
    height     INTEGER,
    duration   INTEGER,
    storage_key TEXT,
    ref_count  INTEGER NOT NULL DEFAULT 1,
    uploader_uid INTEGER NOT NULL DEFAULT 0,  -- 第一个上传者的 uid；0 = 老库没记录
    created_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_files_md5 ON files(md5, size);
CREATE TABLE IF NOT EXISTS file_uploaders (
    file_id TEXT NOT NULL REFERENCES files(id) ON DELETE CASCADE,
    uid INTEGER NOT NULL REFERENCES users(uid) ON DELETE CASCADE,
    PRIMARY KEY(file_id, uid)
);

-- ─── M4：空间 ───────────────────────────────────────────

CREATE TABLE IF NOT EXISTS posts (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    author_uid    INTEGER NOT NULL,
    content       TEXT    NOT NULL DEFAULT '',
    images        TEXT    NOT NULL DEFAULT '[]',   -- JSON 数组，最多 9 个 file_id
    visibility    INTEGER NOT NULL DEFAULT 0,      -- 0 好友 1 公开 2 私密
    like_count    INTEGER NOT NULL DEFAULT 0,
    comment_count INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_posts_author ON posts(author_uid, id DESC);

CREATE TABLE IF NOT EXISTS post_likes (
    post_id    INTEGER NOT NULL,
    uid        INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (post_id, uid)
);

CREATE TABLE IF NOT EXISTS post_comments (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    post_id    INTEGER NOT NULL,
    uid        INTEGER NOT NULL,
    content    TEXT    NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_comments_post ON post_comments(post_id, id);

-- ─── M2：群 ─────────────────────────────────────────────

CREATE TABLE IF NOT EXISTS groups (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    group_no     TEXT    NOT NULL UNIQUE,      -- 对外群号
    name         TEXT    NOT NULL,
    notice       TEXT    NOT NULL DEFAULT '',
    avatar       TEXT    NOT NULL DEFAULT '',
    owner_uid    INTEGER NOT NULL,
    member_count INTEGER NOT NULL DEFAULT 0,   -- 原子计数器，不用 COUNT(*)
    max_members  INTEGER NOT NULL DEFAULT 200,
    mute_all     INTEGER NOT NULL DEFAULT 0,
    status       INTEGER NOT NULL DEFAULT 0,   -- 0 正常 1 封禁 2 解散
    created_at   INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS group_members (
    group_id    INTEGER NOT NULL,
    uid         INTEGER NOT NULL,
    role        INTEGER NOT NULL DEFAULT 0,    -- 0 成员 1 管理员 2 群主
    status      INTEGER NOT NULL DEFAULT 0,    -- 0 正常 1 已退 2 被踢 3 黑名单
    mute_until  INTEGER,                       -- 禁言到期（毫秒），NULL 表示没禁言
    inviter_uid INTEGER,
    join_time   INTEGER NOT NULL,
    leave_time  INTEGER,
    PRIMARY KEY (group_id, uid)
);
CREATE INDEX IF NOT EXISTS idx_gm_uid ON group_members(uid, status);

-- M6：登录记录。一把密钥同时只保持一个在线登录，这里留全量历史。
CREATE TABLE IF NOT EXISTS login_records (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    uid         INTEGER NOT NULL,
    device_id   TEXT    NOT NULL DEFAULT '',
    device_fp   TEXT    NOT NULL DEFAULT '',
    device_name  TEXT    NOT NULL DEFAULT '',
    device_class TEXT    NOT NULL DEFAULT '',
    platform     TEXT    NOT NULL DEFAULT '',
    ip           TEXT    NOT NULL DEFAULT '',
    user_agent  TEXT    NOT NULL DEFAULT '',
    state       INTEGER NOT NULL DEFAULT 1,   -- 1 在线 2 已下线 3 已被服务端删除（进黑名单）
    login_at    INTEGER NOT NULL,
    seen_at     INTEGER NOT NULL DEFAULT 0,
    logout_at   INTEGER NOT NULL DEFAULT 0,
    reason      TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_lr_uid ON login_records(uid, id DESC);
CREATE INDEX IF NOT EXISTS idx_lr_ip ON login_records(uid, ip, state);

-- M6：登录地址黑名单。服务端删掉某条登录地址就自动写这里；
-- approved_at > 0 表示管理员手动放行过，之后不再拦截。
CREATE TABLE IF NOT EXISTS login_blacklist (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    uid         INTEGER NOT NULL,
    ip          TEXT    NOT NULL,
    device_fp   TEXT    NOT NULL DEFAULT '',
    device_name TEXT    NOT NULL DEFAULT '',
    reason      TEXT    NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL,
    approved_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_lb_uid ON login_blacklist(uid, approved_at);
`

func (s *Store) migrate() error {
	if _, err := s.db.Exec(mobilePushSchema); err != nil {
		return err
	}
	if !s.hasColumn("mobile_push_devices", "channel") {
		if _, err := s.db.Exec(`ALTER TABLE mobile_push_devices ADD COLUMN channel TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if _, err := s.db.Exec(schemaV1); err != nil {
		return err
	}
	if _, err := s.db.Exec(storageSchema); err != nil {
		return err
	}
	if !s.hasColumn("post_comments", "reply_to") {
		if _, err := s.db.Exec(`ALTER TABLE post_comments ADD COLUMN reply_to INTEGER`); err != nil {
			return err
		}
	}
	// messages 加 from_device（老库升级）
	if !s.hasColumn("messages", "from_device") {
		if _, err := s.db.Exec(`ALTER TABLE messages ADD COLUMN from_device TEXT`); err != nil {
			return err
		}
	}
	if !s.hasColumn("messages", "edited_at") {
		if _, err := s.db.Exec("ALTER TABLE messages ADD COLUMN edited_at INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}

	// M2：消息加撤回字段
	if !s.hasColumn("messages", "status") {
		if _, err := s.db.Exec(`ALTER TABLE messages ADD COLUMN status INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if !s.hasColumn("messages", "recalled_at") {
		if _, err := s.db.Exec(`ALTER TABLE messages ADD COLUMN recalled_at INTEGER`); err != nil {
			return err
		}
	}
	if !s.hasColumn("messages", "recalled_by") {
		if _, err := s.db.Exec(`ALTER TABLE messages ADD COLUMN recalled_by INTEGER`); err != nil {
			return err
		}
	}

	// 用磁盘索引缩小附件授权时需要读取的历史记录范围。
	if _, err := s.db.Exec(`
CREATE INDEX IF NOT EXISTS idx_messages_live_file
ON messages(CASE WHEN json_valid(content) THEN json_extract(content, '$.file_id') END)
WHERE status = 0 AND kind <> 1;`); err != nil {
		return err
	}

	// M4：用户加头像 / 签名列（老库升级）
	if !s.hasColumn("users", "avatar") {
		if _, err := s.db.Exec(`ALTER TABLE users ADD COLUMN avatar TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !s.hasColumn("users", "bio") {
		if _, err := s.db.Exec(`ALTER TABLE users ADD COLUMN bio TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	// M5：资料是否公开。1 = 允许别人看到头像/昵称/签名（默认），0 = 只暴露别名。
	// 默认给 1，因为「能看见好友的脸」是这个 App 的基本体验；
	// 想藏起来的人在设置里关掉就行。
	if !s.hasColumn("users", "profile_public") {
		if _, err := s.db.Exec(`ALTER TABLE users ADD COLUMN profile_public INTEGER NOT NULL DEFAULT 1`); err != nil {
			return err
		}
	}
	// P0 身份层：用户自选的公开账号 ID。旧账号先留空，登录后自行领取；
	// alias 继续保留为兼容寻址。
	if !s.hasColumn("users", "custom_id") {
		if _, err := s.db.Exec(`ALTER TABLE users ADD COLUMN custom_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !s.hasColumn("users", "custom_id_changed_at") {
		if _, err := s.db.Exec(`ALTER TABLE users ADD COLUMN custom_id_changed_at INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if _, err := s.db.Exec(`
CREATE UNIQUE INDEX IF NOT EXISTS idx_users_custom_id ON users(custom_id) WHERE custom_id <> '';`); err != nil {
		return err
	}
	// 旧 ID 保留 90 天：期间不能被别人注册，并继续解析到原 uid。
	if _, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS user_id_history (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    custom_id   TEXT    NOT NULL,
    uid         INTEGER NOT NULL,
    retired_at  INTEGER NOT NULL,
    expires_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_user_id_history_lookup ON user_id_history(custom_id, expires_at);
CREATE INDEX IF NOT EXISTS idx_user_id_history_uid ON user_id_history(uid, retired_at);`); err != nil {
		return err
	}
	// 一次性切换状态：旧 alias 的公开解析是否已经停用。
	// 放在库里而不是只看环境变量，CLI 才能原子地写、服务端重启后读到。
	if _, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS server_settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);`); err != nil {
		return err
	}

	// custom_id 登录：人类账号的密码凭证。uid 主键，一个账号一份凭证。
	// 不回退/不重建 users，旧 key_hash 先禁用、不物理删除。
	if _, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS user_credentials (
    uid            INTEGER PRIMARY KEY,
    password_hash  TEXT    NOT NULL,
    created_at     INTEGER NOT NULL,
    changed_at     INTEGER NOT NULL,
    reset_required INTEGER NOT NULL DEFAULT 0
);`); err != nil {
		return err
	}

	// 一次性激活/重置动作：token 只存 hash，用后即失效，带过期时间。
	if _, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS auth_actions (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    uid        INTEGER NOT NULL,
    token_hash TEXT    NOT NULL,
    kind       TEXT    NOT NULL,           -- activate / reset
    expires_at INTEGER NOT NULL,
    used_at    INTEGER NOT NULL DEFAULT 0
);`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
CREATE INDEX IF NOT EXISTS idx_auth_actions_token ON auth_actions(token_hash);`); err != nil {
		return err
	}

	// M5：群邀请要经过对方同意。
	//
	// 以前 `POST /api/groups/{id}/members` 是直接把好友塞进群 —— 对方毫无选择权，
	// 一觉醒来发现自己在陌生的群里。改成邀请制：这里只落一条待处理记录。
	if _, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS group_invites (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    group_id   INTEGER NOT NULL,
    from_uid   INTEGER NOT NULL,
    to_uid     INTEGER NOT NULL,
    message    TEXT    NOT NULL DEFAULT '',
    status     INTEGER NOT NULL DEFAULT 0, -- 0 待处理 1 同意 2 拒绝 3 已失效
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);`); err != nil {
		return err
	}
	// 同一个群对同一个人只留一条待处理邀请，重复邀请不叠加
	if _, err := s.db.Exec(`
CREATE UNIQUE INDEX IF NOT EXISTS idx_ginv_pending
    ON group_invites(group_id, to_uid) WHERE status = 0;`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
CREATE INDEX IF NOT EXISTS idx_ginv_to ON group_invites(to_uid, status);`); err != nil {
		return err
	}

	// M5：群加对外短码。
	//
	// `grp_<自增id>` 是内部坐标，换库/重建就变；外面（比如 聊天机器人、
	// 口头传播）需要一个稳定、短、可复制的标识，所以给群也发一个 4 字符短码，
	// 和用户 alias 同一个字符集与长度。
	if !s.hasColumn("groups", "alias") {
		if _, err := s.db.Exec(`ALTER TABLE groups ADD COLUMN alias TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	// 老群回填：没有短码的补一个（只在启动时跑一次，量很小）
	if rows, err := s.db.Query(`SELECT id FROM groups WHERE alias = ''`); err == nil {
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
		for _, id := range ids {
			for attempt := 0; attempt < 10; attempt++ {
				a := newAlias()
				var n int
				_ = s.db.QueryRow(`SELECT COUNT(*) FROM groups WHERE alias = ?`, a).Scan(&n)
				if n != 0 {
					continue
				}
				if _, err := s.db.Exec(`UPDATE groups SET alias = ? WHERE id = ?`, a, id); err == nil {
					break
				}
			}
		}
	}

	// M6：会话纪元。每次登录接管 / 服务端强制下线都 +1，旧 token 立刻全部失效。
	if !s.hasColumn("users", "session_epoch") {
		if _, err := s.db.Exec(`ALTER TABLE users ADD COLUMN session_epoch INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if !s.hasColumn("users", "last_login_at") {
		if _, err := s.db.Exec(`ALTER TABLE users ADD COLUMN last_login_at INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if !s.hasColumn("users", "last_login_ip") {
		if _, err := s.db.Exec(`ALTER TABLE users ADD COLUMN last_login_ip TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}

	// M6b：设备类型。一把密钥每个类别只留一个在线位置，
	// 所以 phone / tablet / linux / windows / macos / web 各占一格。
	if !s.hasColumn("devices", "device_class") {
		if _, err := s.db.Exec(`ALTER TABLE devices ADD COLUMN device_class TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !s.hasColumn("login_records", "device_class") {
		if _, err := s.db.Exec(`ALTER TABLE login_records ADD COLUMN device_class TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	// 老的唯一键是 (uid, device_fp)，它把"同一台机器不能占两个格子"写死了。
	// 现在正确的是 (uid, device_class, device_fp)：一台机器可以是 dsh 的 agent，
	// 同时又是桌面端的 linux，两者互不相干。
	if _, err := s.db.Exec(`DROP INDEX IF EXISTS idx_devices_uid_fp`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
CREATE UNIQUE INDEX IF NOT EXISTS idx_devices_uid_class_fp
    ON devices(uid, device_class, device_fp)`); err != nil {
		return err
	}

	// 老库里的设备行按 platform 推一个类别出来
	if _, err := s.db.Exec(`
UPDATE devices SET device_class = CASE
    WHEN platform = 'android' OR platform = 'ios' THEN 'phone'
    ELSE COALESCE(NULLIF(platform, ''), 'unknown') END
 WHERE device_class = ''`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
UPDATE login_records SET device_class = CASE
    WHEN platform = 'android' OR platform = 'ios' THEN 'phone'
    ELSE COALESCE(NULLIF(platform, ''), 'unknown') END
 WHERE device_class = ''`); err != nil {
		return err
	}
	// 老库里同一个类别可能挂着好几台（M1 允许多设备）：只留最新那台，
	// 否则下面的唯一索引建不起来，而且和"每个类别一个位置"自相矛盾。
	if _, err := s.db.Exec(`
DELETE FROM devices WHERE id NOT IN (
    SELECT MAX(id) FROM devices GROUP BY uid, device_class
)`); err != nil {
		return err
	}
	if _, err := s.db.Exec(`
CREATE UNIQUE INDEX IF NOT EXISTS idx_devices_uid_class
    ON devices(uid, device_class) WHERE device_class <> ''`); err != nil {
		return err
	}

	// M3：群加头像列（老库升级）
	if !s.hasColumn("groups", "avatar") {
		if _, err := s.db.Exec(`ALTER TABLE groups ADD COLUMN avatar TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}

	// M7：files 记住上传者。下载要判"这是不是你的文件"，光有 ref_count 不够。
	// 老库这一列是 0，等于"没有上传者记录"，那些文件只能靠消息引用判可见性。
	if !s.hasColumn("files", "uploader_uid") {
		if _, err := s.db.Exec(`ALTER TABLE files ADD COLUMN uploader_uid INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}

	// 旧库迁移：把 users 上的设备字段搬到 devices 表
	if s.hasColumn("users", "device_uuid") {
		if err := s.migrateDevicesOutOfUsers(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) hasColumn(table, col string) bool {
	var n int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, col).Scan(&n)
	return err == nil && n > 0
}

// migrateDevicesOutOfUsers 把旧库的 users.device_* 迁到 devices 表，然后重建 users。
func (s *Store) migrateDevicesOutOfUsers() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(`
SELECT uid, key_hash, alias, display_name, status, created_at,
       COALESCE(device_uuid,''), COALESCE(device_fp,''),
       COALESCE(device_name,''), COALESCE(platform,''), COALESCE(bound_at,0)
  FROM users`)
	if err != nil {
		return err
	}
	type old struct {
		uid, status, createdAt, boundAt                 int64
		keyHash, alias, display, dev, fp, devName, plat string
	}
	var olds []old
	for rows.Next() {
		var o old
		if err := rows.Scan(&o.uid, &o.keyHash, &o.alias, &o.display, &o.status,
			&o.createdAt, &o.dev, &o.fp, &o.devName, &o.plat, &o.boundAt); err != nil {
			rows.Close()
			return err
		}
		olds = append(olds, o)
	}
	rows.Close()

	// 重建 users（去掉设备列）
	if _, err := tx.Exec(`
CREATE TABLE users_m1 (
    uid           INTEGER PRIMARY KEY AUTOINCREMENT,
    key_hash      TEXT    NOT NULL UNIQUE,
    alias         TEXT    NOT NULL UNIQUE,
    display_name  TEXT    NOT NULL,
    status        INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL
)`); err != nil {
		return err
	}
	for _, o := range olds {
		if _, err := tx.Exec(
			`INSERT INTO users_m1(uid, key_hash, alias, display_name, status, created_at) VALUES(?,?,?,?,?,?)`,
			o.uid, o.keyHash, o.alias, o.display, o.status, o.createdAt); err != nil {
			return err
		}
		// 有设备的搬进 devices
		if o.dev != "" {
			fp := o.fp
			if fp == "" {
				// 老数据没指纹：用一个可识别的占位，下次登录会补上
				fp = "legacy:" + o.dev
			}
			if _, err := tx.Exec(`
INSERT OR IGNORE INTO devices(uid, device_id, device_fp, device_name, platform, created_at, last_seen)
VALUES(?,?,?,?,?,?,?)`, o.uid, o.dev, fp, o.devName, o.plat, o.boundAt, o.boundAt); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`DROP TABLE users`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE users_m1 RENAME TO users`); err != nil {
		return err
	}
	return tx.Commit()
}

// ─── 迁移辅助：会话状态初始化 ───────────────────────────

// ensureUserConversation 保证 (uid, cid) 这一行存在。
func (s *Store) ensureUserConversation(ctx ctxT, uid int64, cid string, now int64) error {
	_, err := s.db.ExecContext(ctx, `
INSERT OR IGNORE INTO user_conversations(uid, conversation_id, updated_at) VALUES(?,?,?)`,
		uid, cid, now)
	return err
}

// bumpUnread 给会话内除发送者外的成员 +1 未读。
func (s *Store) bumpUnread(ctx ctxT, cid string, fromUID int64, now int64) error {
	members, err := s.conversationMembers(ctx, cid)
	if err != nil {
		return err
	}
	for _, uid := range members {
		if uid == fromUID {
			continue
		}
		if err := s.ensureUserConversation(ctx, uid, cid, now); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `
UPDATE user_conversations
   SET unread = unread + 1, hidden = 0, updated_at = ?
 WHERE uid = ? AND conversation_id = ?`, now, uid, cid); err != nil {
			return err
		}
	}
	return nil
}

// conversationMembers 从会话 ID 反推成员。
//
// c2c_A_B  → 两个人
// grp_G    → 群里所有 status=0 的成员（M2 新增）
func (s *Store) conversationMembers(ctx ctxT, cid string) ([]int64, error) {
	if gid, ok := parseGroupCID(cid); ok {
		rows, err := s.db.QueryContext(ctx,
			`SELECT uid FROM group_members WHERE group_id = ? AND status = 0`, gid)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var uid int64
			if err := rows.Scan(&uid); err != nil {
				return nil, err
			}
			out = append(out, uid)
		}
		return out, rows.Err()
	}

	var a, b int64
	if _, err := fmt.Sscanf(cid, "c2c_%d_%d", &a, &b); err != nil {
		return nil, nil
	}
	return []int64{a, b}, nil
}

// EnsureConversationKind 建会话并指定类型（1 单聊 2 群聊）。
func (s *Store) EnsureConversationKind(ctx ctxT, cid string, kind int) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO conversations(id, kind, seq) VALUES(?,?,0)`, cid, kind)
	return err
}

// ─── 好友关系 ────────────────────────────────────────────

type FriendRequest struct {
	ID           int64  `json:"id"`
	FromUID      int64  `json:"from_uid"`
	ToUID        int64  `json:"to_uid"`
	FromAlias    string `json:"from_alias"`
	FromCustomID string `json:"from_custom_id"`
	FromName     string `json:"from_name"`
	ToAlias      string `json:"to_alias"`
	ToCustomID   string `json:"to_custom_id"`
	ToName       string `json:"to_name"`
	Message      string `json:"message"`
	Status       int    `json:"status"`
	CreatedAt    int64  `json:"created_at"`
}

type Friend struct {
	UID       int64  `json:"uid"`
	Alias     string `json:"alias"`
	CustomID  string `json:"custom_id"`
	Name      string `json:"display_name"`
	Avatar    string `json:"avatar"`
	Remark    string `json:"remark"`
	IsStarred bool   `json:"is_starred"`
	IsMuted   bool   `json:"is_muted"`
	CreatedAt int64  `json:"created_at"`
}

// ErrAlreadyFriend / ErrBlocked 等放在 store.go 的错误块里。

// SendFriendRequest 发好友申请。
//
// 三种情况要分开处理：
//   - 已经是好友 → 直接报错，别浪费对方一次确认
//   - 对方也申请过我（反向 pending）→ 直接互加
//   - 我被对方拉黑 → 表面"已发送"，实际丢弃（不给拉黑方任何反馈渠道）
func (s *Store) SendFriendRequest(ctx ctxT, fromUID, toUID int64, message string) (*FriendRequest, error) {
	if fromUID == toUID {
		return nil, ErrSelfChat
	}
	if blocked, _ := s.IsBlocked(ctx, toUID, fromUID); blocked {
		return nil, ErrBlocked
	}
	if ok, _ := s.AreFriends(ctx, fromUID, toUID); ok {
		return nil, ErrAlreadyFriend
	}
	if blocked, _ := s.IsBlocked(ctx, fromUID, toUID); blocked {
		// 我拉黑了对方，还去申请？先解除拉黑
		return nil, ErrBlocked
	}

	// 反向已有 pending → 直接互加
	var revID int64
	err := s.db.QueryRowContext(ctx, `
SELECT id FROM friend_requests WHERE from_uid = ? AND to_uid = ? AND status = 0`,
		toUID, fromUID).Scan(&revID)
	if err == nil {
		if _, err := s.AcceptFriendRequest(ctx, revID, fromUID); err != nil {
			return nil, err
		}
		return &FriendRequest{FromUID: fromUID, ToUID: toUID, Status: 1}, nil
	}

	now := nowMs()
	res, err := s.db.ExecContext(ctx, `
INSERT INTO friend_requests(from_uid, to_uid, message, status, created_at)
VALUES(?,?,?,0,?)`, fromUID, toUID, message, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrRequestPending
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	// 通知收件人：有新申请
	from, _ := s.GetUser(ctx, fromUID)
	if from != nil {
		_ = s.emitEvent(ctx, toUID, EvFriendRequest, map[string]any{
			"request_id": id, "from_uid": fromUID,
			"from_alias": from.Alias, "from_name": from.DisplayName,
			"message": message,
		})
	}
	return &FriendRequest{
		ID: id, FromUID: fromUID, ToUID: toUID, Message: message, CreatedAt: now,
	}, nil
}

// AcceptFriendRequest 同意。事务内写两条单向关系 —— 少写一条就是"单向好友"bug。
func (s *Store) AcceptFriendRequest(ctx ctxT, reqID, operatorUID int64) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var fromUID, toUID, status int64
	if err := tx.QueryRowContext(ctx,
		`SELECT from_uid, to_uid, status FROM friend_requests WHERE id = ?`, reqID).
		Scan(&fromUID, &toUID, &status); err != nil {
		return false, err
	}
	if operatorUID != toUID {
		return false, ErrForbidden
	}
	if status != 0 {
		return false, nil // 已经处理过，幂等
	}

	now := nowMs()
	if _, err := tx.ExecContext(ctx,
		`UPDATE friend_requests SET status = 1, updated_at = ? WHERE id = ? AND status = 0`,
		now, reqID); err != nil {
		return false, err
	}
	for _, pair := range [][2]int64{{fromUID, toUID}, {toUID, fromUID}} {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO friendships(uid, peer_uid, status, created_at)
VALUES(?,?,1,?)
ON CONFLICT(uid, peer_uid) DO UPDATE SET status = 1, deleted_at = NULL`, pair[0], pair[1], now); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}

	// 通知申请人：通过
	op, _ := s.GetUser(ctx, operatorUID)
	if op != nil {
		_ = s.emitEvent(ctx, fromUID, EvFriendAccept, map[string]any{
			"uid": operatorUID, "alias": op.Alias, "display_name": op.DisplayName,
		})
	}
	return true, nil
}

func (s *Store) RejectFriendRequest(ctx ctxT, reqID, operatorUID int64) error {
	now := nowMs()
	_, err := s.db.ExecContext(ctx, `
UPDATE friend_requests SET status = 2, updated_at = ?
 WHERE id = ? AND status = 0 AND to_uid = ?`, now, reqID, operatorUID)
	return err
}

func (s *Store) ListFriendRequests(ctx ctxT, uid int64) ([]FriendRequest, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT r.id, r.from_uid, r.to_uid, COALESCE(r.message,''), r.status, r.created_at,
       COALESCE(f.alias,''), COALESCE(f.custom_id,''), COALESCE(f.display_name,''),
       COALESCE(t.alias,''), COALESCE(t.custom_id,''), COALESCE(t.display_name,'')
  FROM friend_requests r
  LEFT JOIN users f ON f.uid = r.from_uid
  LEFT JOIN users t ON t.uid = r.to_uid
 WHERE (r.to_uid = ? OR r.from_uid = ?) AND r.status IN (0,1,2)
 ORDER BY r.created_at DESC LIMIT 100`, uid, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []FriendRequest{}
	for rows.Next() {
		var r FriendRequest
		if err := rows.Scan(&r.ID, &r.FromUID, &r.ToUID, &r.Message, &r.Status, &r.CreatedAt,
			&r.FromAlias, &r.FromCustomID, &r.FromName, &r.ToAlias, &r.ToCustomID, &r.ToName); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) AreFriends(ctx ctxT, a, b int64) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM friendships WHERE uid = ? AND peer_uid = ? AND status = 1`, a, b).Scan(&n)
	return n > 0, err
}

// DeleteFriend 删好友。留 tombstone：对方那边也看不到我，但数据还在。
func (s *Store) DeleteFriend(ctx ctxT, uid, peerUID int64) error {
	now := nowMs()
	if _, err := s.db.ExecContext(ctx, `
UPDATE friendships SET status = 2, deleted_at = ?
 WHERE uid = ? AND peer_uid = ?`, now, uid, peerUID); err != nil {
		return err
	}
	// 对方那一侧也标记删除（否则他列表里还留着一个删不掉的人）
	if _, err := s.db.ExecContext(ctx, `
UPDATE friendships SET status = 2, deleted_at = ?
 WHERE uid = ? AND peer_uid = ?`, now, peerUID, uid); err != nil {
		return err
	}
	_ = s.emitEvent(ctx, peerUID, EvFriendDelete, map[string]any{"uid": uid})
	return nil
}

func (s *Store) ListFriends(ctx ctxT, uid int64) ([]Friend, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT f.peer_uid, u.alias, COALESCE(u.custom_id,''), u.display_name, COALESCE(u.avatar,''),
       COALESCE(f.remark,''), f.is_starred, f.is_muted, f.created_at
  FROM friendships f JOIN users u ON u.uid = f.peer_uid
 WHERE f.uid = ? AND f.status = 1
 ORDER BY f.is_starred DESC, u.display_name`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Friend{}
	for rows.Next() {
		var f Friend
		var star, mute int
		if err := rows.Scan(&f.UID, &f.Alias, &f.CustomID, &f.Name, &f.Avatar, &f.Remark, &star, &mute, &f.CreatedAt); err != nil {
			return nil, err
		}
		f.IsStarred, f.IsMuted = star == 1, mute == 1
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) UpdateFriend(ctx ctxT, uid, peerUID int64, remark *string, starred, muted *bool) error {
	if remark != nil {
		if _, err := s.db.ExecContext(ctx,
			`UPDATE friendships SET remark = ? WHERE uid = ? AND peer_uid = ? AND status = 1`,
			*remark, uid, peerUID); err != nil {
			return err
		}
	}
	if starred != nil {
		v := 0
		if *starred {
			v = 1
		}
		if _, err := s.db.ExecContext(ctx,
			`UPDATE friendships SET is_starred = ? WHERE uid = ? AND peer_uid = ? AND status = 1`,
			v, uid, peerUID); err != nil {
			return err
		}
	}
	if muted != nil {
		v := 0
		if *muted {
			v = 1
		}
		if _, err := s.db.ExecContext(ctx,
			`UPDATE friendships SET is_muted = ? WHERE uid = ? AND peer_uid = ? AND status = 1`,
			v, uid, peerUID); err != nil {
			return err
		}
	}
	return nil
}

// ─── 黑名单 ──────────────────────────────────────────────

func (s *Store) IsBlocked(ctx ctxT, uid, targetUID int64) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM blocks WHERE uid = ? AND target_uid = ?`, uid, targetUID).Scan(&n)
	return n > 0, err
}

func (s *Store) Block(ctx ctxT, uid, targetUID int64) error {
	if uid == targetUID {
		return ErrSelfChat
	}
	now := nowMs()
	if _, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO blocks(uid, target_uid, created_at) VALUES(?,?,?)`,
		uid, targetUID, now); err != nil {
		return err
	}
	// 拉黑即删好友（双向 tombstone），但关系数据保留
	return s.DeleteFriend(ctx, uid, targetUID)
}

func (s *Store) Unblock(ctx ctxT, uid, targetUID int64) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM blocks WHERE uid = ? AND target_uid = ?`, uid, targetUID)
	// 注意：解除拉黑不自动恢复好友关系
	return err
}

func (s *Store) ListBlocks(ctx ctxT, uid int64) ([]Friend, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT b.target_uid, u.alias, COALESCE(u.custom_id,''), u.display_name, '', 0, 0, b.created_at
  FROM blocks b JOIN users u ON u.uid = b.target_uid
 WHERE b.uid = ? ORDER BY b.created_at DESC`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Friend{}
	for rows.Next() {
		var f Friend
		var star, mute int
		if err := rows.Scan(&f.UID, &f.Alias, &f.CustomID, &f.Name, &f.Avatar, &f.Remark, &star, &mute, &f.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ─── 会话状态 ────────────────────────────────────────────

// ConversationState 是"这个用户对这个会话"的个性化设置。
type ConversationState struct {
	ConversationID string `json:"cid"`
	LastReadSeq    int64  `json:"last_read_seq"`
	Unread         int    `json:"unread"`
	IsPinned       bool   `json:"is_pinned"`
	IsMuted        bool   `json:"is_muted"`
	Hidden         bool   `json:"hidden"`
}

func (s *Store) GetConversationState(ctx ctxT, uid int64, cid string) (*ConversationState, error) {
	var st ConversationState
	var pin, mute, hidden int
	err := s.db.QueryRowContext(ctx, `
SELECT conversation_id, last_read_seq, unread, is_pinned, is_muted, hidden
  FROM user_conversations WHERE uid = ? AND conversation_id = ?`, uid, cid).
		Scan(&st.ConversationID, &st.LastReadSeq, &st.Unread, &pin, &mute, &hidden)
	if err == sql.ErrNoRows {
		return &ConversationState{ConversationID: cid}, nil
	}
	if err != nil {
		return nil, err
	}
	st.IsPinned, st.IsMuted, st.Hidden = pin == 1, mute == 1, hidden == 1
	return &st, nil
}

// MarkRead 把已读位置推到 seq，未读数按差值减少。
//
// 只增不减：如果客户端因为乱序上报了更小的 seq，不能把已读往回退。
func (s *Store) MarkRead(ctx ctxT, uid int64, cid string, seq int64) error {
	now := nowMs()
	if err := s.ensureUserConversation(ctx, uid, cid, now); err != nil {
		return err
	}
	maxSeq, err := s.MaxSeq(ctx, cid)
	if err != nil {
		return err
	}
	if seq > maxSeq {
		seq = maxSeq
	}
	_, err = s.db.ExecContext(ctx, `
UPDATE user_conversations
   SET last_read_seq = MAX(last_read_seq, ?),
       unread = (SELECT COUNT(*) FROM messages m
                  WHERE m.conversation_id = user_conversations.conversation_id
                    AND m.from_uid != user_conversations.uid
                    AND m.seq > MAX(user_conversations.last_read_seq, ?)
                    AND COALESCE(m.status, 0) = 0),
       updated_at = ?
 WHERE uid = ? AND conversation_id = ?`,
		seq, seq, now, uid, cid)
	return err
}

func (s *Store) SetConversationFlags(ctx ctxT, uid int64, cid string, pin, mute, hidden *bool) error {
	now := nowMs()
	if err := s.ensureUserConversation(ctx, uid, cid, now); err != nil {
		return err
	}
	apply := func(col string, v *bool) error {
		if v == nil {
			return nil
		}
		n := 0
		if *v {
			n = 1
		}
		_, err := s.db.ExecContext(ctx,
			`UPDATE user_conversations SET `+col+` = ?, updated_at = ? WHERE uid = ? AND conversation_id = ?`,
			n, now, uid, cid)
		return err
	}
	if err := apply("is_pinned", pin); err != nil {
		return err
	}
	if err := apply("is_muted", mute); err != nil {
		return err
	}
	if err := apply("hidden", hidden); err != nil {
		return err
	}
	payload := map[string]any{"cid": cid}
	if pin != nil {
		payload["is_pinned"] = *pin
	}
	if mute != nil {
		payload["is_muted"] = *mute
	}
	if hidden != nil {
		payload["hidden"] = *hidden
	}
	_ = s.emitEvent(ctx, uid, EvConvChange, payload)
	return nil
}

// TotalUnread 给客户端算角标用。
func (s *Store) TotalUnread(ctx ctxT, uid int64) (int, error) {
	var n sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT SUM(unread) FROM user_conversations WHERE uid = ? AND hidden = 0`, uid).Scan(&n)
	if err != nil {
		return 0, err
	}
	return int(n.Int64), nil
}

// ─── 离线事件 ────────────────────────────────────────────
//
// 消息有 seq 增量拉取，不依赖这张表。
// 这里只装"不在消息流里"的变更：好友申请、被同意、被删除、会话状态。
// 不然用户离线一晚，第二天打开发现好友列表变了但不知道发生了什么。

const (
	EvFriendRequest = 1 // 有人申请加我
	EvFriendAccept  = 2 // 我的申请被同意
	EvFriendDelete  = 3 // 被删好友
	EvConvChange    = 4 // 会话状态变更（置顶/免打扰/隐藏）
	EvGroupJoin     = 5 // 被拉进群
	EvGroupLeave    = 6 // 被踢/群解散
)

type OfflineEvent struct {
	ID        int64          `json:"id"`
	Kind      int            `json:"kind"`
	Payload   map[string]any `json:"payload"`
	CreatedAt int64          `json:"created_at"`
}

// emitEvent 给某个用户记一条待同步事件。
func (s *Store) emitEvent(ctx ctxT, uid int64, kind int, payload map[string]any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO offline_events(uid, kind, payload, created_at) VALUES(?,?,?,?)`,
		uid, kind, string(b), nowMs())
	return err
}

// PullEvents 拉 afterID 之后的事件。客户端处理后把 last_event_id 存下来。
func (s *Store) PullEvents(ctx ctxT, uid int64, afterID int64, limit int) ([]OfflineEvent, int64, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, kind, payload, created_at FROM offline_events
 WHERE uid = ? AND id > ? ORDER BY id ASC LIMIT ?`, uid, afterID, limit)
	if err != nil {
		return nil, afterID, err
	}
	defer rows.Close()

	out := []OfflineEvent{}
	cursor := afterID
	for rows.Next() {
		var e OfflineEvent
		var payload string
		if err := rows.Scan(&e.ID, &e.Kind, &payload, &e.CreatedAt); err != nil {
			return nil, afterID, err
		}
		_ = json.Unmarshal([]byte(payload), &e.Payload)
		out = append(out, e)
		cursor = e.ID
	}
	return out, cursor, rows.Err()
}

// PruneEvents 清掉太老的事件（默认 7 天），防止表无限增长。
func (s *Store) PruneEvents(ctx ctxT, olderThanMs int64) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM offline_events WHERE created_at < ?`, olderThanMs)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
