package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ─── 错误 ────────────────────────────────────────────────

var (
	ErrInvalidKey       = errors.New("密钥无效")
	ErrKeyRevoked       = errors.New("密钥已被吊销")
	ErrAccessKeyRemoved = errors.New("该账号的访问密钥已经移除过")
	ErrDeviceMismatch   = errors.New("该密钥已绑定其他设备")
	ErrDeviceLimit      = errors.New("该密钥绑定的设备数已达上限")
	ErrAliasNotFound    = errors.New("找不到该别名")
	ErrSelfChat         = errors.New("不能和自己聊天")
	ErrAlreadyFriend    = errors.New("你们已经是好友了")
	ErrNotFriend        = errors.New("对方不是你的好友")
	ErrBlocked          = errors.New("无法完成操作")
	ErrRequestPending   = errors.New("已经发过申请，等对方处理")
	ErrForbidden        = errors.New("没有权限")

	// ErrNoAccess 是"你根本不属于这个会话"。
	// 和 ErrForbidden 分开：那个是"你在会话里，但没这个操作的权限"（比如群成员
	// 撤别人的消息），这个是"连看都不该给你看"。上层把它统一映射成 403，
	// 且不区分"会话不存在"和"你不属于它"，免得泄露会话是否存在。
	ErrNoAccess = errors.New("无权访问该会话")
)

// ctxT 只是 context.Context 的短别名，schema.go 里用得多。
type ctxT = context.Context

func nowMs() int64 { return time.Now().UnixMilli() }

// ─── 数据模型 ────────────────────────────────────────────

// User 就是一个 access key。没有账号密码，只有密钥。
// Alias 是公开的寻址标识（4 位），DisplayName 是纯显示名（可重复、可改、无 ID 性质）。
type User struct {
	UID      int64  `json:"uid"`
	Alias    string `json:"alias"`
	CustomID string `json:"custom_id"` // 用户自选的公开账号 ID；空串表示还没领取
	// 修改冷却状态只在本人的 /api/me 里有意义；其他路径留 0 并由 omitempty 隐藏。
	CustomIDChangedAt    int64  `json:"custom_id_changed_at,omitempty"`
	CustomIDNextChangeAt int64  `json:"custom_id_next_change_at,omitempty"`
	DisplayName          string `json:"display_name"`
	Avatar               string `json:"avatar"` // file_id；空表示客户端用显示名首字兜底
	Bio                  string `json:"bio"`    // 个性签名
	Status               int    `json:"status"` // 0 未激活 1 正常 2 吊销
	// ProfilePublic 表示这份资料允不允许别人看。false 时对外只给别名。
	ProfilePublic bool  `json:"profile_public"`
	CreatedAt     int64 `json:"created_at"`

	// 以下字段不属于用户，属于"这次登录用的设备"。放在一起只是方便序列化。
	DeviceID    string `json:"device_id,omitempty"`
	DeviceName  string `json:"device_name,omitempty"`
	Platform    string `json:"platform,omitempty"`
	DeviceCount int    `json:"device_count,omitempty"`
}

type Message struct {
	ID             int64  `json:"id"`
	ConversationID string `json:"cid"`
	Seq            int64  `json:"seq"`
	FromUID        int64  `json:"from_uid"`
	FromAlias      string `json:"from_alias"`     // 发送者的公开短码；join users 得来，不落 messages 表
	FromCustomID   string `json:"from_custom_id"` // 发送者自选的公开 ID；空串表示未领取
	FromName       string `json:"from_name"`      // 群聊气泡上要显示的名字（同样 join 得来）
	// FromAvatar 是 file_id。对方关掉资料公开时为空，客户端回退到名字首字。
	FromAvatar  string `json:"from_avatar"`
	ClientMsgID string `json:"client_msg_id"`
	Kind        int    `json:"kind"` // 1 文本
	Content     string `json:"content"`
	CreatedAt   int64  `json:"created_at"`
	Status      int    `json:"status"`      // 0 正常 1 已撤回
	RecalledBy  int64  `json:"recalled_by"` // 谁撤的
	EditedAt    int64  `json:"edited_at,omitempty"`
	RecalledAt  int64  `json:"recalled_at"`
}

type Conversation struct {
	ID           string `json:"id"`
	Kind         int    `json:"kind"` // 1 单聊
	PeerUID      int64  `json:"peer_uid"`
	PeerAlias    string `json:"peer_alias"`
	PeerCustomID string `json:"peer_custom_id"`
	PeerName     string `json:"peer_name"`
	PeerAvatar   string `json:"peer_avatar"`
	LastSeq      int64  `json:"last_seq"`
	LastKind     int    `json:"last_kind"`
	LastText     string `json:"last_text"`
	LastTime     int64  `json:"last_time"`
	Unread       int64  `json:"unread"`
	LastReadSeq  int64  `json:"last_read_seq"`
	IsPinned     bool   `json:"is_pinned"`
	IsMuted      bool   `json:"is_muted"`
	MemberCount  int    `json:"member_count"` // 群人数（单聊为 0）
	MyRole       int    `json:"my_role"`      // 我在群里的角色
	// 群的对外标识与公告：客户端在会话标题下、群设置页都要显示。
	// 放在会话列表里一起下发，省得每进一次群设置再拉一次详情。
	GroupNo    string `json:"group_no"`
	GroupAlias string `json:"alias"`
	Notice     string `json:"notice"`
}

// ─── 存储 ────────────────────────────────────────────────

type Store struct {
	db         *sql.DB
	maxDevices int    // 一把密钥最多绑几台设备；<=0 表示不限
	path       string // 数据库文件路径，管理控制台要拿它算体积
	// 旧 4 位 alias 是否已停用公开解析。由 CLI 原子写入、重启后加载。
	legacyAliasDisabled bool
	// 认证模式：legacy / dual / custom_id。由 CLI 原子写入、重启后加载。
	authMode string
}

func OpenStore(path string, maxDevices int) (*Store, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(FULL)&_pragma=cache_size(-4096)&_pragma=temp_store(FILE)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// 单机 SQLite，写并发靠串行化更稳
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		return nil, err
	}
	s := &Store{db: db, maxDevices: maxDevices, path: path}
	if err := s.migrate(); err != nil {
		return nil, err
	}
	if err := s.loadLegacyAliasState(context.Background()); err != nil {
		return nil, err
	}
	if err := s.loadAuthMode(context.Background()); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

const defaultKeyPepper = "loom-local-pepper-change-me"

// normalizeKey 去掉连字符和空白，统一大写。
// 让用户输入 "loom-7x3m-9f2k-4q8n" 和 "LOOM7X3M9F2K4Q8N" 都能登录。
func normalizeKey(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, " ", "")
	return s
}

func hashKey(s string) string {
	pepper := os.Getenv("LOOM_KEY_PEPPER")
	if pepper == "" {
		pepper = defaultKeyPepper
	}
	h := sha256.Sum256([]byte(pepper + normalizeKey(s)))
	return hex.EncodeToString(h[:])
}

// ─── 登录 / 单位置绑定（M6）─────────────────────────────

// LoginByKey 是这个系统唯一的认证入口。
//
// M6 之后一把密钥只绑一个登录位置：
//
//	同一台设备（指纹不变）再登录 → 沿用同一 device_id，签发新 token，旧 token 立刻失效
//	换一台设备登录              → 接管：旧设备记录标"被新设备接管"，旧 token 全废，
//	                             长连接收 3008，新设备拿到新 device_id
//	该 IP 在黑名单里            → ErrLoginBanned，只能管理员手动放行
//
// 每次登录都把 users.session_epoch +1，token 里编着签发时的纪元，
// 所以"同时只能保持一个登录"是服务端强制的，不靠客户端自觉。
//
// 返回 user、device_id、新纪元。
func (s *Store) LoginByKey(ctx ctxT, rawKey, clientDeviceID, deviceFP, deviceName, deviceClass, platform, ip, userAgent string) (*User, string, int64, error) {
	if deviceFP == "" {
		return nil, "", 0, errors.New("缺少设备指纹")
	}
	kh := hashKey(rawKey)

	var u User
	err := s.db.QueryRowContext(ctx,
		`SELECT uid, alias, COALESCE(custom_id,''), display_name, status, created_at
		   FROM users WHERE key_hash = ?`, kh).
		Scan(&u.UID, &u.Alias, &u.CustomID, &u.DisplayName, &u.Status, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", 0, ErrInvalidKey
	}
	if err != nil {
		return nil, "", 0, err
	}
	if u.Status == 2 {
		return nil, "", 0, ErrKeyRevoked
	}

	// 黑名单：被服务端删掉的登录地址，没人手动放行之前一律拒
	if _, banned, err := s.isIPBanned(ctx, u.UID, ip); err != nil {
		return nil, "", 0, err
	} else if banned {
		return nil, "", 0, ErrLoginBanned
	}

	return s.completeLogin(ctx, &u, deviceFP, deviceName, deviceClass, platform, ip, userAgent)
}

// fillUserDevices 把"当前设备"和"设备总数"补进返回体。
func (s *Store) fillUserDevices(ctx ctxT, u *User, deviceID string) (*User, string, error) {
	var name, plat sql.NullString
	_ = s.db.QueryRowContext(ctx,
		`SELECT device_name, platform FROM devices WHERE device_id = ?`, deviceID).Scan(&name, &plat)
	var count int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM devices WHERE uid = ?`, u.UID).Scan(&count)

	u.DeviceID, u.DeviceName, u.Platform, u.DeviceCount = deviceID, name.String, plat.String, count
	return u, deviceID, nil
}

// ListDevices 列出一个密钥绑了哪些设备。
func (s *Store) ListDevices(ctx ctxT, uid int64) ([]map[string]any, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT device_id, device_name, COALESCE(device_class,''), platform, created_at, last_seen
  FROM devices WHERE uid = ? ORDER BY last_seen DESC`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, name, class, plat string
		var created, seen int64
		if err := rows.Scan(&id, &name, &class, &plat, &created, &seen); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"device_id": id, "device_name": name, "device_class": class, "platform": plat,
			"created_at": created, "last_seen": seen,
		})
	}
	return out, rows.Err()
}

// RemoveDevice 解绑一台设备。单位置之后解绑等于把登录位置让空，
// 所以顺手把纪元 +1 —— 旧 token 立刻失效，不会出现"设备没了但还是登录着"。
func (s *Store) RemoveDevice(ctx ctxT, uid int64, deviceID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM devices WHERE uid = ? AND device_id = ?`, uid, deviceID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("找不到该设备")
	}
	if _, err := s.bumpEpoch(ctx, uid); err != nil {
		return err
	}
	return s.closeOpenLogins(ctx, uid, "设备被解绑")
}

func (s *Store) GetUser(ctx ctxT, uid int64) (*User, error) {
	var u User
	err := s.db.QueryRowContext(ctx,
		`SELECT uid, alias, COALESCE(custom_id,''), display_name, COALESCE(avatar,''), COALESCE(bio,''), status, created_at,
		        COALESCE(profile_public,1), COALESCE(custom_id_changed_at,0)
		   FROM users WHERE uid = ?`, uid).
		Scan(&u.UID, &u.Alias, &u.CustomID, &u.DisplayName, &u.Avatar, &u.Bio, &u.Status, &u.CreatedAt,
			&u.ProfilePublic, &u.CustomIDChangedAt)
	if err != nil {
		return nil, err
	}
	if u.CustomIDChangedAt > 0 {
		u.CustomIDNextChangeAt = u.CustomIDChangedAt + customIDCooldown.Milliseconds()
	}
	return &u, nil
}

// 同一台设备是否已经被别的密钥占了（双向绑定的另一向：设备锁密钥）
func (s *Store) SetDisplayName(ctx context.Context, uid int64, name string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET display_name = ? WHERE uid = ?`, name, uid)
	return err
}

// UpdateProfile 部分更新用户资料。三个字段各传 nil 表示"这次不改"，
// 所以清空签名（传空串）和不动签名（传 nil）是两件事。
func (s *Store) UpdateProfile(ctx context.Context, uid int64, name, avatar, bio *string, public *bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if name != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET display_name = ? WHERE uid = ?`, *name, uid); err != nil {
			return err
		}
	}
	if avatar != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET avatar = ? WHERE uid = ?`, *avatar, uid); err != nil {
			return err
		}
	}
	if bio != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET bio = ? WHERE uid = ?`, *bio, uid); err != nil {
			return err
		}
	}
	if public != nil {
		v := 0
		if *public {
			v = 1
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET profile_public = ? WHERE uid = ?`, v, uid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ResolveAlias 用公开短码找用户。别名是唯一寻址方式，显示名不参与寻址。
func (s *Store) ResolveAlias(ctx context.Context, alias string) (*User, error) {
	alias = strings.ToLower(strings.TrimSpace(alias))
	alias = strings.TrimPrefix(alias, "@")
	var u User
	err := s.db.QueryRowContext(ctx, `
SELECT uid, alias, COALESCE(custom_id,''), display_name, COALESCE(avatar,''), COALESCE(bio,''), status,
		        COALESCE(profile_public,1)
		   FROM users WHERE alias = ?`, alias).
		Scan(&u.UID, &u.Alias, &u.CustomID, &u.DisplayName, &u.Avatar, &u.Bio, &u.Status, &u.ProfilePublic)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAliasNotFound
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// ─── 会话 ────────────────────────────────────────────────

// C2CID 生成确定性的单聊会话 ID：小的 uid 在前。
// A→B 和 B→A 必须得到同一个 ID，否则同一段对话会有两个会话。
func C2CID(a, b int64) string {
	if a > b {
		a, b = b, a
	}
	return fmt.Sprintf("c2c_%d_%d", a, b)
}

func (s *Store) EnsureConversation(ctx context.Context, cid string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO conversations(id, kind, seq) VALUES(?, 1, 0)`, cid)
	return err
}

// parseC2CPair 从 c2c_A_B 里解出两个人的 uid，不判断调用者是谁。
// 授权判断交给 AuthorizeConversation，这样"这个 cid 长什么样"和
// "我能碰它吗"是两件事，各自的实现都短。
func parseC2CPair(cid string) (a, b int64, ok bool) {
	parts := strings.Split(cid, "_")
	if len(parts) != 3 || parts[0] != "c2c" {
		return 0, 0, false
	}
	x, err1 := strconv.ParseInt(parts[1], 10, 64)
	y, err2 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil || x <= 0 || y <= 0 {
		return 0, 0, false
	}
	return x, y, true
}

// AuthorizeConversation 是会话级授权的唯一入口。
//
// 历史消息、发送、已读、撤回、WS 拉取都必须先过这一关 —— 之前这些入口
// 只按 cid 查库，等于只要猜对 cid（单聊就是两个 uid，很好猜）就能读写
// 别人的对话。这个函数只读，不改任何状态，所以可以放心在多处重复调用。
//
//	群聊 grp_G   → 必须是 status=0 的当前成员（退群 / 被踢 / 拉黑都不算）
//	单聊 c2c_A_B → uid 必须等于 A 或 B
//
// 其余情况（cid 格式不对、uid 非法、不是参与者）一律 ErrNoAccess。
// 故意不区分"会话不存在"和"你没有权限"，否则又变成探针。
func (s *Store) AuthorizeConversation(ctx ctxT, cid string, uid int64) error {
	if uid <= 0 || cid == "" {
		return ErrNoAccess
	}
	if gid, isGroup := parseGroupCID(cid); isGroup {
		_, ok, err := s.memberRole(ctx, gid, uid)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNoAccess
		}
		return nil
	}
	if a, b, ok := parseC2CPair(cid); ok && (uid == a || uid == b) {
		return nil
	}
	return ErrNoAccess
}

// AuthorizePresence 决定 viewer 能不能查询 target 的在线状态。
//
// 只开两条口子，和契约一一对应：
//
//	互为好友       → friendships 两个方向都是 status=1
//	已绑定的单聊   → c2c 会话存在且真的有过消息（seq>0）
//
// 群成员身份不算：群聊里谁在线不是这个接口要回答的问题。
// 也不给自己开例外 —— 契约写的是"仅允许…的调用者"，自己不在允许清单里。
//
// 返回 (false, nil) 表示"无权"，调用方必须和"用户不存在"共用同一个 403，
// 否则这个接口就成了通讯录探针。
func (s *Store) AuthorizePresence(ctx ctxT, viewer, target int64) (bool, error) {
	if viewer <= 0 || target <= 0 {
		return false, nil
	}
	var allowed bool
	err := s.db.QueryRowContext(ctx, `
SELECT
  (EXISTS (SELECT 1 FROM friendships WHERE uid = ? AND peer_uid = ? AND status = 1)
   AND EXISTS (SELECT 1 FROM friendships WHERE uid = ? AND peer_uid = ? AND status = 1))
  OR EXISTS (SELECT 1 FROM conversations
              WHERE id = ? AND kind = 1 AND seq > 0)`,
		viewer, target, target, viewer, C2CID(viewer, target)).Scan(&allowed)
	return allowed, err
}

// ─── 消息 ────────────────────────────────────────────────

// SendMessage 是核心。三件事必须在一个事务里：
//
//  1. 幂等检查（同一 client_msg_id 只落一条）
//  2. 原子分配 seq（UPDATE ... RETURNING，不能用 MAX+1）
//  3. 写消息
//
// 返回的 isDup=true 表示这是一次重发，调用方应当照常 ack，但不要重复 fanout。
func (s *Store) SendMessage(ctx context.Context, cid string, fromUID int64, fromDevice, clientMsgID string, kind int, content string) (msg *Message, isDup bool, err error) {
	// 0. 先问"你是不是这个会话的人"。
	// 以前这里是：群过 canSpeak，单聊只过黑名单 —— 单聊侧 parsePeer 对
	// 局外人返回 ok=false，代码"没解析出来"就当没事放行了，于是谁都能往
	// 任意 c2c_A_B 里写消息。授权统一走 AuthorizeConversation。
	if err := s.AuthorizeConversation(ctx, cid, fromUID); err != nil {
		return nil, false, err
	}
	// 群还要过发言权限（全员禁言 / 单点禁言）；单聊过黑名单
	if gid, isGroup := parseGroupCID(cid); isGroup {
		if err := s.canSpeak(ctx, gid, fromUID); err != nil {
			return nil, false, err
		}
	} else if peer, ok := parsePeer(cid, fromUID); ok && peer != 0 {
		if blocked, _ := s.IsBlocked(ctx, peer, fromUID); blocked {
			return nil, false, ErrBlocked
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	// 1. 幂等
	var existID, existSeq int64
	e := tx.QueryRowContext(ctx,
		`SELECT id, seq FROM messages WHERE conversation_id = ? AND from_uid = ? AND client_msg_id = ?`,
		cid, fromUID, clientMsgID).Scan(&existID, &existSeq)
	if e == nil {
		var m Message
		_ = tx.QueryRowContext(ctx,
			`SELECT id, conversation_id, seq, from_uid, client_msg_id, kind, content, created_at
			   FROM messages WHERE id = ?`, existID).
			Scan(&m.ID, &m.ConversationID, &m.Seq, &m.FromUID, &m.ClientMsgID, &m.Kind, &m.Content, &m.CreatedAt)
		// 推送要用短码做白名单/展示。必须走这个事务的 tx：
		// 连接池只有 1 条连接，事务开着的时候另开查询会直接把自己锁死。
		var alias, customID, name, avatar string
		_ = tx.QueryRowContext(ctx, `
SELECT COALESCE(alias,''), COALESCE(custom_id,''), COALESCE(display_name,''),
       CASE WHEN COALESCE(profile_public,1) = 1 THEN COALESCE(avatar,'') ELSE '' END
  FROM users WHERE uid = ?`, m.FromUID).Scan(&alias, &customID, &name, &avatar)
		m.FromAlias, m.FromCustomID, m.FromName, m.FromAvatar = alias, customID, name, avatar
		if err := tx.Commit(); err != nil {
			return nil, false, err
		}
		return &m, true, nil
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return nil, false, e
	}

	// 已接受的幂等重试保持原结果，新引用必须来自发送者能读取的附件。
	if kind != 1 {
		ok, err := canReadFile(ctx, tx, extractFileID(content), fromUID)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			return nil, false, ErrNoAccess
		}
	}

	// 2. seq 原子递增
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO conversations(id, kind, seq) VALUES(?, 1, 0)`, cid); err != nil {
		return nil, false, err
	}
	var seq int64
	if err := tx.QueryRowContext(ctx,
		`UPDATE conversations SET seq = seq + 1 WHERE id = ? RETURNING seq`, cid).Scan(&seq); err != nil {
		return nil, false, err
	}

	// 3. 写消息
	now := time.Now().UnixMilli()
	res, err := tx.ExecContext(ctx, `
INSERT INTO messages(conversation_id, seq, from_uid, from_device, client_msg_id, kind, content, created_at)
VALUES(?, ?, ?, ?, ?, ?, ?, ?)`, cid, seq, fromUID, fromDevice, clientMsgID, kind, content, now)
	if err != nil {
		return nil, false, err
	}
	id, _ := res.LastInsertId()
	if err := enqueueMobilePush(ctx, tx, id, fromUID, cid); err != nil {
		return nil, false, err
	}

	if err := tx.Commit(); err != nil {
		return nil, false, err
	}

	// 未读在这里加，不在事务里 —— 它失败不该让消息回滚
	if err := s.bumpUnread(ctx, cid, fromUID, now); err != nil {
		// 未读算错比丢消息轻得多，记日志继续
		_ = err
	}

	// 引用了文件就把引用计数加一，用于将来清理孤立文件
	if fid := extractFileID(content); fid != "" {
		_, _ = s.db.ExecContext(ctx,
			`UPDATE files SET ref_count = ref_count + 1 WHERE id = ?`, fid)
	}

	// 推送 payload 要用发送者短码（白名单、展示都靠它）。
	// 事务已经提交，这时另开查询安全；失败就留空，不影响消息本身。
	// 群聊气泡要显示发送者名字和头像，所以一并查出来带回去 —— 客户端不该为了渲染
	// 一条消息再去请求一次成员列表。
	var fromAlias, fromCustomID, fromName, fromAvatar string
	_ = s.db.QueryRowContext(ctx, `
SELECT COALESCE(alias,''), COALESCE(custom_id,''), COALESCE(display_name,''),
       CASE WHEN COALESCE(profile_public,1) = 1 THEN COALESCE(avatar,'') ELSE '' END
  FROM users WHERE uid = ?`, fromUID).Scan(&fromAlias, &fromCustomID, &fromName, &fromAvatar)

	return &Message{
		ID: id, ConversationID: cid, Seq: seq, FromUID: fromUID,
		FromAlias: fromAlias, FromCustomID: fromCustomID, FromName: fromName, FromAvatar: fromAvatar,
		ClientMsgID: clientMsgID, Kind: kind, Content: content, CreatedAt: now,
	}, false, nil
}

// maxMessagePage 是一次历史消息最多返回多少条。
// after_seq 增量模式一直用 200；分页模式的 limit 也夹在这个数上。
const maxMessagePage = 200

// messageSelect 是历史消息统一的列清单：发送者的短码/名字/头像靠 join users 得来，
// 不落 messages 表。所有取消息的入口都从这里拼 SQL，列顺序变了不会只坏一条路径。
const messageSelect = `
SELECT m.id, m.conversation_id, m.seq, m.from_uid, COALESCE(u.alias,''), COALESCE(u.custom_id,''),
       COALESCE(u.display_name,''),
       CASE WHEN COALESCE(u.profile_public,1) = 1 THEN COALESCE(u.avatar,'') ELSE '' END,
       m.client_msg_id, m.kind, m.content, m.created_at,
       COALESCE(m.status,0), COALESCE(m.recalled_by,0), COALESCE(m.recalled_at,0), m.edited_at
  FROM messages m LEFT JOIN users u ON u.uid = m.from_uid`

// scanMessage 读一行消息，并统一处理撤回脱敏。
// 放在这里而不是各查询里各写一遍：漏一处就等于把撤回过的话又发给了客户端。
func scanMessage(rows interface{ Scan(...any) error }) (Message, error) {
	var m Message
	if err := rows.Scan(&m.ID, &m.ConversationID, &m.Seq, &m.FromUID, &m.FromAlias, &m.FromCustomID,
		&m.FromName, &m.FromAvatar,
		&m.ClientMsgID, &m.Kind, &m.Content, &m.CreatedAt,
		&m.Status, &m.RecalledBy, &m.RecalledAt, &m.EditedAt); err != nil {
		return m, err
	}
	// 已撤回的消息不把原文发出去。库里留着是为了审计，但客户端不该看到。
	if m.Status == 1 {
		m.Content = ""
	}
	return m, nil
}

func (s *Store) MessagesAfter(ctx context.Context, cid string, afterSeq int64, limit int) ([]Message, error) {
	if limit <= 0 || limit > 500 {
		limit = maxMessagePage
	}
	rows, err := s.db.QueryContext(ctx, messageSelect+`
 WHERE m.conversation_id = ? AND m.seq > ? ORDER BY m.seq ASC LIMIT ?`,
		cid, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Message, 0, limit)
	// 累积到预算后让客户端沿末条 seq 继续。首条历史消息保留，以免旧数据卡住游标。
	const pageBudget = 128 << 10
	pageBytes := 0
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		pageBytes += len(m.Content) + len(m.ClientMsgID) + len(m.FromName) + len(m.FromAvatar) + len(m.ConversationID) + 256
		if len(out) > 0 && pageBytes > pageBudget {
			break
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MessagesLatest 返回会话里最新的 limit 条，按 seq 升序。
// hasMore 表示这页之前还有更早的消息（客户端可以继续向前翻）。
func (s *Store) MessagesLatest(ctx context.Context, cid string, limit int) ([]Message, bool, error) {
	return s.messagePage(ctx, cid, 0, false, limit)
}

// MessagesBefore 返回 seq < beforeSeq 的最近 limit 条，按 seq 升序。
// hasMore 表示比这一页更早的地方还有消息。
func (s *Store) MessagesBefore(ctx context.Context, cid string, beforeSeq int64, limit int) ([]Message, bool, error) {
	return s.messagePage(ctx, cid, beforeSeq, true, limit)
}

// messagePageSQL 拼分页查询。单独抽出来是为了让测试能对它跑 EXPLAIN QUERY PLAN，
// 把"走 (conversation_id, seq) 索引、不整表拉取"这件事钉在测试里，
// 而不是只写在注释里等人相信。
func messagePageSQL(bounded bool) string {
	q := messageSelect + `
 WHERE m.conversation_id = ?`
	if bounded {
		q += ` AND m.seq < ?`
	}
	return q + ` ORDER BY m.seq DESC LIMIT ?`
}

// messagePage 是「最新一页 / 向前翻页」共用的实现。
//
// 关键是反向限量：ORDER BY seq DESC LIMIT n 让 sqlite 沿
// idx_msg_seq(conversation_id, seq) 从尾部往前走 n 步就停，代价和会话总长度无关。
// 反过来写（先按升序全取再切最后 n 条）在万条会话上就是一次全表扫描。
// 多取一条只是为了判断 has_more，省掉一次 COUNT(*)。
//
// 拿回来的行是倒序的，最后翻成正序：老客户端全程假定 messages 升序。
func (s *Store) messagePage(ctx context.Context, cid string, beforeSeq int64, bounded bool, limit int) ([]Message, bool, error) {
	if limit <= 0 {
		limit = maxMessagePage
	}
	if limit > maxMessagePage {
		limit = maxMessagePage
	}
	q := messagePageSQL(bounded)
	args := []any{cid}
	if bounded {
		args = append(args, beforeSeq)
	}
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	out := make([]Message, 0, limit+1)
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, false, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	slices.Reverse(out)
	return out, hasMore, nil
}

func (s *Store) MaxSeq(ctx context.Context, cid string) (int64, error) {
	var seq int64
	err := s.db.QueryRowContext(ctx, `SELECT seq FROM conversations WHERE id = ?`, cid).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return seq, err
}

// ListConversations 返回我参与的所有单聊会话，带个性化状态。
//
// 排序规则和服务端无关，由客户端决定（置顶在前、再按时间），
// 这里只按"有消息 + 未隐藏"过滤，把状态一起吐出去。
func (s *Store) ListConversations(ctx ctxT, uid int64) ([]Conversation, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT c.id,
       COALESCE(uc.unread, 0), COALESCE(uc.is_pinned, 0), COALESCE(uc.is_muted, 0),
       COALESCE(uc.last_read_seq, 0)
  FROM conversations c
  LEFT JOIN user_conversations uc
         ON uc.conversation_id = c.id AND uc.uid = ?
 WHERE (
         -- 单聊：有消息才建会话
         (c.id LIKE 'c2c_%'
          AND EXISTS (SELECT 1 FROM messages m WHERE m.conversation_id = c.id))
         -- 群：只要还在群里就显示，哪怕一条消息都没发过
         OR (c.id LIKE 'grp_%'
             AND EXISTS (SELECT 1 FROM group_members gm
                          WHERE gm.group_id = CAST(SUBSTR(c.id, 5) AS INTEGER)
                            AND gm.uid = ? AND gm.status = 0))
       )
 ORDER BY c.id`, uid, uid)
	if err != nil {
		return nil, err
	}

	type row struct {
		cid          string
		unread       int64
		pinned, mute int
		lastRead     int64
	}

	// ⚠️ 必须先读完并显式 Close，再进第二个循环。
	// 这个库是 sql.DB + SetMaxOpenConns(1)，未关闭的 rows 会占住唯一连接，
	// 后面任何一个查询都会失败——而且错误被忽略时表现为「列表空了」，极难排查。
	var raw []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.cid, &r.unread, &r.pinned, &r.mute, &r.lastRead); err != nil {
			rows.Close()
			return nil, err
		}
		if r.pinned == 1 {
			raw = append([]row{r}, raw...) // 置顶提到最前（置顶数量很少，够用）
		} else {
			raw = append(raw, r)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}

	out := make([]Conversation, 0, len(raw))
	for _, r := range raw {
		var c Conversation

		if gid, isGroup := parseGroupCID(r.cid); isGroup {
			// 群：标题用群名；不在群里就跳过
			role, ok, err := s.memberRole(ctx, gid, uid)
			if err != nil || !ok {
				continue
			}
			var name, groupNo, alias, notice, avatar string
			var memberCount int
			if err := s.db.QueryRowContext(ctx,
				`SELECT name, COALESCE(group_no,''), COALESCE(alias,''), COALESCE(notice,''), COALESCE(avatar,''), member_count
				   FROM groups WHERE id = ? AND status = 0`, gid).
				Scan(&name, &groupNo, &alias, &notice, &avatar, &memberCount); err != nil {
				continue
			}
			c = Conversation{
				ID: r.cid, Kind: 2, PeerUID: gid, PeerName: name, PeerAvatar: avatar,
				Unread: r.unread, IsPinned: r.pinned == 1, IsMuted: r.mute == 1,
				LastReadSeq: r.lastRead, MemberCount: memberCount, MyRole: role,
				GroupNo: groupNo, GroupAlias: alias, Notice: notice,
			}
		} else {
			var a, b int64
			if _, err := fmt.Sscanf(r.cid, "c2c_%d_%d", &a, &b); err != nil {
				continue
			}
			if a != uid && b != uid {
				continue
			}
			peer := a
			if a == uid {
				peer = b
			}
			p, err := s.GetUser(ctx, peer)
			if err != nil {
				continue
			}
			avatar := ""
			if p.ProfilePublic {
				avatar = p.Avatar
			}
			c = Conversation{
				ID: r.cid, Kind: 1, PeerUID: peer,
				PeerAlias: p.Alias, PeerCustomID: p.CustomID, PeerName: p.DisplayName, PeerAvatar: avatar,
				Unread: r.unread, IsPinned: r.pinned == 1, IsMuted: r.mute == 1,
				LastReadSeq: r.lastRead,
			}
		}

		_ = s.db.QueryRowContext(ctx,
			`SELECT seq FROM conversations WHERE id = ?`, r.cid).Scan(&c.LastSeq)
		_ = s.db.QueryRowContext(ctx, `
SELECT kind, content, created_at FROM messages
 WHERE conversation_id = ? AND COALESCE(status, 0) = 0
 ORDER BY seq DESC LIMIT 1`, r.cid).
			Scan(&c.LastKind, &c.LastText, &c.LastTime)
		out = append(out, c)
	}
	return out, nil
}

// ─── 管理员：生成密钥 ────────────────────────────────────

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ" // 去掉 I L O U，避免手输混淆

// NewAccessKey 生成形如 LOOM-7X3M-9F2K-4Q8N-2R5V 的密钥（16 字符 = 80 bit 熵）。
func NewAccessKey() string {
	b := make([]byte, 16)
	mustRand(b)
	var sb strings.Builder
	sb.WriteString("LOOM")
	for i, v := range b {
		if i%4 == 0 {
			sb.WriteByte('-')
		}
		sb.WriteByte(crockford[v&31])
	}
	return sb.String()
}

func mustRand(b []byte) {
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand 不可用: " + err.Error())
	}
}

// NewDeviceID 由服务端分配的设备标识。短、可读、足够唯一。
func NewDeviceID() string {
	b := make([]byte, 12)
	mustRand(b)
	out := make([]byte, 14)
	out[0], out[1] = 'd', '_'
	for i, v := range b {
		out[2+i] = crockford[v&31]
	}
	return string(out)
}

func newAlias() string {
	b := make([]byte, 4)
	mustRand(b)
	s := make([]byte, 4)
	for i, v := range b {
		s[i] = "abcdefghijkmnpqrstuvwxyz23456789"[v%32]
	}
	return string(s)
}

// CreateAccessKey 由管理员调用。返回明文密钥 —— 只此一次，之后库里只有 hash。
func (s *Store) CreateAccessKey(ctx context.Context, displayName string) (key, alias string, uid int64, err error) {
	for attempt := 0; attempt < 8; attempt++ {
		key = NewAccessKey()
		alias = newAlias()
		// 4 位 alias 和自定义 ID 共用一套字符集：新 alias 不能撞上
		// 已领取的 ID，也不能撞上 90 天内保留的旧 ID，否则寻址会分叉。
		var n int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM users WHERE custom_id = ?`, alias).Scan(&n); err != nil {
			return "", "", 0, err
		}
		if n > 0 {
			continue
		}
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM user_id_history WHERE custom_id = ? AND expires_at > ?`,
			alias, nowMs()).Scan(&n); err != nil {
			return "", "", 0, err
		}
		if n > 0 {
			continue
		}
		now := time.Now().UnixMilli()
		res, e := s.db.ExecContext(ctx, `
INSERT INTO users(key_hash, alias, display_name, status, created_at)
VALUES(?, ?, ?, 0, ?)`, hashKey(key), alias, displayName, now)
		if e != nil {
			if strings.Contains(e.Error(), "UNIQUE") {
				continue // alias 撞了，重试
			}
			return "", "", 0, e
		}
		uid, _ = res.LastInsertId()
		return key, alias, uid, nil
	}
	return "", "", 0, errors.New("生成别名失败，请重试")
}

// ─── 移除访问密钥 ────────────────────────────────────────
//
// 撤销语义（管理台按钮 / CLI -revoke 共用）：
// 旧密钥不能登录、已签发 token 全部作废、在线长连接断开；
// UID、群关系、历史消息、附件全部保留。
//
// 靠三把开关：key_hash 换占位值、session_epoch + 1、登录记录收尾 + 设备行删除。
// 不新造表：users 上现有的 key_hash / status / session_epoch 够用。

// removedKeyPrefix 是"访问密钥已移除"的占位前缀。
//
// 真实 key_hash 是 hashKey 的输出：64 位小写十六进制，永远不含冒号。
// 所以带冒号的占位值不可能和任何登录密钥的 hash 撞上 —— 既无法由旧密钥推导，
// 也不会被误当成有效凭据。uid 编在里面保证每账号唯一，满足 NOT NULL UNIQUE。
const removedKeyPrefix = "revoked:"

func isRemovedKeyHash(hash string) bool {
	return strings.HasPrefix(hash, removedKeyPrefix)
}

func newRemovedKeyHash(uid int64) string {
	b := make([]byte, 16)
	mustRand(b)
	return fmt.Sprintf("%s%d:%s", removedKeyPrefix, uid, hex.EncodeToString(b))
}

// RemoveAccessKey 移除某个别名的访问密钥。返回目标账号，供审计日志和响应使用。
//
// 四件事在同一个事务里完成，要么全成要么全不成：
//  1. key_hash 换成每账号唯一、不可推导的占位值
//  2. status = 2（吊销），登录入口不再放行
//  3. session_epoch + 1：所有已签发 token 立刻作废
//  4. 在线登录记录收尾、设备行删除：长连接不再通过 sessionAlive
//
// 错误语义要能分辨：ErrAliasNotFound（没这个人）、
// ErrAccessKeyRemoved（已经移除过，不是 500）。
func (s *Store) RemoveAccessKey(ctx ctxT, alias string) (*User, error) {
	alias = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(alias), "@"))
	if alias == "" {
		return nil, ErrAliasNotFound
	}
	var uid int64
	if err := s.db.QueryRowContext(ctx, `SELECT uid FROM users WHERE alias = ?`, alias).Scan(&uid); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAliasNotFound
	} else if err != nil {
		return nil, err
	}
	return s.RemoveAccessKeyByUID(ctx, uid)
}

// RemoveAccessKeyByUID 按稳定的内部 UID 移除访问密钥，避免管理操作依赖旧短码。
func (s *Store) RemoveAccessKeyByUID(ctx ctxT, uid int64) (*User, error) {
	if uid <= 0 {
		return nil, ErrAliasNotFound
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		u       User
		keyHash string
	)
	err = tx.QueryRowContext(ctx, `
SELECT uid, alias, COALESCE(custom_id,''), display_name, status, key_hash FROM users WHERE uid = ?`, uid).
		Scan(&u.UID, &u.Alias, &u.CustomID, &u.DisplayName, &u.Status, &keyHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAliasNotFound
	}
	if err != nil {
		return nil, err
	}
	// 占位值在，就说明这个账号已经走过新语义的移除。
	//
	// 只看 status 不够：老版本 -revoke 只把 status 置 2，key_hash 还是真的。
	// 那种老库行仍然要允许"补做一次"——否则它的旧 token 会一直活到过期。
	if isRemovedKeyHash(keyHash) {
		return nil, ErrAccessKeyRemoved
	}

	res, err := tx.ExecContext(ctx, `
UPDATE users
   SET key_hash = ?, status = 2, session_epoch = session_epoch + 1
 WHERE uid = ?`, newRemovedKeyHash(u.UID), u.UID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, ErrAliasNotFound
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE login_records SET state = ?, logout_at = ?, reason = ?
 WHERE uid = ? AND state = ?`,
		LoginStateOffline, nowMs(), "访问密钥已被管理员移除", u.UID, LoginStateOnline); err != nil {
		return nil, err
	}
	// 设备行不属于"账户历史"，它是登录态。删掉槽位才真正释放；
	// 历史仍留在 login_records 里（带 device_id 快照）。
	if _, err := tx.ExecContext(ctx, `DELETE FROM devices WHERE uid = ?`, u.UID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	u.Status = 2
	return &u, nil
}

// RevokeKey 保留旧签名，内部走 RemoveAccessKey。
// 不允许再有第二条"只改 status"的撤销路径。
func (s *Store) RevokeKey(ctx context.Context, alias string) error {
	_, err := s.RemoveAccessKey(ctx, alias)
	return err
}

// UnbindDevice 让管理员可以解绑，用户换设备时用。
