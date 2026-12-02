package main

// 管理控制台。一个自包含的页面 + 一组 JSON 端点，挂在 /admin 下。
//
// 为什么不做成另一个前端工程：这是个单机单文件的服务，
// 控制台要的是"打开就能看、不用构建"。所以页面是内嵌的 HTML 常量，
// 前端只用原生 fetch，没有依赖、没有打包步骤。
//
// 鉴权用一把独立的 admin token（不是用户的访问密钥）：
// 它只能看和管理，不能当普通用户发消息，权限面反而更小。

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed admin.html
var adminHTML []byte

const adminTokenHeader = "X-Admin-Token"

// loadAdminToken 读出（或首次生成）管理令牌。
//
// 优先看显式传入的值（-admin-token / 环境变量），否则用 data/admin-token 文件。
// 文件不存在就生成随机令牌写入权限为 0600 的文件。日志只记录路径。
func loadAdminToken(explicit, dbPath string) (token string, path string, generated bool, err error) {
	if explicit != "" {
		return explicit, "", false, nil
	}
	if env := os.Getenv("LOOM_ADMIN_TOKEN"); env != "" {
		return env, "", false, nil
	}
	path = filepath.Join(filepath.Dir(dbPath), "admin-token")
	if raw, readErr := os.ReadFile(path); readErr == nil {
		if v := strings.TrimSpace(string(raw)); v != "" {
			return v, path, false, nil
		}
	}
	buf := make([]byte, 24)
	if _, err = rand.Read(buf); err != nil {
		return "", "", false, err
	}
	token = "adm_" + hex.EncodeToString(buf)
	if err = os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", "", false, err
	}
	if err = os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		return "", "", false, err
	}
	return token, path, true, nil
}

// adminOK 校验请求带的管理令牌。
func (s *Server) adminOK(r *http.Request) bool {
	if s.adminToken == "" {
		return false
	}
	got := r.Header.Get(adminTokenHeader)
	if got == "" && s.adminWebUI {
		if c, err := r.Cookie("loom_admin"); err == nil {
			got = c.Value
		}
	}
	if len(got) != len(s.adminToken) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.adminToken)) == 1
}

// adminGuard 要求管理 API 使用令牌。
func (s *Server) adminGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.adminOK(r) {
			writeErr(w, 401, 3001, "需要管理令牌")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r)
	}
}

func (s *Server) adminWebRoutes(mux *http.ServeMux) {
	// 页面不鉴权：令牌在页面里输入，这样打开就能用
	mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/html; charset=utf-8")
		w.Header().Set("cache-control", "no-store")
		_, _ = w.Write(adminHTML)
	})

	// 用令牌换一个 cookie，之后的请求可以只带 cookie
	mux.HandleFunc("POST /admin/api/login", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Token string `json:"token"`
		}
		if err := decode(r, &body); err != nil {
			writeErr(w, 400, 1001, "请求体格式错误")
			return
		}
		if body.Token == "" || len(body.Token) != len(s.adminToken) ||
			subtle.ConstantTimeCompare([]byte(body.Token), []byte(s.adminToken)) != 1 {
			writeErr(w, 401, 3001, "令牌不对")
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name: "loom_admin", Value: s.adminToken,
			Path: "/admin", HttpOnly: true, SameSite: http.SameSiteStrictMode,
			MaxAge: 7 * 24 * 3600,
		})
		writeJSON(w, 200, map[string]any{"ok": true, "version": AppVersion, "milestone": Milestone})
	})
}

func (s *Server) adminRoutes(mux *http.ServeMux) {
	if s.adminWebUI {
		s.adminWebRoutes(mux)
	}

	mux.HandleFunc("GET /admin/api/overview", s.adminGuard(s.handleAdminOverview))
	mux.HandleFunc("GET /admin/api/users", s.adminGuard(s.handleAdminUsers))
	mux.HandleFunc("GET /admin/api/conversations", s.adminGuard(s.handleAdminConversations))
	mux.HandleFunc("GET /admin/api/groups", s.adminGuard(s.handleAdminGroups))
	mux.HandleFunc("GET /admin/api/online", s.adminGuard(s.handleAdminOnline))
	mux.HandleFunc("POST /admin/api/keygen", s.adminGuard(s.handleAdminKeygen))
	mux.HandleFunc("POST /admin/api/users", s.adminGuard(s.handleAdminCreateUser))
	mux.HandleFunc("POST /admin/api/users/reset-password", s.adminGuard(s.handleAdminResetPassword))
	mux.HandleFunc("POST /admin/api/revoke", s.adminGuard(s.handleAdminRevoke))
	mux.HandleFunc("POST /admin/api/delete-conversation", s.adminGuard(s.handleAdminDeleteConversation))
	mux.HandleFunc("POST /admin/api/unbind", s.adminGuard(s.handleAdminUnbind))

	// M6：登录位置
	mux.HandleFunc("GET /admin/api/logins", s.adminGuard(s.handleAdminLogins))
	mux.HandleFunc("POST /admin/api/logins/revoke", s.adminGuard(s.handleAdminRevokeLogin))
	mux.HandleFunc("POST /admin/api/blacklist/approve", s.adminGuard(s.handleAdminApproveBlacklist))
	mux.HandleFunc("POST /admin/api/kick", s.adminGuard(s.handleAdminKick))
	mux.HandleFunc("POST /admin/api/revoke-all", s.adminGuard(s.handleAdminRevokeAll))
}

// handleAdminResetPassword 为现有账号签发一次性重置码；明文仅在响应中返回一次。
func (s *Server) handleAdminResetPassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UID int64 `json:"uid"`
	}
	if err := decode(r, &body); err != nil || body.UID <= 0 {
		writeErr(w, 400, 1001, "uid 无效")
		return
	}
	token, err := s.store.IssueAuthAction(r.Context(), body.UID, "reset")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, 404, 4041, "账号不存在")
			return
		}
		slog.Error("admin issue password reset failed", "uid", body.UID, "err", err)
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	auditLog("reset_password", strconv.FormatInt(body.UID, 10), "issued")
	writeJSON(w, 200, map[string]any{"ok": true, "uid": body.UID, "reset_code": token})
}

// ─── 只读查询 ────────────────────────────────────────────

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	count := func(q string) int64 {
		var n int64
		_ = s.store.db.QueryRowContext(ctx, q).Scan(&n)
		return n
	}
	var dbBytes int64
	if fi, err := os.Stat(s.store.path); err == nil {
		dbBytes = fi.Size()
	}
	online := 0
	if s.hub != nil {
		online = s.hub.OnlineCount()
	}
	writeJSON(w, 200, map[string]any{
		"ok":            true,
		"version":       AppVersion,
		"milestone":     Milestone,
		"uptime_sec":    int64(time.Since(s.startedAt).Seconds()),
		"users":         count(`SELECT COUNT(*) FROM users WHERE status != 2`),
		"users_revoked": count(`SELECT COUNT(*) FROM users WHERE status = 2`),
		"devices":       count(`SELECT COUNT(*) FROM devices`),
		"online":        online,
		"conversations": count(`SELECT COUNT(*) FROM conversations`),
		"messages":      count(`SELECT COUNT(*) FROM messages`),
		"groups":        count(`SELECT COUNT(*) FROM groups WHERE status = 0`),
		"files":         count(`SELECT COUNT(*) FROM files`),
		"db_bytes":      dbBytes,
	})
}

func (s *Server) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.db.QueryContext(r.Context(), `
SELECT u.uid, COALESCE(u.custom_id,''), u.display_name, COALESCE(u.bio,''), u.status, u.created_at,
       (SELECT COUNT(*) FROM devices d WHERE d.uid = u.uid) AS devices,
       COALESCE((SELECT MAX(d.last_seen) FROM devices d WHERE d.uid = u.uid), 0) AS last_seen,
       (SELECT COUNT(*) FROM messages m WHERE m.from_uid = u.uid) AS sent
  FROM users u WHERE u.status != 2 ORDER BY u.uid`)
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	defer rows.Close()

	type row struct {
		UID       int64  `json:"uid"`
		CustomID  string `json:"custom_id"`
		Name      string `json:"display_name"`
		Bio       string `json:"bio"`
		Status    int    `json:"status"`
		CreatedAt int64  `json:"created_at"`
		Devices   int    `json:"devices"`
		LastSeen  int64  `json:"last_seen"`
		Sent      int    `json:"sent"`
	}
	out := []row{}
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.UID, &x.CustomID, &x.Name, &x.Bio, &x.Status, &x.CreatedAt,
			&x.Devices, &x.LastSeen, &x.Sent); err != nil {
			writeErr(w, 500, 5001, "服务端错误")
			return
		}
		out = append(out, x)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "users": out})
}

func (s *Server) handleAdminConversations(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.db.QueryContext(r.Context(), `
SELECT c.id, c.kind,
       (SELECT COUNT(*) FROM messages m WHERE m.conversation_id = c.id) AS msgs,
       COALESCE((SELECT MAX(seq) FROM messages m WHERE m.conversation_id = c.id), 0) AS maxseq,
       COALESCE((SELECT content FROM messages m WHERE m.conversation_id = c.id ORDER BY seq DESC LIMIT 1), '') AS last,
       COALESCE((SELECT created_at FROM messages m WHERE m.conversation_id = c.id ORDER BY seq DESC LIMIT 1), 0) AS lastat
  FROM conversations c ORDER BY lastat DESC`)
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	defer rows.Close()

	type row struct {
		CID    string `json:"cid"`
		Kind   int    `json:"kind"`
		Msgs   int    `json:"msgs"`
		MaxSeq int64  `json:"max_seq"`
		Last   string `json:"last"`
		LastAt int64  `json:"last_at"`
	}
	out := []row{}
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.CID, &x.Kind, &x.Msgs, &x.MaxSeq, &x.Last, &x.LastAt); err != nil {
			writeErr(w, 500, 5001, "服务端错误")
			return
		}
		if len([]rune(x.Last)) > 60 {
			x.Last = string([]rune(x.Last)[:60]) + "…"
		}
		out = append(out, x)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "conversations": out})
}

func (s *Server) handleAdminGroups(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.db.QueryContext(r.Context(), `
SELECT g.id, g.group_no, g.name, COALESCE(g.notice,''), g.owner_uid, g.member_count,
       g.max_members, g.mute_all, g.status, g.created_at
  FROM groups g ORDER BY g.status, g.id`)
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	defer rows.Close()

	type row struct {
		ID          int64  `json:"id"`
		GroupNo     string `json:"group_no"`
		Name        string `json:"name"`
		Notice      string `json:"notice"`
		OwnerUID    int64  `json:"owner_uid"`
		MemberCount int    `json:"member_count"`
		MaxMembers  int    `json:"max_members"`
		MuteAll     bool   `json:"mute_all"`
		Status      int    `json:"status"`
		CreatedAt   int64  `json:"created_at"`
	}
	out := []row{}
	for rows.Next() {
		var x row
		var mute int
		if err := rows.Scan(&x.ID, &x.GroupNo, &x.Name, &x.Notice, &x.OwnerUID, &x.MemberCount,
			&x.MaxMembers, &mute, &x.Status, &x.CreatedAt); err != nil {
			writeErr(w, 500, 5001, "服务端错误")
			return
		}
		x.MuteAll = mute == 1
		out = append(out, x)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "groups": out})
}

func (s *Server) handleAdminOnline(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		writeJSON(w, 200, map[string]any{"ok": true, "clients": []any{}})
		return
	}
	snap := s.hub.Snapshot()
	// uid → 账号 ID/显示名。Session 单连接池，这里必须逐条查完再离开循环。
	type row struct {
		UID      int64  `json:"uid"`
		CustomID string `json:"custom_id"`
		Name     string `json:"display_name"`
		Dev      string `json:"device_id"`
	}
	out := make([]row, 0, len(snap))
	for _, e := range snap {
		x := row{UID: e.UID, Dev: e.Device}
		var customID, name string
		err := s.store.db.QueryRowContext(r.Context(),
			`SELECT COALESCE(custom_id,''), display_name FROM users WHERE uid = ?`, e.UID).Scan(&customID, &name)
		if err == nil {
			x.CustomID, x.Name = customID, name
		}
		out = append(out, x)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "clients": out})
}

// ─── 写操作 ──────────────────────────────────────────────

func (s *Server) handleAdminKeygen(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Count int    `json:"count"`
		Names string `json:"names"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if body.Count <= 0 {
		body.Count = 1
	}
	if body.Count > 20 {
		body.Count = 20
	}
	names := splitNames(body.Names)

	type made struct {
		Key      string `json:"key"`
		UID      int64  `json:"uid"`
		CustomID string `json:"custom_id,omitempty"`
		Name     string `json:"display_name"`
	}
	out := []made{}
	for i := 0; i < body.Count; i++ {
		name := "用户"
		if i < len(names) {
			name = names[i]
		} else if len(names) > 0 {
			name = names[len(names)-1] + strconv.Itoa(i+1)
		}
		key, _, uid, err := s.store.CreateAccessKey(r.Context(), name)
		if err != nil {
			writeErr(w, 500, 5001, err.Error())
			return
		}
		out = append(out, made{Key: key, UID: uid, Name: name})
	}
	writeJSON(w, 200, map[string]any{"ok": true, "keys": out})
}

// handleAdminCreateUser 创建账号：必填唯一 custom_id，返回 UID + 一次性激活码。
// 不再生成/返回永久 Access Key；用户凭激活码自行设置密码。
func (s *Server) handleAdminCreateUser(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CustomID    string `json:"custom_id"`
		DisplayName string `json:"display_name"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	uid, activation, err := s.store.CreateUserWithID(r.Context(), body.CustomID, body.DisplayName)
	switch {
	case errors.Is(err, ErrIDInvalid):
		writeErr(w, 400, 4101, err.Error())
		return
	case errors.Is(err, ErrIDReserved):
		writeErr(w, 400, 4102, err.Error())
		return
	case errors.Is(err, ErrIDTaken):
		writeErr(w, 409, 4103, err.Error())
		return
	case err != nil:
		slog.Error("admin create user failed", "custom_id", body.CustomID, "err", err)
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	auditLog("create_user", body.CustomID, "created")
	writeJSON(w, 200, map[string]any{
		"ok":              true,
		"uid":             uid,
		"custom_id":       body.CustomID,
		"display_name":    body.DisplayName,
		"activation_code": activation,
	})
}

// handleAdminRevoke 按 UID 移除访问密钥；管理 API 不接受旧 alias。
//
// 和 CLI -revoke 走同一份存储逻辑（Store.RemoveAccessKeyByUID），差别只在
// 服务进程里能顺手把在线长连接立刻关掉。
//
// 结果分得开：401 无管理权限（adminGuard）、404 UID 不存在、
// 409 已经移除过、200 成功。重复点按钮不会是 500。
func (s *Server) handleAdminRevoke(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UID int64 `json:"uid"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if body.UID <= 0 {
		writeErr(w, 400, 1002, "需要 uid")
		return
	}

	u, err := s.store.RemoveAccessKeyByUID(r.Context(), body.UID)
	switch {
	case errors.Is(err, ErrAliasNotFound):
		auditLog("remove_access_key", strconv.FormatInt(body.UID, 10), "not_found")
		writeErr(w, 404, 4002, "找不到该账号")
		return
	case errors.Is(err, ErrAccessKeyRemoved):
		auditLog("remove_access_key", strconv.FormatInt(body.UID, 10), "already_removed")
		writeErr(w, 409, 4005, "该账号的访问密钥已经移除过")
		return
	case err != nil:
		slog.Error("admin remove access key failed", "uid", body.UID, "err", err)
		auditLog("remove_access_key", strconv.FormatInt(body.UID, 10), "error")
		writeErr(w, 500, 5001, "服务端错误")
		return
	}

	// 撤销成功后：已在线连接立刻断，别等下一次心跳。
	kicked := 0
	if s.hub != nil {
		kicked = s.hub.kickNow(u.UID, Frame{Cmd: PushKick, Data: mustJSON(map[string]any{
			"reason": "访问密钥已被管理员移除",
			"code":   3008,
		})})
	}
	auditLog("remove_access_key", strconv.FormatInt(u.UID, 10), "removed")
	writeJSON(w, 200, map[string]any{
		"ok":           true,
		"result":       "removed",
		"uid":          u.UID,
		"custom_id":    u.CustomID,
		"display_name": u.DisplayName,
		"kicked":       kicked,
	})
}

func (s *Server) handleAdminDeleteConversation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CID string `json:"cid"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	cid := strings.TrimSpace(body.CID)
	if cid == "" {
		writeErr(w, 400, 1002, "需要 cid")
		return
	}
	ctx := r.Context()
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		`DELETE FROM user_conversations WHERE conversation_id = ?`,
		`DELETE FROM messages WHERE conversation_id = ?`,
		`DELETE FROM conversations WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, cid); err != nil {
			writeErr(w, 500, 5001, err.Error())
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "cid": cid})
}

func (s *Server) handleAdminUnbind(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UID int64 `json:"uid"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if body.UID <= 0 {
		writeErr(w, 400, 1002, "需要 uid")
		return
	}
	if _, err := s.store.GetUser(r.Context(), body.UID); err != nil {
		writeErr(w, 404, 4002, "找不到该账号")
		return
	}
	list, _ := s.store.ListDevices(r.Context(), body.UID)
	n := 0
	for _, d := range list {
		id, _ := d["device_id"].(string)
		if id == "" {
			continue
		}
		if err := s.store.RemoveDevice(r.Context(), body.UID, id); err == nil {
			n++
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "removed": n})
}

// ─── M6：登录位置管理 ────────────────────────────────────

// handleAdminLogins 列出全部登录记录 + 黑名单。
func (s *Server) handleAdminLogins(w http.ResponseWriter, r *http.Request) {
	uid := int64(0)
	if v := r.URL.Query().Get("uid"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			uid = n
		}
	}
	logins, err := s.store.ListLogins(r.Context(), uid, 300)
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	bl, err := s.store.ListBlacklist(r.Context())
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"logins": logins, "blacklist": bl})
}

// handleAdminRevokeLogin 删除一条登录地址：记录置封禁、IP 进黑名单、同账号强制下线。
// 被封的 IP 之后再来登录一律 403 3007，只有 approve 能放回去。
func (s *Server) handleAdminRevokeLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID     int64  `json:"id"`
		Reason string `json:"reason"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if body.ID <= 0 {
		writeErr(w, 400, 1001, "缺少登录记录 id")
		return
	}
	rec, err := s.store.BanLogin(r.Context(), body.ID, body.Reason)
	if err != nil {
		writeErr(w, 404, 4004, err.Error())
		return
	}
	// 正好是当前登录就顺手踢掉（否则会出现"地址被封但还连着"的鬼状态）
	kicked := false
	if rec.State == LoginStateBanned {
		if err := s.kickDevice(r.Context(), rec.UID, rec.DeviceID, "登录地址被服务端删除"); err == nil {
			kicked = true
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "login": rec, "kicked": kicked})
}

// handleAdminApproveBlacklist 手动放行一条黑名单。
func (s *Server) handleAdminApproveBlacklist(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID int64 `json:"id"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if body.ID <= 0 {
		writeErr(w, 400, 1001, "缺少黑名单 id")
		return
	}
	if err := s.store.ApproveBlacklist(r.Context(), body.ID); err != nil {
		writeErr(w, 404, 4004, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// handleAdminKick 强制某个账号下线（防恶意挤号 / 防 bug）。
func (s *Server) handleAdminKick(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UID    int64  `json:"uid"`
		Reason string `json:"reason"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	uid := body.UID
	if uid == 0 {
		writeErr(w, 400, 1001, "缺少 uid")
		return
	}
	if err := s.kickUser(r.Context(), uid, body.Reason); err != nil {
		writeErr(w, 500, 5001, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "uid": uid})
}

// handleAdminRevokeAll 收回全部密钥，并断掉所有在线会话。
func (s *Server) handleAdminRevokeAll(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	list, _ := s.store.ListLogins(ctx, 0, 500)
	uids := map[int64]bool{}
	for _, l := range list {
		if l.State == LoginStateOnline {
			uids[l.UID] = true
		}
	}
	n, err := s.store.RevokeAllKeys(ctx)
	if err != nil {
		writeErr(w, 500, 5001, err.Error())
		return
	}
	for uid := range uids {
		s.hub.pushTo(uid, Frame{Cmd: PushKick, Data: mustJSON(map[string]any{
			"reason": "全部密钥已被收回", "code": 3008,
		})})
	}
	writeJSON(w, 200, map[string]any{"ok": true, "revoked": n, "kicked": len(uids)})
}
