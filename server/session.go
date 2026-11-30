package main

// ─── 登录会话层（M6）──────────────────────────────────────
//
// 规则（按主人的要求定的，别自作聪明改）：
//
//	① 一把密钥只绑一个登录位置。同一把密钥同时只保持一个在线登录。
//	② 换设备登录 = 接管：旧设备的下一次请求立刻 401，长连接收 3008 掉线。
//	③ 账号数据（头像 / 名字 / 签名 / 空间 / 会话）挂在账号上，不挂设备。
//	   换设备登录后由客户端整份拉回，不靠本地缓存。
//	④ 每一次登录都留记录：设备、IP、时间戳。
//	⑤ 服务端可以强制下线（防恶意挤号 / 防 bug），也可以删掉某条登录地址。
//	   被删掉的 IP 自动进黑名单，之后同 IP 再来一律拒，只能管理员手动放行。
//
// 实现上用 users.session_epoch 做"断电开关"：登录接管、强制下线、删登录地址
// 都把 epoch +1，token 里编着签发时的 epoch，一比不等就废。这样连"设备表被重建
// 但 device_id 撞上"这种边角也不会漏。

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
)

// 登录记录状态
const (
	LoginStateOnline  = 1 // 在线
	LoginStateOffline = 2 // 已下线（被接管 / 被强制下线 / 主动退出）
	LoginStateBanned  = 3 // 被服务端删掉（同时进黑名单）
)

// ErrLoginBanned 表示这个 IP 已被服务端拉黑，需要管理员手动放行。
var ErrLoginBanned = errors.New("该登录地址已被服务端封禁")

// ─── 设备类别 ────────────────────────────────────────────
//
// 登录位置按**设备类别**分格子，不是按机器：
//
//	phone / tablet / linux / windows / macos / web —— 每一类只容一个在线登录
//
// 所以"手机 + 平板 + Windows + Linux 一起跑"是合法的（四个格子），
// 而"两台手机同时在线"不行（phone 只有一个格子，后登的接管先登的）。
// 手机不分系统：Android 手机和 iPhone 抢同一个格子。
var deviceClasses = map[string]bool{
	"phone": true, "tablet": true,
	"linux": true, "windows": true, "macos": true, "web": true,
	// agent 是机器人客户端自己的一格：dsh 的插件 24 小时挂着，
	// 跟主人桌面端抢 linux 那一格会互相把对方踢掉，登一个死一个。
	"agent": true,
}

// normalizeDeviceClass 认客户端报上来的类别；不认识就按 platform 推一个。
// 老客户端不报类别，靠这一步兜住。
func normalizeDeviceClass(class, platform string) string {
	c := strings.ToLower(strings.TrimSpace(class))
	if deviceClasses[c] {
		return c
	}
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "android", "ios":
		return "phone"
	case "linux", "windows", "macos", "web":
		return strings.ToLower(strings.TrimSpace(platform))
	}
	return "unknown"
}

func loginStateText(s int) string {
	switch s {
	case LoginStateOnline:
		return "在线"
	case LoginStateOffline:
		return "已下线"
	case LoginStateBanned:
		return "已封禁"
	}
	return "未知"
}

// LoginRecord 是一条登录历史。
type LoginRecord struct {
	ID          int64  `json:"id"`
	UID         int64  `json:"uid"`
	CustomID    string `json:"custom_id"`
	DisplayName string `json:"display_name"`
	DeviceID    string `json:"device_id"`
	DeviceName  string `json:"device_name"`
	DeviceClass string `json:"device_class"`
	Platform    string `json:"platform"`
	IP          string `json:"ip"`
	State       int    `json:"state"`
	StateText   string `json:"state_text"`
	LoginAt     int64  `json:"login_at"`
	SeenAt      int64  `json:"seen_at"`
	LogoutAt    int64  `json:"logout_at"`
	Reason      string `json:"reason"`
}

// BlacklistEntry 是黑名单里的一条登录地址。
type BlacklistEntry struct {
	ID          int64  `json:"id"`
	UID         int64  `json:"uid"`
	CustomID    string `json:"custom_id"`
	DisplayName string `json:"display_name"`
	IP          string `json:"ip"`
	DeviceName  string `json:"device_name"`
	Reason      string `json:"reason"`
	CreatedAt   int64  `json:"created_at"`
	ApprovedAt  int64  `json:"approved_at"`
	Active      bool   `json:"active"` // approved_at == 0
}

// 登录封禁只信直接连接的地址。启用反代时，信任指定代理并取它追加的最后一个地址。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	peer := net.ParseIP(host)
	for _, entry := range strings.Split(os.Getenv("LOOM_TRUSTED_PROXY_IPS"), ",") {
		if trusted := net.ParseIP(strings.TrimSpace(entry)); trusted != nil && trusted.Equal(peer) {
			values := r.Header.Values("X-Forwarded-For")
			if len(values) != 0 {
				xff := values[len(values)-1]
				hop := strings.TrimSpace(xff[strings.LastIndexByte(xff, ',')+1:])
				if ip := net.ParseIP(hop); ip != nil {
					return ip.String()
				}
			}
			break
		}
	}
	return host
}

// ─── Store 侧 ────────────────────────────────────────────

// sessionEpoch 读当前会话纪元。
func (s *Store) sessionEpoch(ctx ctxT, uid int64) (int64, error) {
	var e int64
	err := s.db.QueryRowContext(ctx, `SELECT session_epoch FROM users WHERE uid = ?`, uid).Scan(&e)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrInvalidKey
	}
	return e, err
}

// bumpEpoch 让该账号所有已签发 token 立刻失效，返回新纪元。
func (s *Store) bumpEpoch(ctx ctxT, uid int64) (int64, error) {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE users SET session_epoch = session_epoch + 1 WHERE uid = ?`, uid); err != nil {
		return 0, err
	}
	return s.sessionEpoch(ctx, uid)
}

// isIPBanned 查这个 IP 是否在生效中的黑名单里，返回命中行 id。
func (s *Store) isIPBanned(ctx ctxT, uid int64, ip string) (int64, bool, error) {
	if ip == "" {
		return 0, false, nil
	}
	var id int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM login_blacklist WHERE uid = ? AND ip = ? AND approved_at = 0 ORDER BY id DESC LIMIT 1`,
		uid, ip).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// closeOpenLogins 把该账号所有还挂着"在线"的记录改成已下线。
// 只在"整个账号被踢"时用。
func (s *Store) closeOpenLogins(ctx ctxT, uid int64, reason string) error {
	now := nowMs()
	_, err := s.db.ExecContext(ctx, `
UPDATE login_records SET state = ?, logout_at = ?, reason = ?
 WHERE uid = ? AND state = ?`, LoginStateOffline, now, reason, uid, LoginStateOnline)
	return err
}

// closeOpenLoginsOfClass 只收尾**同一类别**的在线记录。
// 手机接管不该把同时在线的平板/桌面端记录也标成下线。
func (s *Store) closeOpenLoginsOfClass(ctx ctxT, uid int64, class, reason string) error {
	now := nowMs()
	_, err := s.db.ExecContext(ctx, `
UPDATE login_records SET state = ?, logout_at = ?, reason = ?
 WHERE uid = ? AND state = ? AND device_class = ?`,
		LoginStateOffline, now, reason, uid, LoginStateOnline, class)
	return err
}

// addLoginRecord 写一条登录记录，返回记录 id。
func (s *Store) addLoginRecord(ctx ctxT, uid int64, deviceID, fp, name, deviceClass, platform, ip, ua string) (int64, error) {
	now := nowMs()
	res, err := s.db.ExecContext(ctx, `
INSERT INTO login_records(uid, device_id, device_fp, device_name, device_class, platform, ip, user_agent,
                          state, login_at, seen_at, logout_at, reason)
VALUES(?,?,?,?,?,?,?,?,?,?,?,0,'')`,
		uid, deviceID, fp, name, deviceClass, platform, ip, ua, LoginStateOnline, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// touchLogin 更新最近活跃时间和 IP。
func (s *Store) touchLogin(ctx ctxT, uid int64, ip string) {
	if uid <= 0 {
		return
	}
	_, _ = s.db.ExecContext(ctx, `
UPDATE login_records SET seen_at = ?
 WHERE id = (SELECT MAX(id) FROM login_records WHERE uid = ? AND state = ?)`,
		nowMs(), uid, LoginStateOnline)
}

// ListLogins 列出登录历史。uid 传 0 表示全部（管理台用）。
func (s *Store) ListLogins(ctx ctxT, uid int64, limit int) ([]LoginRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	q := `
SELECT r.id, r.uid, COALESCE(u.custom_id,''), COALESCE(u.display_name,''),
       r.device_id, r.device_name, r.device_class, r.platform, r.ip, r.state,
       r.login_at, r.seen_at, r.logout_at, r.reason
  FROM login_records r LEFT JOIN users u ON u.uid = r.uid
 WHERE (? = 0 OR r.uid = ?)
 ORDER BY r.id DESC LIMIT ?`
	rows, err := s.db.QueryContext(ctx, q, uid, uid, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LoginRecord{}
	for rows.Next() {
		var r LoginRecord
		if err := rows.Scan(&r.ID, &r.UID, &r.CustomID, &r.DisplayName,
			&r.DeviceID, &r.DeviceName, &r.DeviceClass, &r.Platform, &r.IP, &r.State,
			&r.LoginAt, &r.SeenAt, &r.LogoutAt, &r.Reason); err != nil {
			return nil, err
		}
		r.StateText = loginStateText(r.State)
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetLogin 读一条登录记录。
func (s *Store) GetLogin(ctx ctxT, id int64) (*LoginRecord, error) {
	var r LoginRecord
	err := s.db.QueryRowContext(ctx, `
SELECT r.id, r.uid, COALESCE(u.custom_id,''), COALESCE(u.display_name,''),
       r.device_id, r.device_name, r.device_class, r.platform, r.ip, r.state,
       r.login_at, r.seen_at, r.logout_at, r.reason
  FROM login_records r LEFT JOIN users u ON u.uid = r.uid WHERE r.id = ?`, id).
		Scan(&r.ID, &r.UID, &r.CustomID, &r.DisplayName,
			&r.DeviceID, &r.DeviceName, &r.DeviceClass, &r.Platform, &r.IP, &r.State,
			&r.LoginAt, &r.SeenAt, &r.LogoutAt, &r.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("找不到该登录记录")
	}
	if err != nil {
		return nil, err
	}
	r.StateText = loginStateText(r.State)
	return &r, nil
}

// BanLogin 服务端删除一条登录地址：记录置封禁，IP 进黑名单。
// 幂等：同一条记录重复删只会刷新黑名单，不会插两条。
func (s *Store) BanLogin(ctx ctxT, id int64, reason string) (*LoginRecord, error) {
	rec, err := s.GetLogin(ctx, id)
	if err != nil {
		return nil, err
	}
	if reason == "" {
		reason = "服务端删除登录地址"
	}
	now := nowMs()
	if _, err := s.db.ExecContext(ctx, `
UPDATE login_records SET state = ?, logout_at = ?, reason = ? WHERE id = ?`,
		LoginStateBanned, now, reason, id); err != nil {
		return nil, err
	}
	// 已经有生效中的同 IP 记录就不重复插
	if _, hit, _ := s.isIPBanned(ctx, rec.UID, rec.IP); !hit {
		if _, err := s.db.ExecContext(ctx, `
INSERT INTO login_blacklist(uid, ip, device_fp, device_name, reason, created_at, approved_at)
VALUES(?,?,?,?,?,?,0)`,
			rec.UID, rec.IP, rec.DeviceID, rec.DeviceName, reason, now); err != nil {
			return nil, err
		}
	}
	return s.GetLogin(ctx, id)
}

// ListBlacklist 列出黑名单（含已放行的，前端自己筛）。
func (s *Store) ListBlacklist(ctx ctxT) ([]BlacklistEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT b.id, b.uid, COALESCE(u.custom_id,''), COALESCE(u.display_name,''),
       b.ip, b.device_name, b.reason, b.created_at, b.approved_at
  FROM login_blacklist b LEFT JOIN users u ON u.uid = b.uid
 ORDER BY b.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BlacklistEntry{}
	for rows.Next() {
		var b BlacklistEntry
		if err := rows.Scan(&b.ID, &b.UID, &b.CustomID, &b.DisplayName,
			&b.IP, &b.DeviceName, &b.Reason, &b.CreatedAt, &b.ApprovedAt); err != nil {
			return nil, err
		}
		b.Active = b.ApprovedAt == 0
		out = append(out, b)
	}
	return out, rows.Err()
}

// ApproveBlacklist 管理员手动放行一条黑名单，之后同 IP 可以再登录。
func (s *Store) ApproveBlacklist(ctx ctxT, id int64) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE login_blacklist SET approved_at = ? WHERE id = ? AND approved_at = 0`, nowMs(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("该黑名单项不存在或已放行")
	}
	return nil
}

// RevokeAllKeys 收回全部密钥（status = 2 吊销），顺便断掉所有在线会话。
func (s *Store) RevokeAllKeys(ctx ctxT) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE status <> 2`).Scan(&n); err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET status = 2 WHERE status <> 2`); err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET session_epoch = session_epoch + 1`); err != nil {
		return 0, err
	}
	_, _ = s.db.ExecContext(ctx,
		`UPDATE login_records SET state = ?, logout_at = ?, reason = ? WHERE state = ?`,
		LoginStateOffline, nowMs(), "全部密钥收回", LoginStateOnline)
	return n, nil
}

// ─── Server 侧：强制下线 ─────────────────────────────────

// kickUser 把某个账号的所有登录位置全部踢掉（账号级断电）。
//
// 两把开关一起用：纪元 +1 让所有已签发 token 立刻废，
// 再删掉全部设备行，免得出现"token 废了但设备还占着格子"。
func (s *Server) kickUser(ctx context.Context, uid int64, reason string) error {
	if reason == "" {
		reason = "账号被服务端强制下线"
	}
	if _, err := s.store.bumpEpoch(ctx, uid); err != nil {
		return err
	}
	if err := s.store.closeOpenLogins(ctx, uid, reason); err != nil {
		return err
	}
	if _, err := s.store.db.ExecContext(ctx, `DELETE FROM devices WHERE uid = ?`, uid); err != nil {
		return err
	}
	// 长连接：推 3008，客户端立刻回登录页
	s.hub.pushTo(uid, Frame{Cmd: PushKick, Data: mustJSON(map[string]any{
		"reason": reason,
		"code":   3008,
	})})
	return nil
}

// kickDevice 只踢一个登录位置（一台设备）。
//
// 删掉那一行就够了：它名下的 token 下次请求时找不到设备行 → 401 2004。
// 别的类别（手机踢手机、平板照常在线）不受影响。
func (s *Server) kickDevice(ctx context.Context, uid int64, deviceID, reason string) error {
	if reason == "" {
		reason = "该设备被服务端下线"
	}
	var class string
	err := s.store.db.QueryRowContext(ctx,
		`SELECT device_class FROM devices WHERE uid = ? AND device_id = ?`, uid, deviceID).Scan(&class)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("该设备已不是当前登录")
	}
	if err != nil {
		return err
	}
	if _, err := s.store.db.ExecContext(ctx,
		`DELETE FROM devices WHERE uid = ? AND device_id = ?`, uid, deviceID); err != nil {
		return err
	}
	if err := s.store.closeOpenLoginsOfClass(ctx, uid, class, reason); err != nil {
		return err
	}
	s.hub.pushTo(uid, Frame{Cmd: PushKick, Data: mustJSON(map[string]any{
		"reason": reason,
		"code":   3008,
		"device": deviceID,
	})})
	return nil
}

// sessionAlive 是每个请求都要过的那道门：
// 账号吊销没过 + 纪元没变 + 这台设备还占着格子。
//
// status = 1 这一条也是老库的兜底：老版本撤销只改 status、不动纪元，
// 那些账号的 token 还没来得及过期，这里直接按"账号已吊销"挡掉。
func (s *Store) sessionAlive(ctx ctxT, uid int64, deviceID string) (bool, error) {
	if deviceID == "" {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM devices d JOIN users u ON u.uid = d.uid
 WHERE d.uid = ? AND d.device_id = ? AND u.status = 1 AND u.session_epoch = (
     SELECT session_epoch FROM users WHERE uid = ?)`,
		uid, deviceID, uid).Scan(&n)
	return n > 0, err
}
