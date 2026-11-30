package main

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// ─── 自定义账号 ID ───────────────────────────────────────
//
// 旧的 4 位 alias 是签发密钥时随机给的，只能当兼容寻址用。
// 这里加的 custom_id 是用户自己选的公开 ID：唯一、不区分大小写、
// 可修改（30 天冷却），旧 ID 保留 90 天仍能解析到原 uid。
//
// custom_id 只是身份资料，**不能**参与登录校验。密钥仍是唯一凭证。

const (
	customIDMinLen   = 3
	customIDMaxLen   = 24
	customIDCooldown = 30 * 24 * time.Hour
	customIDRetain   = 90 * 24 * time.Hour
)

var (
	ErrIDInvalid  = errors.New("账号 ID 需要 3~24 个英文字母、数字、下划线或连字符")
	ErrIDReserved = errors.New("这个账号 ID 是保留词")
	ErrIDTaken    = errors.New("这个账号 ID 已经被占用")
	ErrIDCooldown = errors.New("账号 ID 修改有 30 天冷却期")
	// 切换后旧 alias 和旧 ID history 都不再解析；公开入口统一回这个错误，
	// 让客户端能明确提示“升级/使用账号 ID”，而不是普通的“找不到”。
	ErrLegacyAliasDisabled = errors.New("旧短码已停用，请使用账号 ID")
)

var reservedCustomIDs = map[string]bool{
	"admin": true, "administrator": true, "support": true, "system": true,
	"loom": true, "official": true, "root": true, "moderator": true,
	"staff": true, "service": true, "bot": true, "help": true,
	"security": true, "api": true, "null": true, "undefined": true,
	"me": true, "self": true,
}

// NormalizeCustomID 把输入规范成小写并校验格式。
// 大小写只影响输入，不影响唯一性：Alice 和 alice 是同一个 ID。
func NormalizeCustomID(raw string) (string, error) {
	id := strings.ToLower(strings.TrimSpace(raw))
	id = strings.TrimPrefix(id, "@")
	if len(id) < customIDMinLen || len(id) > customIDMaxLen {
		return "", ErrIDInvalid
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '_' || r == '-':
		default:
			return "", ErrIDInvalid
		}
	}
	if reservedCustomIDs[id] {
		return "", ErrIDReserved
	}
	return id, nil
}

// CheckCustomID 只做可用性检查，不写库。冲突时不透露占用者是谁。
// 自己当前的 ID 视为可用（重复提交同一个值是幂等的）。
func (s *Store) CheckCustomID(ctx context.Context, uid int64, raw string) (string, error) {
	id, err := NormalizeCustomID(raw)
	if err != nil {
		return "", err
	}
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE custom_id = ? AND uid <> ?`, id, uid).Scan(&n); err != nil {
		return "", err
	}
	if n > 0 {
		return "", ErrIDTaken
	}
	// 90 天内被释放的旧 ID 也不能被别人抢，否则原主人点旧引用会指错人。
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM user_id_history WHERE custom_id = ? AND expires_at > ?`,
		id, nowMs()).Scan(&n); err != nil {
		return "", err
	}
	if n > 0 {
		return "", ErrIDTaken
	}
	// 别把别人的旧 alias 抢成新 ID：兼容期两个名字都要能解析。
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE alias = ? AND uid <> ?`, id, uid).Scan(&n); err != nil {
		return "", err
	}
	if n > 0 {
		return "", ErrIDTaken
	}
	return id, nil
}

// SetCustomID 领取或修改账号 ID。
//
// 首次领取没有冷却；之后每 30 天最多改一次。旧 ID 写进历史表，
// 90 天内仍能解析到同一个 uid，且不能被别人注册。
func (s *Store) SetCustomID(ctx context.Context, uid int64, raw string) (*User, error) {
	id, err := NormalizeCustomID(raw)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var current string
	var changedAt int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(custom_id,''), COALESCE(custom_id_changed_at,0) FROM users WHERE uid = ?`,
		uid).Scan(&current, &changedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrAliasNotFound
		}
		return nil, err
	}
	if current == id {
		// 这个库只有一条连接：先把事务放掉再查，否则自己锁死自己。
		_ = tx.Rollback()
		return s.GetUser(ctx, uid)
	}
	now := nowMs()
	if current != "" && changedAt > 0 && now-changedAt < customIDCooldown.Milliseconds() {
		return nil, ErrIDCooldown
	}

	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE custom_id = ? AND uid <> ?`, id, uid).Scan(&n); err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, ErrIDTaken
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM user_id_history WHERE custom_id = ? AND expires_at > ?`, id, now).Scan(&n); err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, ErrIDTaken
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE alias = ? AND uid <> ?`, id, uid).Scan(&n); err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, ErrIDTaken
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET custom_id = ?, custom_id_changed_at = ? WHERE uid = ?`,
		id, now, uid); err != nil {
		if isUniqueViolation(err) {
			// 并发抢注：唯一索引只放一个进来。
			return nil, ErrIDTaken
		}
		return nil, err
	}
	if current != "" {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO user_id_history(custom_id, uid, retired_at, expires_at) VALUES(?,?,?,?)`,
			current, uid, now, now+customIDRetain.Milliseconds()); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetUser(ctx, uid)
}

// ResolveIdentifier 按公开账号名找人：先 custom_id，再 90 天内的旧 ID，
// 最后退回旧 alias。兼容期三种写法都要能落到同一个 uid。
func (s *Store) ResolveIdentifier(ctx context.Context, raw string) (*User, error) {
	id := strings.ToLower(strings.TrimSpace(raw))
	id = strings.TrimPrefix(id, "@")
	if id == "" {
		return nil, ErrAliasNotFound
	}

	var uid int64
	err := s.db.QueryRowContext(ctx,
		`SELECT uid FROM users WHERE custom_id = ?`, id).Scan(&uid)
	if err == nil {
		return s.GetUser(ctx, uid)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	// 切换后连旧 ID history 也不解析，否则关了一半。
	if s.legacyAliasDisabledNow() {
		return nil, ErrLegacyAliasDisabled
	}

	err = s.db.QueryRowContext(ctx,
		`SELECT uid FROM user_id_history WHERE custom_id = ? AND expires_at > ?
		  ORDER BY retired_at DESC LIMIT 1`, id, nowMs()).Scan(&uid)
	if err == nil {
		return s.GetUser(ctx, uid)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return s.ResolveAlias(ctx, id)
}

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unique constraint")
}
