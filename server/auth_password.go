package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// ─── 认证模式 ─────────────────────────────────────────────
//
// 认证模式存在 server_settings 里，由 CLI 原子写入、服务端重启后加载。
// 和 legacy_alias_disabled 一样：数据库是最终来源，不依赖环境变量悄悄反转。
//
//   - legacy：只有旧 Access Key 能登录（老安装默认值）。
//   - dual：旧 Key 与 custom_id + 密码并存（迁移期）。
//   - custom_id：旧 Key 登录被拒并返回升级提示，只有 custom_id + 密码能登录。

const (
	authModeKey      = "auth_mode"
	authModeLegacy   = "legacy"
	authModeDual     = "dual"
	authModeCustomID = "custom_id"
)

var ErrUnknownAuthMode = errors.New("认证模式无效")

func (s *Store) loadAuthMode(ctx context.Context) error {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, authModeKey).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		s.authMode = authModeLegacy
		return nil
	} else if err != nil {
		return err
	}
	switch v {
	case authModeLegacy, authModeDual, authModeCustomID:
		s.authMode = v
	default:
		return fmt.Errorf("%w：%q", ErrUnknownAuthMode, v)
	}
	return nil
}

// AuthMode 返回当前认证模式。
func (s *Store) AuthMode() string { return s.authMode }

// SetAuthMode 原子更新认证模式并同步内存。
func (s *Store) SetAuthMode(ctx context.Context, mode string) error {
	switch mode {
	case authModeLegacy, authModeDual, authModeCustomID:
	default:
		return ErrUnknownAuthMode
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO server_settings(key, value) VALUES(?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		authModeKey, mode); err != nil {
		return err
	}
	if mode == authModeCustomID {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET session_epoch = session_epoch + 1`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE login_records SET state = 2, logout_at = ?, reason = '认证模式切换' WHERE state = 1`, nowMs()); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.authMode = mode
	return nil
}

// authModeAllowsKeyLogin 旧 Access Key 是否还能登录（cutover 后关闭）。
func (s *Store) authModeAllowsKeyLogin() bool { return s.authMode != authModeCustomID }

// ─── 错误 ─────────────────────────────────────────────────

var (
	// ErrLoginFailed 是「ID 不存在 / 密码错误」的通用外部错误，不区分。
	ErrLoginFailed = errors.New("账号或密码错误")
	// ErrPasswordNotSet 表示账号存在但没有登录凭证（待设置密码/激活）。
	ErrPasswordNotSet = errors.New("该账号尚未设置登录密码")
	// ErrAuthActionInvalid 表示激活/重置 token 无效或已过期。
	ErrAuthActionInvalid = errors.New("激活码无效或已过期")
	// ErrPasswordRequired 表示设置密码时缺少必要参数。
	ErrPasswordRequired = errors.New("密码不能为空")
	// ErrOldPasswordWrong 修改密码时旧密码校验失败。
	ErrOldPasswordWrong = errors.New("旧密码不正确")
	// ErrKeyLoginDisabled 表示旧 Key 登录已被停用（cutover 后）。
	ErrKeyLoginDisabled = errors.New("旧密钥登录已停用，请使用账号 ID + 密码登录")
)

// ─── 共享登录收尾（设备绑定 + 纪元 + 登录记录）──────────────
//
// 由 LoginByKey 和 LoginByPassword 共用：到这里用户身份已经确认，
// 剩下的是「把这次登录落到设备/会话/登录记录上」。

func (s *Store) completeLogin(ctx ctxT, u *User, deviceFP, deviceName, deviceClass, platform, ip, userAgent string) (*User, string, int64, error) {
	now := nowMs()

	var curID, curFP, curName, curPlat string
	err := s.db.QueryRowContext(ctx,
		`SELECT device_id, device_fp, COALESCE(device_name,''), COALESCE(platform,'')
		   FROM devices WHERE uid = ? AND device_class = ? ORDER BY id DESC LIMIT 1`,
		u.UID, deviceClass).
		Scan(&curID, &curFP, &curName, &curPlat)
	hasDevice := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, "", 0, err
	}

	deviceID := curID
	switch {
	case !hasDevice:
		deviceID = NewDeviceID()
		if _, err := s.db.ExecContext(ctx, `
INSERT INTO devices(uid, device_id, device_fp, device_name, device_class, platform, created_at, last_seen)
VALUES(?,?,?,?,?,?,?,?)`, u.UID, deviceID, deviceFP, deviceName, deviceClass, platform, now, now); err != nil {
			return nil, "", 0, err
		}
	case curFP == deviceFP:
		if err := s.closeOpenLoginsOfClass(ctx, u.UID, deviceClass, "同设备重新登录"); err != nil {
			return nil, "", 0, err
		}
		if _, err := s.db.ExecContext(ctx, `
UPDATE devices SET device_name = ?, platform = ?, last_seen = ? WHERE uid = ? AND device_id = ?`,
			deviceName, platform, now, u.UID, deviceID); err != nil {
			return nil, "", 0, err
		}
	default:
		if err := s.closeOpenLoginsOfClass(ctx, u.UID, deviceClass, "被同类别的另一台设备接管"); err != nil {
			return nil, "", 0, err
		}
		if _, err := s.db.ExecContext(ctx,
			`DELETE FROM devices WHERE uid = ? AND device_class = ?`, u.UID, deviceClass); err != nil {
			return nil, "", 0, err
		}
		deviceID = NewDeviceID()
		if _, err := s.db.ExecContext(ctx, `
INSERT INTO devices(uid, device_id, device_fp, device_name, device_class, platform, created_at, last_seen)
VALUES(?,?,?,?,?,?,?,?)`, u.UID, deviceID, deviceFP, deviceName, deviceClass, platform, now, now); err != nil {
			return nil, "", 0, err
		}
	}

	if u.Status == 0 {
		_, _ = s.db.ExecContext(ctx, `UPDATE users SET status = 1 WHERE uid = ?`, u.UID)
		u.Status = 1
	}

	epoch, err := s.sessionEpoch(ctx, u.UID)
	if err != nil {
		return nil, "", 0, err
	}
	_, _ = s.db.ExecContext(ctx,
		`UPDATE users SET last_login_at = ?, last_login_ip = ? WHERE uid = ?`, now, ip, u.UID)

	if _, err := s.addLoginRecord(ctx, u.UID, deviceID, deviceFP, deviceName, deviceClass, platform, ip, userAgent); err != nil {
		return nil, "", 0, err
	}

	uu, _, err := s.fillUserDevices(ctx, u, deviceID)
	if err != nil {
		return nil, "", 0, err
	}
	return uu, deviceID, epoch, nil
}

// ─── custom_id + 密码登录 ─────────────────────────────────

// LoginByPassword 用 custom_id + 密码认证，然后走和 key 登录完全相同的
// 设备绑定 / 纪元 / 登录记录收尾。未知 ID 和密码错误都返回 ErrLoginFailed，
// 不区分；只有「账号存在但没设密码」才单独返回 ErrPasswordNotSet。
func (s *Store) LoginByPassword(ctx ctxT, customID, password, clientDeviceID, deviceFP, deviceName, deviceClass, platform, ip, userAgent string) (*User, string, int64, error) {
	if deviceFP == "" {
		return nil, "", 0, errors.New("缺少设备指纹")
	}
	id, err := NormalizeCustomID(customID)
	if err != nil {
		return nil, "", 0, ErrLoginFailed
	}

	var u User
	err = s.db.QueryRowContext(ctx,
		`SELECT uid, alias, COALESCE(custom_id,''), display_name, status, created_at
		   FROM users WHERE custom_id = ?`, id).
		Scan(&u.UID, &u.Alias, &u.CustomID, &u.DisplayName, &u.Status, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", 0, ErrLoginFailed
	}
	if err != nil {
		return nil, "", 0, err
	}
	if u.Status == 2 {
		return nil, "", 0, ErrKeyRevoked
	}

	// 校验密码。没有凭证 = 还没设置密码（迁移中），给明确但不泄密的提示。
	var ph string
	err = s.db.QueryRowContext(ctx,
		`SELECT password_hash FROM user_credentials WHERE uid = ?`, u.UID).Scan(&ph)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", 0, ErrPasswordNotSet
	}
	if err != nil {
		return nil, "", 0, err
	}
	if !verifyPassword(password, ph) {
		return nil, "", 0, ErrLoginFailed
	}

	if _, banned, err := s.isIPBanned(ctx, u.UID, ip); err != nil {
		return nil, "", 0, err
	} else if banned {
		return nil, "", 0, ErrLoginBanned
	}

	return s.completeLogin(ctx, &u, deviceFP, deviceName, deviceClass, platform, ip, userAgent)
}

// ─── 密码设置 / 修改 ──────────────────────────────────────

// SetPassword 给 uid 设置（或修改）密码。
// oldPassword 非空时先校验旧密码（修改密码用）；首次设置传空即可。
func (s *Store) SetPassword(ctx ctxT, uid int64, password, oldPassword string) error {
	if password == "" {
		return ErrPasswordRequired
	}
	if len(password) < 8 || len(password) > 72 {
		return errors.New("密码长度需要在 8~72 字符之间")
	}
	now := nowMs()
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existing string
	err = tx.QueryRowContext(ctx,
		`SELECT password_hash FROM user_credentials WHERE uid = ?`, uid).Scan(&existing)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// 首次设置：oldPassword 必须为空。
		if oldPassword != "" {
			return ErrOldPasswordWrong
		}
		_, err = tx.ExecContext(ctx, `
INSERT INTO user_credentials(uid, password_hash, created_at, changed_at, reset_required)
VALUES(?,?,?,?,0)`, uid, hash, now, now)
	case err != nil:
		return err
	default:
		// 修改密码：若已有密码，必须校验旧密码。
		if !verifyPassword(oldPassword, existing) {
			return ErrOldPasswordWrong
		}
		_, err = tx.ExecContext(ctx, `
UPDATE user_credentials SET password_hash = ?, changed_at = ?, reset_required = 0 WHERE uid = ?`,
			hash, now, uid)
	}
	if err != nil {
		return err
	}
	// 密码改了，推高纪元让所有旧 token 作废，强制重新登录。
	res, err := tx.ExecContext(ctx, `UPDATE users SET session_epoch = session_epoch + 1 WHERE uid = ?`, uid)
	if err != nil {
		return err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

// HasCredential 返回账号是否已设置密码。
func (s *Store) HasCredential(ctx context.Context, uid int64) bool {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM user_credentials WHERE uid = ?`, uid).Scan(&n)
	return err == nil && n > 0
}

// ─── 管理员建号（必填唯一 custom_id）───────────────────────

// CreateUserWithID 创建 pending 账号（无密码、无永久 Access Key），
// 返回 uid 与一次性激活 token。旧 key_hash 用不可推导的占位值，永不返回 key。
func (s *Store) CreateUserWithID(ctx context.Context, customID, displayName string) (uid int64, activation string, err error) {
	id, err := NormalizeCustomID(customID)
	if err != nil {
		return 0, "", err
	}
	if _, err := s.CheckCustomID(ctx, 0, id); err != nil {
		return 0, "", err
	}
	if displayName == "" {
		displayName = id
	}
	now := nowMs()
	// key_hash 需要一个 NOT NULL UNIQUE 的不可推导占位；alias 也仍是唯一列。
	key := NewAccessKey()
	alias := newAlias()
	token := newAuthToken()
	tokenHash := sha256.Sum256([]byte(token))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, "", err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `
INSERT INTO users(key_hash, alias, display_name, status, created_at, custom_id)
VALUES(?,?,?,0,?,?)`, hashKey(key), alias, displayName, now, id)
	if err != nil {
		if isUniqueViolation(err) {
			return 0, "", ErrIDTaken
		}
		return 0, "", err
	}
	uid, err = res.LastInsertId()
	if err != nil {
		return 0, "", err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO auth_actions(uid, token_hash, kind, expires_at) VALUES(?,?,?,?)`, uid, hex.EncodeToString(tokenHash[:]), "activate", now+24*60*60*1000)
	if err != nil {
		return 0, "", err
	}
	if err = tx.Commit(); err != nil {
		return 0, "", err
	}
	return uid, token, nil
}

// ─── 一次性激活 / 重置 ────────────────────────────────────

// IssueAuthAction 生成一次性 token（只存 hash），返回明文给管理员转交用户。
func (s *Store) IssueAuthAction(ctx context.Context, uid int64, kind string) (string, error) {
	if kind != "activate" && kind != "reset" {
		return "", errors.New("认证操作类型无效")
	}
	token := newAuthToken()
	hash := sha256.Sum256([]byte(token))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE uid = ?`, uid).Scan(&exists); err != nil {
		return "", err
	}
	if exists != 1 {
		return "", sql.ErrNoRows
	}
	if _, err := tx.ExecContext(ctx, `UPDATE auth_actions SET used_at = ? WHERE uid = ? AND kind = ? AND used_at = 0`, nowMs(), uid, kind); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO auth_actions(uid, token_hash, kind, expires_at) VALUES(?,?,?,?)`, uid, hex.EncodeToString(hash[:]), kind, nowMs()+24*60*60*1000); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return token, nil
}

// CompleteAuthActionPassword 消耗激活/重置 token 并设置密码，作为一个事务提交。
func (s *Store) CompleteAuthActionPassword(ctx context.Context, token, password string) error {
	if password == "" {
		return ErrPasswordRequired
	}
	if len(password) < 8 || len(password) > 72 {
		return errors.New("密码长度需要在 8~72 字符之间")
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	tokenHash := sha256.Sum256([]byte(token))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := nowMs()
	var uid int64
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM auth_actions WHERE token_hash = ? AND kind IN ('activate','reset') AND used_at = 0 AND expires_at >= ?`, hex.EncodeToString(tokenHash[:]), now).Scan(&uid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAuthActionInvalid
		}
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE auth_actions SET used_at = ? WHERE token_hash = ? AND used_at = 0 AND expires_at >= ?`, now, hex.EncodeToString(tokenHash[:]), now)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrAuthActionInvalid
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO user_credentials(uid,password_hash,created_at,changed_at,reset_required) VALUES(?,?,?,?,0) ON CONFLICT(uid) DO UPDATE SET password_hash=excluded.password_hash, changed_at=excluded.changed_at, reset_required=0`, uid, hash, now, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET session_epoch = session_epoch + 1 WHERE uid = ?`, uid); err != nil {
		return err
	}
	return tx.Commit()
}

// ConsumeAuthAction 校验并消耗一次性 token，返回 uid。
func (s *Store) ConsumeAuthAction(ctx context.Context, token, kind string) (int64, error) {
	hash := sha256.Sum256([]byte(token))
	var uid int64
	var expiresAt, usedAt int64
	err := s.db.QueryRowContext(ctx, `
SELECT uid, expires_at, used_at FROM auth_actions WHERE token_hash = ? AND kind = ?`,
		hex.EncodeToString(hash[:]), kind).Scan(&uid, &expiresAt, &usedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrAuthActionInvalid
	}
	if err != nil {
		return 0, err
	}
	if usedAt != 0 || expiresAt < nowMs() {
		return 0, ErrAuthActionInvalid
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE auth_actions SET used_at = ? WHERE token_hash = ? AND kind = ? AND used_at = 0 AND expires_at >= ?`,
		nowMs(), hex.EncodeToString(hash[:]), kind, nowMs())
	if err != nil {
		return 0, err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if changed != 1 {
		return 0, ErrAuthActionInvalid
	}
	return uid, nil
}

func newAuthToken() string {
	b := make([]byte, 24)
	mustRand(b)
	return hex.EncodeToString(b)
}

// ─── 迁移 dry-run ────────────────────────────────────────

// AuthCutoverReport 是认证切换预检的脱敏结果。
type AuthCutoverReport struct {
	Total          int      `json:"total"`
	MissingID      int      `json:"missing_custom_id"`
	MissingCred    int      `json:"missing_credential"`
	HasCred        int      `json:"has_credential"`
	Conflicts      []string `json:"conflicts"`
	ActiveSessions int      `json:"active_sessions_to_revoke"`
}

// PreflightAuthCutover 只读预检：缺 custom_id、缺凭证、非法/重复 ID、仍在用旧登录的设备。
func (s *Store) PreflightAuthCutover(ctx context.Context) (AuthCutoverReport, error) {
	report := AuthCutoverReport{}
	rows, err := s.db.QueryContext(ctx, `
SELECT u.uid, COALESCE(u.custom_id,''), u.alias,
       (SELECT COUNT(*) FROM user_credentials c WHERE c.uid = u.uid)
  FROM users u ORDER BY u.uid`)
	if err != nil {
		return report, err
	}
	defer rows.Close()

	seenID := map[string]int64{}
	for rows.Next() {
		var uid int64
		var customID, alias string
		var cred int
		if err := rows.Scan(&uid, &customID, &alias, &cred); err != nil {
			return report, err
		}
		report.Total++
		if cred == 0 {
			report.MissingCred++
		} else {
			report.HasCred++
		}
		if customID == "" {
			report.MissingID++
			continue
		}
		normalized, err := NormalizeCustomID(customID)
		if err != nil {
			report.Conflicts = append(report.Conflicts,
				fmt.Sprintf("uid %d: 账号 ID %q 不合法", uid, customID))
		} else if normalized != customID {
			report.Conflicts = append(report.Conflicts,
				fmt.Sprintf("uid %d: 账号 ID %q 未规范化（应为 %q）", uid, customID, normalized))
		}
		if prev, ok := seenID[customID]; ok && prev != uid {
			report.Conflicts = append(report.Conflicts,
				fmt.Sprintf("账号 ID %q 被 %d 和 %d 同时占用", customID, prev, uid))
		}
		seenID[customID] = uid
	}
	if err := rows.Err(); err != nil {
		return report, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM login_records WHERE state = 1`).Scan(&report.ActiveSessions); err != nil {
		return report, err
	}
	return report, nil
}

// RunAuthCutover 是 CLI 的入口：打印迁移预检；非 dry-run 时原子写入认证模式。
func RunAuthCutover(ctx context.Context, store *Store, mode string, dryRun bool, out io.Writer) error {
	report, err := store.PreflightAuthCutover(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "账号总数：%d\n缺账号 ID：%d\n缺登录凭证：%d\n已设凭证：%d\n切换时将注销的在线会话：%d\n",
		report.Total, report.MissingID, report.MissingCred, report.HasCred, report.ActiveSessions)
	for _, c := range report.Conflicts {
		fmt.Fprintf(out, "  - %s\n", c)
	}
	if dryRun {
		fmt.Fprintln(out, "dry-run：未写入认证模式。")
		return nil
	}
	if mode == authModeCustomID && (report.MissingID > 0 || report.MissingCred > 0 || len(report.Conflicts) > 0) {
		return fmt.Errorf("拒绝切换到 custom_id：预检发现缺 ID %d、缺凭证 %d、冲突 %d；先完成账号迁移", report.MissingID, report.MissingCred, len(report.Conflicts))
	}
	if err := store.SetAuthMode(ctx, mode); err != nil {
		return err
	}
	fmt.Fprintf(out, "认证模式已设为 %s。重启服务端后生效。\n", mode)
	return nil
}
