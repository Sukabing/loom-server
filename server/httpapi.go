package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ─── 通用响应 ────────────────────────────────────────────

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status, code int, msg string) {
	writeJSON(w, status, apiError{Code: code, Message: msg})
}

// codeNoAccess 是"你不属于这个会话 / 这个文件"的业务码。
// HTTP 和 WebSocket 两侧共用同一个值：客户端只认一个码，不用为两个通道
// 各写一套判断。
const codeNoAccess = 4012

func decode(r *http.Request, v any) error {
	defer r.Body.Close()
	const maxJSONBody = 64 << 10
	body := &io.LimitedReader{R: r.Body, N: maxJSONBody + 1}
	dec := json.NewDecoder(body)
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra json.RawMessage
	if dec.Decode(&extra) != io.EOF || body.N == 0 {
		return errors.New("请求体超过上限或包含额外数据")
	}
	return nil
}

// ─── 认证中间件 ──────────────────────────────────────────

type ctxKey string

const (
	ctxUID    ctxKey = "uid"
	ctxDevice ctxKey = "device"
	ctxClaims ctxKey = "claims"
)

// requireAuth 校验 Bearer token，并把 device_uuid 一起验了。
// 这一层是"密钥 + 设备双向绑定"每次请求都会过的关卡。
func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("Authorization")
		if !strings.HasPrefix(h, "Bearer ") {
			writeErr(w, 401, 2001, "缺少 token")
			return
		}
		c, err := ParseToken(strings.TrimPrefix(h, "Bearer "))
		if err != nil {
			writeErr(w, 401, 2002, "token 无效或已过期")
			return
		}
		dev := r.Header.Get("X-Device-Id")
		if err := VerifyDevice(c, dev); err != nil {
			writeErr(w, 403, 2003, "设备与 token 不匹配")
			return
		}
		// 单位置：纪元对不上说明这把密钥已经在别处登录过了，直接废掉这次请求
		epoch, err := s.store.sessionEpoch(r.Context(), c.UID)
		if err != nil {
			writeErr(w, 401, 2002, "token 无效或已过期")
			return
		}
		if err := VerifyEpoch(c, epoch); err != nil {
			writeErr(w, 401, 2004, "该账号已在其他设备登录")
			return
		}
		// 设备行还在吗？同类别的机器接管、管理员下线都会把它删掉。
		alive, err := s.store.sessionAlive(r.Context(), c.UID, dev)
		if err != nil {
			writeErr(w, 500, 5001, "服务端错误")
			return
		}
		if !alive {
			writeErr(w, 401, 2004, "该账号已在其他设备登录")
			return
		}
		ctx := context.WithValue(r.Context(), ctxUID, c.UID)
		ctx = context.WithValue(ctx, ctxDevice, dev)
		ctx = context.WithValue(ctx, ctxClaims, c)
		next(w, r.WithContext(ctx))
	}
}

func uidFrom(r *http.Request) int64 {
	v, _ := r.Context().Value(ctxUID).(int64)
	return v
}

// authorizeConversation 是 handler 里的统一关卡：读写会话数据之前先过。
// 授权失败一律 403 + codeNoAccess；数据库异常照常 500 —— 不要把"查库失败"
// 伪装成"你没权限"，那样真出故障时没人查得出来。
func (s *Server) authorizeConversation(w http.ResponseWriter, r *http.Request, cid string) bool {
	err := s.store.AuthorizeConversation(r.Context(), cid, uidFrom(r))
	switch {
	case err == nil:
		return true
	case errors.Is(err, ErrNoAccess):
		writeErr(w, 403, codeNoAccess, "无权访问该会话")
	default:
		slog.Error("authorize conversation failed", "cid", cid, "err", err)
		writeErr(w, 500, 5001, "服务端错误")
	}
	return false
}

// ─── 路由 ────────────────────────────────────────────────

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"ok": true, "ts": time.Now().UnixMilli(),
			"version": AppVersion, "milestone": Milestone,
		})
	})
	mux.HandleFunc("GET /api/server/status", s.requireAuth(s.handleStorageStatus))
	mux.HandleFunc("GET /api/server/notices", s.requireAuth(s.handleStorageNotices))
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"version": AppVersion, "milestone": Milestone,
			"capabilities": []string{
				"multi_device", "friend_request", "friend_block",
				"unread_count", "pin_mute", "read_receipt",
				"group_chat", "group_role", "group_mute",
				"message_recall", "message_edit", "message_search", "mention",
				"media_upload", "space_post", "space_like", "space_comment",
				"profile_avatar", "profile_bio", "friend_avatar",
				"typing", "server_status", "server_notices", "user_online", "custom_id",
			},
		})
	})

	// 管理控制台（自带独立令牌，见 admin.go）
	s.adminRoutes(mux)

	// 按短码/群号/grp_N 找群：外部工具（聊天机器人）拿到的是"用户能念出来的东西"，
	// 需要一步换成内部坐标。
	// 注意路径故意不放在 /api/groups/ 下面：那里有 /api/groups/{id}/members，
	// Go 1.22 的路由会判定两者「谁都不比谁更具体」，直接 panic。
	mux.HandleFunc("GET /api/group-ref/{ref}", s.requireAuth(s.handleGroupByRef))

	// 别人的资料页：头像 / 昵称 / 签名 / 是否公开 / 是否好友
	mux.HandleFunc("GET /api/users/{uid}", s.requireAuth(s.handleUserProfile))
	mux.HandleFunc("GET /api/users/by-alias/{alias}", s.requireAuth(s.handleUserProfile))
	// 单聊在线判断：只回答一个 uid，不给列表、不广播、不写历史。
	// 鉴权见 Store.AuthorizePresence（互为好友 / 已有单聊）。
	//
	// 不能直接注册 "GET /api/users/{uid}/online"：net/http 的路由树会认为
	// 它和 "GET /api/users/by-alias/{alias}" 谁都不比谁更具体
	// （后者也能匹配 /api/users/by-alias/online），启动即 panic。
	// 两条 URL 都是对外契约，所以这里挂在 /api/users/ 前缀兜底上再切尾部。
	mux.Handle("GET /api/users/", http.HandlerFunc(s.handleUserRouteFallback))
	// 新入口：按用户自选 ID 查资料。旧 by-alias 路由继续能吃 custom ID，
	// 兼容期客户端不用区分自己拿到的是哪一种。
	mux.HandleFunc("GET /api/users/by-id/{id}", s.requireAuth(s.handleUserProfile))

	// 登录：密钥 + 设备指纹（或 custom_id + 密码，双栈过渡）
	mux.HandleFunc("POST /api/auth/login", limitRequests(4, http.HandlerFunc(s.handleLogin)).ServeHTTP)
	// 首次激活 / 重置：一次性 token + 设置密码，无需登录
	mux.HandleFunc("POST /api/auth/activate", limitRequests(4, http.HandlerFunc(s.handleActivate)).ServeHTTP)
	// 设置 / 修改自己的密码（需登录）
	mux.HandleFunc("POST /api/auth/password", s.requireAuth(s.handleSetPassword))

	// 需要登录的
	mux.HandleFunc("GET /api/me", s.requireAuth(s.handleMe))
	// 账号 ID 可用性检查：输入框边打边查，不写库。
	mux.HandleFunc("GET /api/ids/check", s.requireAuth(s.handleCheckCustomID))
	mux.HandleFunc("PUT /api/mobile-push/device", s.requireAuth(s.handleMobilePushDevice))
	mux.HandleFunc("DELETE /api/mobile-push/device", s.requireAuth(s.handleMobilePushDevice))
	// 登录后一次性把云端资料拉回来（头像 / 名字 / 签名 / 统计 / 本次登录位置）
	mux.HandleFunc("GET /api/bootstrap", s.requireAuth(s.handleBootstrap))
	// 我自己的登录历史（哪台设备、什么地址、什么时候）
	mux.HandleFunc("GET /api/logins", s.requireAuth(s.handleMyLogins))
	mux.HandleFunc("PATCH /api/me", s.requireAuth(s.handlePatchMe))
	mux.HandleFunc("POST /api/peers/resolve", s.requireAuth(s.handleResolve))
	mux.HandleFunc("GET /api/conversations", s.requireAuth(s.handleConversations))
	mux.HandleFunc("GET /api/conversations/{cid}/messages/search", s.requireAuth(s.handleSearchMessages))
	mux.HandleFunc("GET /api/conversations/{cid}/messages/{id}", s.requireAuth(s.handleGetMessage))
	mux.HandleFunc("PATCH /api/conversations/{cid}/messages/{id}", s.requireAuth(s.handleEditMessage))
	mux.HandleFunc("GET /api/conversations/{cid}/messages", s.requireAuth(s.handleMessages))
	// 输入状态：谁在打字。老客户端不认识它，靠 /api/capabilities 探测。
	mux.HandleFunc("GET /api/conversations/{cid}/typing", s.requireAuth(s.handleTypingSnapshot))
	mux.HandleFunc("GET /api/capabilities", s.requireAuth(s.handleCapabilities))

	// 群
	mux.HandleFunc("GET /api/groups", s.requireAuth(s.handleGroups))
	mux.HandleFunc("POST /api/groups", s.requireAuth(s.handleCreateGroup))
	mux.HandleFunc("GET /api/groups/{id}", s.requireAuth(s.handleGetGroup))
	mux.HandleFunc("PATCH /api/groups/{id}", s.requireAuth(s.handlePatchGroup))
	mux.HandleFunc("GET /api/groups/{id}/members", s.requireAuth(s.handleGroupMembers))
	mux.HandleFunc("POST /api/groups/{id}/members", s.requireAuth(s.handleInvite))

	// 群邀请：别人邀请我进群，我同意才入群
	mux.HandleFunc("GET /api/group-invites", s.requireAuth(s.handleGroupInvites))
	mux.HandleFunc("POST /api/group-invites/{id}/accept", s.requireAuth(s.handleAnswerGroupInvite))
	mux.HandleFunc("POST /api/group-invites/{id}/reject", s.requireAuth(s.handleAnswerGroupInvite))
	mux.HandleFunc("DELETE /api/groups/{id}/members/{uid}", s.requireAuth(s.handleKick))
	mux.HandleFunc("POST /api/groups/{id}/leave", s.requireAuth(s.handleLeaveGroup))
	mux.HandleFunc("POST /api/groups/{id}/admins", s.requireAuth(s.handleSetAdmin))
	mux.HandleFunc("POST /api/groups/{id}/mute", s.requireAuth(s.handleMute))
	mux.HandleFunc("POST /api/groups/{id}/mute-all", s.requireAuth(s.handleMuteAll))
	mux.HandleFunc("POST /api/groups/{id}/transfer", s.requireAuth(s.handleTransfer))
	mux.HandleFunc("DELETE /api/groups/{id}", s.requireAuth(s.handleDismiss))

	// 空间
	mux.HandleFunc("GET /api/posts", s.requireAuth(s.handleFeed))
	mux.HandleFunc("POST /api/posts", s.requireAuth(s.handleCreatePost))
	mux.HandleFunc("DELETE /api/posts/{id}", s.requireAuth(s.handleDeletePost))
	mux.HandleFunc("POST /api/posts/{id}/like", s.requireAuth(s.handleLike))
	mux.HandleFunc("PUT /api/posts/{id}/like", s.requireAuth(s.handleLike))
	mux.HandleFunc("GET /api/posts/{id}/comments", s.requireAuth(s.handleComments))
	mux.HandleFunc("POST /api/posts/{id}/comments", s.requireAuth(s.handleAddComment))
	mux.HandleFunc("DELETE /api/comments/{id}", s.requireAuth(s.handleDeleteComment))

	// 文件
	mux.HandleFunc("POST /api/files/check", s.requireAuth(s.handleFileCheck))
	mux.HandleFunc("POST /api/files", s.requireAuth(s.handleFileUpload))
	mux.HandleFunc("GET /api/files/{id}", s.requireAuth(s.handleFileDownload))

	// 撤回
	mux.HandleFunc("POST /api/messages/{id}/recall", s.requireAuth(s.handleRecall))

	// 设备管理
	mux.HandleFunc("GET /api/devices", s.requireAuth(s.handleDevices))
	mux.HandleFunc("DELETE /api/devices/{id}", s.requireAuth(s.handleRemoveDevice))

	// 好友
	mux.HandleFunc("GET /api/friends", s.requireAuth(s.handleFriends))
	mux.HandleFunc("DELETE /api/friends/{uid}", s.requireAuth(s.handleDeleteFriend))
	mux.HandleFunc("PATCH /api/friends/{uid}", s.requireAuth(s.handlePatchFriend))
	mux.HandleFunc("GET /api/friends/requests", s.requireAuth(s.handleListRequests))
	mux.HandleFunc("POST /api/friends/requests", s.requireAuth(s.handleSendRequest))
	mux.HandleFunc("POST /api/friends/requests/{id}/accept", s.requireAuth(s.handleAcceptRequest))
	mux.HandleFunc("POST /api/friends/requests/{id}/reject", s.requireAuth(s.handleRejectRequest))

	// 黑名单
	mux.HandleFunc("GET /api/blocks", s.requireAuth(s.handleBlocks))
	mux.HandleFunc("POST /api/blocks", s.requireAuth(s.handleBlock))
	mux.HandleFunc("DELETE /api/blocks/{uid}", s.requireAuth(s.handleUnblock))

	// 会话状态
	mux.HandleFunc("GET /api/sync/events", s.requireAuth(s.handlePullEvents))
	mux.HandleFunc("POST /api/conversations/{cid}/read", s.requireAuth(s.handleMarkRead))
	mux.HandleFunc("PATCH /api/conversations/{cid}", s.requireAuth(s.handlePatchConversation))

	// WebSocket
	ws := limitRequests(24, http.HandlerFunc(s.handleWS))
	httpAPI := limitRequests(16, mux)
	return withCORS(withLogging(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/ws" {
			ws.ServeHTTP(w, r)
			return
		}
		httpAPI.ServeHTTP(w, r)
	})))
}

// WebSocket 和普通 HTTP 各有一组名额，下载和慢写不会耗尽长连接名额。
func limitRequests(max int, next http.Handler) http.Handler {
	active := make(chan struct{}, max)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case active <- struct{}{}:
			defer func() { <-active }()
		default:
			w.Header().Set("Retry-After", "2")
			writeErr(w, http.StatusServiceUnavailable, 5003, "请求繁忙，请稍后重试")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		slog.Debug("http", "method", r.Method, "path", r.URL.Path, "dur", time.Since(start).String())
	})
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization,Content-Type,X-Device-Id")
		w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PATCH,DELETE,OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ─── 处理器 ──────────────────────────────────────────────

// loginReq —— 客户端只给"密钥 + 设备指纹 + 设备信息"。
// device_id 是可选的：客户端第一次没有，服务端会发一个下来。
type loginReq struct {
	Key        string `json:"key"`
	CustomID   string `json:"custom_id"`
	Password   string `json:"password"`
	DeviceUUID string `json:"device_uuid"` // 可选，客户端保留的上次分配值
	DeviceFP   string `json:"device_fp"`   // 必需，设备稳定指纹
	DeviceName string `json:"device_name"`
	Platform   string `json:"platform"`
	// DeviceClass 决定它占哪个格子：phone / tablet / linux / windows / macos / web。
	// 不报就按 platform 推（老客户端兼容）。
	DeviceClass string `json:"device_class"`
}

type loginResp struct {
	DeviceClass string `json:"device_class"`
	Token       string `json:"token"`
	UID         int64  `json:"uid"`
	Alias       string `json:"alias"`
	CustomID    string `json:"custom_id"`
	DisplayName string `json:"display_name"`
	DeviceID    string `json:"device_id"`      // 服务端分配的设备标识，客户端必须保存
	DeviceCount int    `json:"device_count"`   // 这把密钥现在绑了几台设备
	ServerVer   string `json:"server_version"` // 服务端版本，客户端用来显示/自检
	Milestone   string `json:"milestone"`      // 兼容字段，返回当前版本里程碑
	ExpireAt    int64  `json:"expire_at"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if len(req.Key) > 256 || len(req.CustomID) > 256 || len(req.Password) > 256 ||
		len(req.DeviceFP) > 512 || len(req.DeviceUUID) > 256 ||
		len(req.DeviceName) > 256 || len(req.DeviceClass) > 64 || len(req.Platform) > 64 {
		writeErr(w, 400, 1002, "登录字段过长")
		return
	}
	if req.DeviceFP == "" {
		writeErr(w, 400, 1002, "设备指纹不能为空")
		return
	}
	if req.Platform == "" {
		req.Platform = "unknown"
	}
	if req.DeviceName == "" {
		req.DeviceName = "未命名设备"
	}

	ip := clientIP(r)
	class := normalizeDeviceClass(req.DeviceClass, req.Platform)

	// 二选一：旧访问密钥，或 custom_id + 密码。不可静默把失败的 custom_id 当旧 key 重试。
	useKey := req.Key != ""
	usePassword := req.CustomID != "" && req.Password != ""
	if useKey == usePassword {
		writeErr(w, 400, 1002, "请提供访问密钥，或账号 ID + 密码")
		return
	}

	var (
		u        *User
		deviceID string
		epoch    int64
		err      error
	)
	if useKey {
		if !s.store.authModeAllowsKeyLogin() {
			writeErr(w, 403, 3010, "旧密钥登录已停用，请使用账号 ID + 密码登录")
			return
		}
		u, deviceID, epoch, err = s.store.LoginByKey(r.Context(), req.Key, req.DeviceUUID,
			req.DeviceFP, req.DeviceName, class, req.Platform, ip, r.UserAgent())
	} else {
		u, deviceID, epoch, err = s.store.LoginByPassword(r.Context(), req.CustomID, req.Password, req.DeviceUUID,
			req.DeviceFP, req.DeviceName, class, req.Platform, ip, r.UserAgent())
	}
	if err != nil {
		switch err {
		case ErrInvalidKey:
			writeErr(w, 401, 3001, "密钥无效，请向管理员确认")
		case ErrKeyRevoked:
			writeErr(w, 403, 3002, "该密钥已被收回")
		case ErrLoginBanned:
			writeErr(w, 403, 3007, "这个登录地址已被服务端封禁，需要管理员手动放行")
		case ErrDeviceMismatch:
			writeErr(w, 403, 3003, "该密钥已绑定其他设备，请联系管理员解绑")
		case ErrLoginFailed:
			writeErr(w, 401, 3008, "账号或密码错误")
		case ErrPasswordNotSet:
			writeErr(w, 403, 3009, "该账号尚未设置登录密码，请联系管理员获取激活链接")
		default:
			// 不能静默吞掉：登录失败查不出原因是最难查的一类问题
			slog.Error("login failed", "err", err, "device_class", class, "platform", req.Platform)
			writeErr(w, 500, 5001, "服务端错误")
		}
		return
	}

	ttl := 30 * 24 * time.Hour
	tok := IssueToken(u.UID, deviceID, epoch, ttl)

	slog.Info("login ok", "uid", u.UID, "alias", u.Alias, "device", deviceID, "platform", req.Platform)

	writeJSON(w, 200, loginResp{
		DeviceClass: class,
		Token:       tok,
		UID:         u.UID,
		Alias:       u.Alias,
		CustomID:    u.CustomID,
		DisplayName: u.DisplayName,
		DeviceID:    deviceID,
		DeviceCount: u.DeviceCount,
		ServerVer:   AppVersion,
		Milestone:   Milestone,
		ExpireAt:    time.Now().Add(ttl).Unix(),
	})
}

// handleSetPassword 设置或修改自己的密码（需登录）。
// 有旧密码时传 old_password 校验；首次设置（无凭证）只传 password。
func (s *Server) handleSetPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password    string `json:"password"`
		OldPassword string `json:"old_password"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if len(req.Password) > 256 {
		writeErr(w, 400, 1002, "密码过长")
		return
	}
	uid := uidFrom(r)
	if err := s.store.SetPassword(r.Context(), uid, req.Password, req.OldPassword); err != nil {
		switch err {
		case ErrOldPasswordWrong:
			writeErr(w, 403, 3011, "旧密码不正确")
		case ErrPasswordRequired:
			writeErr(w, 400, 1002, "密码不能为空")
		default:
			slog.Error("set password failed", "err", err, "uid", uid)
			writeErr(w, 400, 1002, err.Error())
		}
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// handleActivate 首次激活 / 重置：一次性 token + 设置密码，无需登录。
// 提交后 token 立即失效；成功后客户端用新密码走 /api/auth/login。
func (s *Server) handleActivate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if req.Token == "" || req.Password == "" {
		writeErr(w, 400, 1002, "激活码和密码不能为空")
		return
	}
	if err := s.store.CompleteAuthActionPassword(r.Context(), req.Token, req.Password); err != nil {
		if errors.Is(err, ErrAuthActionInvalid) {
			writeErr(w, 403, 3005, "激活码无效或已过期")
			return
		}
		slog.Error("activate set password failed", "err", err)
		writeErr(w, 400, 1002, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// handleBootstrap 是"云端资料"的入口。
//
// 账号数据挂在账号上，不挂设备 —— 所以换设备登录不该靠本地缓存，
// 而是登录后拿这一份，把名字/头像/签名/统计整份覆盖回本地。
func (s *Server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := uidFrom(r)
	u, err := s.store.GetUser(ctx, uid)
	if err != nil {
		writeErr(w, 404, 4001, "用户不存在")
		return
	}
	s.store.touchLogin(ctx, uid, clientIP(r))

	var friends, posts, groups, unread int64
	_ = s.store.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM friendships WHERE uid = ? AND status = 1`, uid).Scan(&friends)
	_ = s.store.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM posts WHERE author_uid = ?`, uid).Scan(&posts)
	_ = s.store.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM group_members WHERE uid = ? AND status = 1`, uid).Scan(&groups)
	_ = s.store.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(unread),0) FROM user_conversations WHERE uid = ?`, uid).Scan(&unread)

	var login map[string]any
	if list, err := s.store.ListLogins(ctx, uid, 1); err == nil && len(list) > 0 {
		l := list[0]
		login = map[string]any{
			"id": l.ID, "ip": l.IP, "device_id": l.DeviceID,
			"device_name": l.DeviceName, "platform": l.Platform,
			"login_at": l.LoginAt, "state": l.State, "state_text": l.StateText,
		}
	}

	writeJSON(w, 200, map[string]any{
		"user": u,
		"server": map[string]any{
			"version": AppVersion, "milestone": Milestone,
		},
		"stats": map[string]any{
			"friends": friends, "posts": posts, "groups": groups, "unread": unread,
		},
		"login": login,
	})
}

// handleMyLogins 返回我自己的登录历史，最近 50 条。
func (s *Server) handleMyLogins(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListLogins(r.Context(), uidFrom(r), 50)
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"logins": list})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u, err := s.store.GetUser(r.Context(), uidFrom(r))
	if err != nil {
		writeErr(w, 404, 4001, "用户不存在")
		return
	}
	writeJSON(w, 200, u)
}

// writeIdentityErr 把账号 ID 的几类失败翻成稳定错误码。
// 客户端靠 code 而不是中文文案做分支，改文案不会把交互弄坏。
// writeLookupErr 统一公开查找失败：切换后明确提示用账号 ID，而不是装作不存在。
func writeLookupErr(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrLegacyAliasDisabled) {
		writeErr(w, 410, 4009, err.Error())
		return
	}
	writeErr(w, 404, 4002, "找不到这个账号 ID")
}

func writeIdentityErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrIDInvalid):
		writeErr(w, 400, 1009, err.Error())
	case errors.Is(err, ErrIDReserved):
		writeErr(w, 400, 1010, err.Error())
	case errors.Is(err, ErrIDTaken):
		writeErr(w, 409, 1011, err.Error())
	case errors.Is(err, ErrIDCooldown):
		writeErr(w, 409, 1012, err.Error())
	default:
		writeErr(w, 500, 5001, "服务端错误")
	}
}

// handleCheckCustomID 只回答"这个 ID 能不能用"，不落库、不暴露占用者。
func (s *Server) handleCheckCustomID(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("value")
	if raw == "" {
		writeErr(w, 400, 1002, "缺少 value")
		return
	}
	id, err := s.store.CheckCustomID(r.Context(), uidFrom(r), raw)
	if err != nil {
		writeIdentityErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "custom_id": id, "available": true})
}

type patchMeReq struct {
	CustomID    *string `json:"custom_id"`
	DisplayName *string `json:"display_name"`
	Avatar      *string `json:"avatar"`
	Bio         *string `json:"bio"`
	// ProfilePublic 资料开关：false = 别人只能看到别名，头像/昵称/签名都不外露。
	ProfilePublic *bool `json:"profile_public"`
}

func (s *Server) handlePatchMe(w http.ResponseWriter, r *http.Request) {
	var req patchMeReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if req.CustomID == nil && req.DisplayName == nil && req.Avatar == nil && req.Bio == nil && req.ProfilePublic == nil {
		writeErr(w, 400, 1002, "没有要改的字段")
		return
	}

	if req.DisplayName != nil {
		name := strings.TrimSpace(*req.DisplayName)
		if name == "" || len([]rune(name)) > 24 {
			writeErr(w, 400, 1003, "显示名需要 1~24 个字符")
			return
		}
		// 显示名可重复、无 ID 性质，所以不做唯一性检查
		req.DisplayName = &name
	}
	if req.Bio != nil {
		bio := strings.TrimSpace(*req.Bio)
		if len([]rune(bio)) > 80 {
			writeErr(w, 400, 1003, "签名最多 80 个字符")
			return
		}
		req.Bio = &bio
	}
	if req.Avatar != nil {
		av := strings.TrimSpace(*req.Avatar)
		// 只接受本站已上传的 file_id，或者空串（清掉头像）。
		// 不接受外链：既没有防盗链，也没法保证那个地址仍然活着。
		if av != "" && !strings.HasPrefix(av, "f_") {
			writeErr(w, 400, 1008, "头像要先用 /api/files 上传，再用返回的 file_id")
			return
		}
		if av != "" {
			ok, err := s.store.CanReadFile(r.Context(), av, uidFrom(r))
			if err != nil || !ok {
				writeErr(w, 400, 4008, "头像文件不存在")
				return
			}
		}
		req.Avatar = &av
	}

	if req.CustomID != nil {
		if _, err := s.store.SetCustomID(r.Context(), uidFrom(r), *req.CustomID); err != nil {
			writeIdentityErr(w, err)
			return
		}
	}
	if err := s.store.UpdateProfile(r.Context(), uidFrom(r), req.DisplayName, req.Avatar, req.Bio, req.ProfilePublic); err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	uid := uidFrom(r)
	friends, _ := s.store.ListFriends(r.Context(), uid)
	for _, friend := range friends {
		s.hub.pushTo(friend.UID, Frame{Cmd: PushEvents, Data: mustJSON(map[string]any{"reason": "profile_changed"})})
	}
	u, _ := s.store.GetUser(r.Context(), uid)
	writeJSON(w, 200, u)
}

// publicProfile 是「别人能看到的资料」。
//
// 为什么要单独一个结构，而不是直接复用 User：User 带 status / device_* / key 相关信息，
// 全部吐给别人的客户端是没必要的暴露面。这里只留前端真正要渲染的字段。
type publicProfile struct {
	UID         int64  `json:"uid"`
	Alias       string `json:"alias"`
	CustomID    string `json:"custom_id"`
	DisplayName string `json:"display_name"`
	Avatar      string `json:"avatar"`
	Bio         string `json:"bio"`
	// Public 是对方的选择本身（前端要据此提示「这个人没公开资料」）
	Public bool `json:"public"`
	IsSelf bool `json:"is_self"`
	// Friend 决定前端能做什么：好友才能发消息/看好友可见的动态
	Friend    bool  `json:"friend"`
	PostCount int   `json:"post_count"`
	CreatedAt int64 `json:"created_at"`
}

// handleUserProfile 按 uid 或别名查一个人的公开资料。
//
// 两条路径共用同一个渲染函数：`/api/users/{uid}` 和 `/api/users/by-alias/{alias}`。
// 公开开关关掉时**只给别名**：不是"隐藏部分字段"，而是整份资料不外露 ——
// 半遮半掩反而更容易让人以为有 bug。
func (s *Server) handleUserProfile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	viewer := uidFrom(r)

	var (
		target *User
		err    error
	)
	if uidStr := r.PathValue("uid"); uidStr != "" {
		var uid int64
		if uid, err = strconv.ParseInt(uidStr, 10, 64); err != nil {
			writeErr(w, 400, 1001, "uid 非法")
			return
		}
		target, err = s.store.GetUser(ctx, uid)
	} else if id := r.PathValue("id"); id != "" {
		// 按新账号 ID 查；90 天内的旧 ID 和旧 alias 也能落到同一个 uid。
		target, err = s.store.ResolveIdentifier(ctx, id)
	} else {
		// 旧客户端会继续打 by-alias：停用后不再解析任何 alias，
		// 直接给升级提示，避免“看起来还在用旧 ID”的错觉。
		if s.store.legacyAliasDisabledNow() {
			writeErr(w, 410, 4009, ErrLegacyAliasDisabled.Error())
			return
		}
		target, err = s.store.ResolveIdentifier(ctx, r.PathValue("alias"))
	}
	if err != nil || target == nil {
		if errors.Is(err, ErrLegacyAliasDisabled) {
			writeLookupErr(w, err)
			return
		}
		writeErr(w, 404, 4001, "找不到这个用户")
		return
	}

	viewerUser, _ := s.store.GetUser(ctx, viewer)
	// 本人永远看得见自己的全部资料，和开关无关 —— 否则改完开关自己都看不见了
	isSelf := target.UID == viewer
	friend := false
	if !isSelf {
		friend, _ = s.store.AreFriends(ctx, viewer, target.UID)
	}

	out := publicProfile{
		UID:       target.UID,
		Alias:     target.Alias,
		CustomID:  target.CustomID,
		Public:    target.ProfilePublic,
		IsSelf:    isSelf,
		Friend:    friend,
		CreatedAt: target.CreatedAt,
	}
	if isSelf || target.ProfilePublic {
		out.DisplayName = target.DisplayName
		out.Avatar = target.Avatar
		out.Bio = target.Bio
	}
	// 动态条数：只数这个查看者**有权看到**的那些，免得"资料页写 20 条、点进去只有 3 条"
	var n int
	// 三个分支要按「谁在看」写清楚：本人看全部（含私密），好友看公开 + 好友可见，
	// 非好友只看公开。早先漏了「本人也能看私密」，资料页的条数会比点进去少。
	_ = s.store.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM posts p
 WHERE p.author_uid = ?
   AND (
        p.author_uid = ?
     OR p.visibility = 1
     OR (p.visibility = 0 AND ? = 1)
   )`, target.UID, viewer, boolInt(friend || isSelf)).Scan(&n)
	out.PostCount = n

	// 同一个人重复请求时不必每次重算；顺手把查看者的昵称也带回去，
	// 前端从会话列表进来时可以直接用，不用再单独查一次自己。
	if viewerUser != nil {
		w.Header().Set("x-viewer-alias", viewerUser.Alias)
	}
	writeJSON(w, 200, out)
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

type resolveReq struct {
	Alias string `json:"alias"`
}

func (s *Server) handleResolve(w http.ResponseWriter, r *http.Request) {
	var req resolveReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	p, err := s.store.ResolveIdentifier(r.Context(), req.Alias)
	if err != nil {
		writeLookupErr(w, err)
		return
	}
	if p.UID == uidFrom(r) {
		writeErr(w, 400, 4003, "不能和自己聊天")
		return
	}
	writeJSON(w, 200, map[string]any{
		"uid":          p.UID,
		"alias":        p.Alias,
		"custom_id":    p.CustomID,
		"display_name": p.DisplayName,
	})
}

func (s *Server) handleConversations(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListConversations(r.Context(), uidFrom(r))
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"conversations": list})
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	// 以前这里只按 cid 查：单聊的 cid 就是 c2c_<小uid>_<大uid>，猜得出来，
	// 于是任何登录用户都能读别人的对话。
	// 分页和增量都从这里过，新参数没有第二条绕开鉴权的路。
	if !s.authorizeConversation(w, r, cid) {
		return
	}

	q := r.URL.Query()
	// 空的 after_seq= 和老代码一样当没带（旧行为就是按 0 处理），
	// 这样旧客户端就算把空参数拼进来也不会被新参数校验误伤。
	hasAfter := strings.TrimSpace(q.Get("after_seq")) != ""
	_, hasLatest := q["latest"]
	_, hasBefore := q["before_seq"]
	_, hasLimit := q["limit"]

	// 旧模式：after_seq 增量追新。语义一个字都不动 —— 升序、200 上限、
	// 回包不出现 has_more，老客户端的断言不会被新字段扰动。
	// 什么新参数都没带的老请求（连 after_seq 都没有）也走这条，行为保持"从头取 200 条"。
	if hasAfter || (!hasLatest && !hasBefore && !hasLimit) {
		if hasAfter && (hasLatest || hasBefore) {
			// 一边要追新一边要往前翻，方向矛盾，客户端拼错了。别猜，直接拒绝。
			writeErr(w, 400, 1001, "after_seq 不能和 latest / before_seq 同时使用")
			return
		}
		var after int64
		if v := q.Get("after_seq"); v != "" {
			after, _ = strconv.ParseInt(v, 10, 64)
		}
		msgs, err := s.store.MessagesAfter(r.Context(), cid, after, maxMessagePage)
		if err != nil {
			writeErr(w, 500, 5001, "服务端错误")
			return
		}
		maxSeq, _ := s.store.MaxSeq(r.Context(), cid)
		writeJSON(w, 200, map[string]any{
			"messages": msgs,
			"max_seq":  maxSeq,
			"cid":      cid,
		})
		return
	}

	// 分页模式：latest=1 取最新一页，before_seq=S 往前翻一页。
	limit, ok := pageLimit(q)
	if !ok {
		writeErr(w, 400, 1001, "limit 必须是正整数，上限 200")
		return
	}
	latest, ok := pageLatest(q)
	if !ok {
		writeErr(w, 400, 1001, "latest 只能是 1 或 0")
		return
	}
	var beforeSeq int64
	hasBeforeSeq := false
	if v := strings.TrimSpace(q.Get("before_seq")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeErr(w, 400, 1001, "before_seq 必须是非负整数")
			return
		}
		beforeSeq, hasBeforeSeq = n, true
	}
	if latest && hasBeforeSeq {
		writeErr(w, 400, 1001, "latest 和 before_seq 不能同时使用")
		return
	}

	ctx := r.Context()
	var (
		msgs    []Message
		hasMore bool
		err     error
	)
	switch {
	case hasBeforeSeq && beforeSeq == 0:
		// seq 从 1 开始，"第 0 条之前"就是空页。这里不报 400：
		// 客户端翻到最早一页后自然会算出 0，回错误只会让它卡在加载中。
		msgs, hasMore = []Message{}, false
	case hasBeforeSeq:
		msgs, hasMore, err = s.store.MessagesBefore(ctx, cid, beforeSeq, limit)
	default:
		// latest=1，或只给了 limit：都按"最新一页"理解。
		msgs, hasMore, err = s.store.MessagesLatest(ctx, cid, limit)
	}
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	maxSeq, _ := s.store.MaxSeq(ctx, cid)
	writeJSON(w, 200, map[string]any{
		"messages": msgs,
		"max_seq":  maxSeq,
		"cid":      cid,
		// 分页模式才有：老模式不带这个字段，旧客户端的字段断言不受影响。
		"has_more": hasMore,
	})
}

// pageLimit 解析分页的 limit：缺省/空值按 200，非数字、0、负数报错（ok=false）。
// 超过上限不报错，直接夹到 200 —— 和 after_seq 模式一直以来的夹法一致，
// 客户端多传一点不该把整页打成 400。
func pageLimit(q url.Values) (int, bool) {
	v := strings.TrimSpace(q.Get("limit"))
	if v == "" {
		return maxMessagePage, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, false
	}
	if n > maxMessagePage {
		n = maxMessagePage
	}
	return n, true
}

// pageLatest 解析 latest：1 / true / 空值算真，0 / false 算假，别的值报错。
func pageLatest(q url.Values) (bool, bool) {
	if _, present := q["latest"]; !present {
		return false, true
	}
	switch strings.ToLower(strings.TrimSpace(q.Get("latest"))) {
	case "", "1", "true":
		return true, true
	case "0", "false":
		return false, true
	}
	return false, false
}

// ─── 设备 ────────────────────────────────────────────────

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListDevices(r.Context(), uidFrom(r))
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"devices": list})
}

func (s *Server) handleRemoveDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.store.RemoveDevice(r.Context(), uidFrom(r), id); err != nil {
		writeErr(w, 404, 4004, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// ─── 好友 ────────────────────────────────────────────────

func (s *Server) handleFriends(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListFriends(r.Context(), uidFrom(r))
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"friends": list})
}

type friendReqBody struct {
	ToUID   int64  `json:"to_uid"`
	Alias   string `json:"alias"`
	Message string `json:"message"`
}

func (s *Server) handleSendRequest(w http.ResponseWriter, r *http.Request) {
	var b friendReqBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	toUID := b.ToUID
	if toUID == 0 && b.Alias != "" {
		p, err := s.store.ResolveIdentifier(r.Context(), b.Alias)
		if err != nil {
			writeLookupErr(w, err)
			return
		}
		toUID = p.UID
	}
	if toUID == 0 {
		writeErr(w, 400, 1002, "需要 to_uid 或 alias")
		return
	}

	req, err := s.store.SendFriendRequest(r.Context(), uidFrom(r), toUID, b.Message)
	switch err {
	case nil:
		// 对方在线就立刻推一下，不用等下次刷新
		if req != nil && req.ID > 0 {
			me, _ := s.store.GetUser(r.Context(), uidFrom(r))
			if me != nil {
				s.hub.pushTo(toUID, Frame{
					Cmd: PushFriendReq,
					Data: mustJSON(map[string]any{
						"request_id": req.ID, "from_uid": me.UID,
						"from_alias": me.Alias, "from_name": me.DisplayName,
						"message": req.Message,
					}),
				})
			}
		}
		writeJSON(w, 200, map[string]any{"ok": true, "request": req})
	case ErrAlreadyFriend:
		writeErr(w, 409, 4005, err.Error())
	case ErrRequestPending:
		writeErr(w, 409, 4006, err.Error())
	case ErrBlocked:
		// 被对方拉黑时不给明确反馈，避免变成探测工具
		writeJSON(w, 200, map[string]any{"ok": true, "request": req})
	case ErrSelfChat:
		writeErr(w, 400, 4003, err.Error())
	default:
		writeErr(w, 500, 5001, "服务端错误")
	}
}

func (s *Server) handleListRequests(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListFriendRequests(r.Context(), uidFrom(r))
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"requests": list})
}

func (s *Server) handleAcceptRequest(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, 1001, "申请 ID 非法")
		return
	}
	ok, err := s.store.AcceptFriendRequest(r.Context(), id, uidFrom(r))
	if errors.Is(err, ErrForbidden) {
		writeErr(w, 403, 4011, "只有接收人可以接受申请")
		return
	}
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	if ok {
		var sender int64
		if s.store.db.QueryRowContext(r.Context(), `SELECT from_uid FROM friend_requests WHERE id = ?`, id).Scan(&sender) == nil {
			s.hub.pushTo(sender, Frame{Cmd: PushEvents, Data: mustJSON(map[string]any{"reason": "friend_changed"})})
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "changed": ok})
}

func (s *Server) handleRejectRequest(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, 1001, "申请 ID 非法")
		return
	}
	if err := s.store.RejectFriendRequest(r.Context(), id, uidFrom(r)); err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleDeleteFriend(w http.ResponseWriter, r *http.Request) {
	peer, err := strconv.ParseInt(r.PathValue("uid"), 10, 64)
	if err != nil {
		writeErr(w, 400, 1001, "uid 非法")
		return
	}
	if err := s.store.DeleteFriend(r.Context(), uidFrom(r), peer); err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	for _, uid := range []int64{uidFrom(r), peer} {
		s.hub.pushTo(uid, Frame{Cmd: PushEvents, Data: mustJSON(map[string]any{"reason": "friend_changed"})})
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

type patchFriendBody struct {
	Remark    *string `json:"remark"`
	IsStarred *bool   `json:"is_starred"`
	IsMuted   *bool   `json:"is_muted"`
}

func (s *Server) handlePatchFriend(w http.ResponseWriter, r *http.Request) {
	peer, err := strconv.ParseInt(r.PathValue("uid"), 10, 64)
	if err != nil {
		writeErr(w, 400, 1001, "uid 非法")
		return
	}
	var b patchFriendBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if err := s.store.UpdateFriend(r.Context(), uidFrom(r), peer, b.Remark, b.IsStarred, b.IsMuted); err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// ─── 黑名单 ──────────────────────────────────────────────

func (s *Server) handleBlocks(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListBlocks(r.Context(), uidFrom(r))
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"blocks": list})
}

type blockBody struct {
	UID   int64  `json:"uid"`
	Alias string `json:"alias"`
}

func (s *Server) handleBlock(w http.ResponseWriter, r *http.Request) {
	var b blockBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	target := b.UID
	if target == 0 && b.Alias != "" {
		p, err := s.store.ResolveIdentifier(r.Context(), b.Alias)
		if err != nil {
			writeLookupErr(w, err)
			return
		}
		target = p.UID
	}
	if target == 0 {
		writeErr(w, 400, 1002, "需要 uid 或 alias")
		return
	}
	if err := s.store.Block(r.Context(), uidFrom(r), target); err != nil {
		writeErr(w, 400, 4003, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleUnblock(w http.ResponseWriter, r *http.Request) {
	target, err := strconv.ParseInt(r.PathValue("uid"), 10, 64)
	if err != nil {
		writeErr(w, 400, 1001, "uid 非法")
		return
	}
	if err := s.store.Unblock(r.Context(), uidFrom(r), target); err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// ─── 会话状态 ────────────────────────────────────────────

type readBody struct {
	Seq int64 `json:"seq"`
}

func (s *Server) handleMarkRead(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	// 不校验的话，谁都能往任意 cid 上写自己的已读位置（会在
	// user_conversations 里凭空造行，也等于确认"这个会话存在"）。
	if !s.authorizeConversation(w, r, cid) {
		return
	}
	var b readBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if err := s.store.MarkRead(r.Context(), uidFrom(r), cid, b.Seq); err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	st, _ := s.store.GetConversationState(r.Context(), uidFrom(r), cid)
	total, _ := s.store.TotalUnread(r.Context(), uidFrom(r))

	// 推给自己的其他设备：你在手机上读了，PC 的红点也该消失。
	// 当前设备已经通过 HTTP 响应拿到同样的值，收到重复推送是幂等的。
	s.hub.pushTo(uidFrom(r), Frame{
		Cmd: PushReadSync,
		Data: mustJSON(map[string]any{
			"cid":           cid,
			"last_read_seq": st.LastReadSeq,
			"unread":        st.Unread,
			"total_unread":  total,
		}),
	})

	writeJSON(w, 200, map[string]any{"ok": true, "state": st, "total_unread": total})
}

type patchConvBody struct {
	IsPinned *bool `json:"is_pinned"`
	IsMuted  *bool `json:"is_muted"`
	Hidden   *bool `json:"hidden"`
}

func (s *Server) handlePatchConversation(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	var b patchConvBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if err := s.store.SetConversationFlags(r.Context(), uidFrom(r), cid, b.IsPinned, b.IsMuted, b.Hidden); err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	st, _ := s.store.GetConversationState(r.Context(), uidFrom(r), cid)
	writeJSON(w, 200, map[string]any{"ok": true, "state": st})
}

// ─── 离线事件同步 ────────────────────────────────────────
//
// 客户端持有一个 last_event_id。登录/重连后拉一次，
// 把离线期间错过的"好友变更、会话变更"补上。
// 消息不在这个通道里——消息有自己的 seq。
func (s *Server) handlePullEvents(w http.ResponseWriter, r *http.Request) {
	var after int64
	if v := r.URL.Query().Get("after_id"); v != "" {
		after, _ = strconv.ParseInt(v, 10, 64)
	}
	events, cursor, err := s.store.PullEvents(r.Context(), uidFrom(r), after, 100)
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}

	// 有新事件就顺手提醒一下在线端，让它立刻刷新
	if len(events) > 0 {
		s.hub.pushTo(uidFrom(r), Frame{
			Cmd:  PushEvents,
			Data: mustJSON(map[string]any{"count": len(events)}),
		})
	}

	writeJSON(w, 200, map[string]any{
		"events":        events,
		"next_after_id": cursor,
		"server_time":   time.Now().UnixMilli(),
	})
}

// ─── 群 ──────────────────────────────────────────────────

func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListGroups(r.Context(), uidFrom(r))
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"groups": list})
}

type createGroupBody struct {
	Name    string  `json:"name"`
	Members []int64 `json:"members"`
}

func (s *Server) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	var b createGroupBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	g, err := s.store.CreateGroup(r.Context(), uidFrom(r), b.Name, b.Members)
	if err != nil {
		writeErr(w, 400, 4003, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "group": g})
}

// handleGroupByRef 按短码 / 群号 / grp_N 查群。
//
// 为什么需要：聊天机器人的外部接入方手里只有"群短码"或"群号"，
// 它们不该被要求知道 `grp_<自增id>` 这种内部坐标。
func (s *Server) handleGroupByRef(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("ref")
	g, err := s.store.ResolveGroup(r.Context(), ref)
	if err != nil {
		writeErr(w, 404, 4007, "找不到这个群")
		return
	}
	// 顺手指回 cid，调用方一般要拿它直接发消息
	full, _ := s.store.GetGroup(r.Context(), g.ID, uidFrom(r))
	writeJSON(w, 200, map[string]any{
		"ok":    true,
		"cid":   fmt.Sprintf("grp_%d", g.ID),
		"group": full,
	})
}

func (s *Server) handleGetGroup(w http.ResponseWriter, r *http.Request) {
	gid, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, 1001, "群 ID 非法")
		return
	}
	g, err := s.store.GetGroup(r.Context(), gid, uidFrom(r))
	if err != nil {
		writeErr(w, 404, 4007, err.Error())
		return
	}
	writeJSON(w, 200, g)
}

func (s *Server) handleGroupMembers(w http.ResponseWriter, r *http.Request) {
	gid, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	list, err := s.store.ListMembers(r.Context(), gid)
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"members": list})
}

type inviteBody struct {
	Members []int64  `json:"members"`
	Aliases []string `json:"aliases"`
	Message string   `json:"message"`
}

func (s *Server) handleInvite(w http.ResponseWriter, r *http.Request) {
	gid, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var b inviteBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	uids := append([]int64{}, b.Members...)
	for _, alias := range b.Aliases {
		p, err := s.store.ResolveIdentifier(r.Context(), alias)
		if err != nil {
			writeLookupErr(w, err)
			return
		}
		uids = append(uids, p.UID)
	}
	// 现在是「发邀请」而不是「直接拉人」：对方同意之后才真正入群。
	// 直接塞人的问题很具体 —— 被拉的人一觉醒来发现自己在一个陌生群里，还得自己退。
	invited, err := s.store.InviteToGroup(r.Context(), gid, uidFrom(r), uids, b.Message)
	if err != nil {
		writeErr(w, 400, 4003, err.Error())
		return
	}
	// 让被邀请人的客户端尽快知道有新邀请（离线时靠 /api/group-invites 拉）
	for _, uid := range invited {
		s.hub.pushTo(uid, Frame{Cmd: PushEvents, Data: mustJSON(map[string]any{"reason": "group_invite"})})
	}
	s.hub.pushTo(uidFrom(r), Frame{Cmd: PushEvents, Data: mustJSON(map[string]any{"reason": "group_invite_sent"})})
	writeJSON(w, 200, map[string]any{"ok": true, "invited": invited, "count": len(invited)})
}

// handleGroupInvites 我收到的待处理群邀请。
func (s *Server) handleGroupInvites(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListGroupInvites(r.Context(), uidFrom(r))
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"invites": list, "count": len(list)})
}

// handleAnswerGroupInvite 同意 / 拒绝。同意时真正入群。
func (s *Server) handleAnswerGroupInvite(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, 1001, "邀请 ID 非法")
		return
	}
	accept := strings.HasSuffix(r.URL.Path, "/accept")
	g, err := s.store.AnswerGroupInvite(r.Context(), id, uidFrom(r), accept)
	if err != nil {
		writeErr(w, 400, 4003, err.Error())
		return
	}
	if accept {
		// 群成员变了，通知一下（对方会重拉会话列表）
		s.hub.pushTo(uidFrom(r), Frame{Cmd: PushEvents, Data: mustJSON(map[string]any{"reason": "group_joined"})})
	}
	writeJSON(w, 200, map[string]any{"ok": true, "accepted": accept, "group": g})
}

func (s *Server) handleKick(w http.ResponseWriter, r *http.Request) {
	gid, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	target, err := strconv.ParseInt(r.PathValue("uid"), 10, 64)
	if err != nil {
		writeErr(w, 400, 1001, "uid 非法")
		return
	}
	blacklist := r.URL.Query().Get("blacklist") == "1"
	if err := s.store.KickMember(r.Context(), gid, uidFrom(r), target, blacklist); err != nil {
		writeErr(w, 403, 4008, err.Error())
		return
	}
	s.hub.pushTo(target, Frame{Cmd: PushEvents, Data: mustJSON(map[string]any{"reason": "kicked", "gid": gid})})
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleLeaveGroup(w http.ResponseWriter, r *http.Request) {
	gid, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.store.LeaveGroup(r.Context(), gid, uidFrom(r)); err != nil {
		writeErr(w, 400, 4003, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

type setAdminBody struct {
	UID int64 `json:"uid"`
	On  bool  `json:"on"`
}

func (s *Server) handleSetAdmin(w http.ResponseWriter, r *http.Request) {
	gid, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var b setAdminBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if err := s.store.SetAdmin(r.Context(), gid, uidFrom(r), b.UID, b.On); err != nil {
		writeErr(w, 403, 4009, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

type muteBody struct {
	UID      int64 `json:"uid"`
	Duration int64 `json:"duration_sec"` // 0 表示解除
}

func (s *Server) handleMute(w http.ResponseWriter, r *http.Request) {
	gid, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var b muteBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	until := int64(0)
	if b.Duration > 0 {
		until = nowMs() + b.Duration*1000
	}
	if err := s.store.MuteMember(r.Context(), gid, uidFrom(r), b.UID, until); err != nil {
		writeErr(w, 403, 4009, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "mute_until": until})
}

type muteAllBody struct {
	On bool `json:"on"`
}

func (s *Server) handleMuteAll(w http.ResponseWriter, r *http.Request) {
	gid, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var b muteAllBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if err := s.store.SetGroupMuteAll(r.Context(), gid, uidFrom(r), b.On); err != nil {
		writeErr(w, 403, 4009, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

type transferBody struct {
	UID int64 `json:"uid"`
}

func (s *Server) handleTransfer(w http.ResponseWriter, r *http.Request) {
	gid, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var b transferBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if err := s.store.TransferOwner(r.Context(), gid, uidFrom(r), b.UID); err != nil {
		writeErr(w, 403, 4009, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleDismiss(w http.ResponseWriter, r *http.Request) {
	gid, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	members, _ := s.store.conversationMembers(r.Context(), GroupCID(gid))
	if err := s.store.DismissGroup(r.Context(), gid, uidFrom(r)); err != nil {
		writeErr(w, 403, 4009, err.Error())
		return
	}
	for _, uid := range members {
		s.hub.pushTo(uid, Frame{Cmd: PushEvents, Data: mustJSON(map[string]any{"reason": "group_dismissed"})})
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// ─── 撤回 ────────────────────────────────────────────────

func (s *Server) handleRecall(w http.ResponseWriter, r *http.Request) {
	msgID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, 1001, "消息 ID 非法")
		return
	}
	cid := r.URL.Query().Get("cid")
	if cid == "" {
		writeErr(w, 400, 1002, "需要 cid")
		return
	}
	// 撤回也要先过会话授权：否则局外人拿着猜出来的 msg_id 就能拿到
	// "撤回成功/消息不存在" 这种存在性信号，还能替别人广播撤回。
	if !s.authorizeConversation(w, r, cid) {
		return
	}

	m, err := s.store.RecallMessage(r.Context(), cid, uidFrom(r), msgID)
	switch err {
	case nil:
	case ErrRecallWindow, ErrRecallPerm:
		writeErr(w, 403, 4010, err.Error())
		return
	default:
		writeErr(w, 400, 4003, err.Error())
		return
	}

	// 广播给会话内所有人（含自己其他设备）
	payload := RecallPayload(m, uidFrom(r))
	members, _ := s.store.conversationMembers(r.Context(), cid)
	for _, uid := range members {
		s.hub.pushTo(uid, Frame{Cmd: PushRecall, Data: mustJSON(payload)})
	}

	writeJSON(w, 200, map[string]any{"ok": true, "payload": payload})
}

// ─── 文件 ────────────────────────────────────────────────

type fileCheckBody struct {
	MD5  string `json:"md5"`
	Size int64  `json:"size"`
}

// handleFileCheck 秒传检查。命中就能跳过上传，直接发消息。
func (s *Server) handleFileCheck(w http.ResponseWriter, r *http.Request) {
	var b fileCheckBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if b.MD5 == "" || b.Size <= 0 {
		writeErr(w, 400, 1002, "需要 md5 和 size")
		return
	}
	m, err := s.store.fileByMD5(r.Context(), strings.ToLower(b.MD5), b.Size)
	if err != nil {
		writeJSON(w, 200, map[string]any{"hit": false})
		return
	}
	// 秒传只对"本来就能看到这个文件的人"生效。
	// 命中本身就是一个存在性信号：拿着 md5+size 来问，等于在探"服务器上有没有
	// 这张图"。上传者本人不受影响（自己的图照旧秒传），会话里看得到的、自己的
	// 头像也照旧；其余一律按未命中处理，客户端会老老实实重新上传一份。
	ok, err := s.store.CanReadFile(r.Context(), m.ID, uidFrom(r))
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	if !ok {
		writeJSON(w, 200, map[string]any{"hit": false})
		return
	}
	file, err := s.files.open(m.ID)
	if err != nil {
		writeJSON(w, 200, map[string]any{"hit": false})
		return
	}
	_ = file.Close()
	writeJSON(w, 200, map[string]any{"hit": true, "file": m})
}

// handleFileUpload 接收 multipart/form-data。
// 字段：file（必填）、md5（可选，传了就校验）、width/height/duration（可选元信息）
func (s *Server) handleFileUpload(w http.ResponseWriter, r *http.Request) {
	// 为表单边界及元信息留少量空间。即使客户端不提供 Content-Length，也限制读取量。
	const formAllowance = 256 << 10
	const fileMemory = 256 << 10
	maxBody := s.files.maxBytes + formAllowance
	if r.ContentLength > maxBody {
		writeErr(w, http.StatusRequestEntityTooLarge, 1006, "上传请求超过大小上限")
		return
	}
	// 上传不排队，也不持有数据库连接。达到上限时给聊天和其他请求留出资源。
	select {
	case s.files.uploads <- struct{}{}:
		defer func() { <-s.files.uploads }()
	default:
		w.Header().Set("Retry-After", "2")
		writeErr(w, http.StatusServiceUnavailable, 5003, "上传繁忙，请稍后重试")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseMultipartForm(fileMemory); err != nil {
		var bodyLimit *http.MaxBytesError
		if errors.As(err, &bodyLimit) {
			writeErr(w, http.StatusRequestEntityTooLarge, 1006, "上传请求超过大小上限")
			return
		}
		writeErr(w, 400, 1004, "上传格式错误")
		return
	}
	defer r.MultipartForm.RemoveAll()
	fh, hdr, err := r.FormFile("file")
	if err != nil {
		writeErr(w, 400, 1005, "缺少 file 字段")
		return
	}
	defer fh.Close()

	s.files.mu.Lock()
	defer s.files.mu.Unlock()
	if err := s.finishEvictions(r.Context()); err != nil {
		writeErr(w, 503, 5003, "附件清理尚未完成")
		return
	}
	expected := r.FormValue("md5")
	id, gotMD5, size, err := s.files.put(fh, expected, func(id, md5 string, size int64) (string, error) {
		existing, err := s.store.fileByMD5(r.Context(), md5, size)
		if errors.Is(err, ErrFileNotFound) {
			return id, nil
		}
		if err != nil {
			return "", err
		}
		// Keep old message references and respect the existing dedup index.
		if existing.ID == id || existing.ID == id[:18] {
			return existing.ID, nil
		}
		return "", errors.New("附件摘要不一致")
	})
	if err != nil {
		switch err {
		case ErrFileTooLarge:
			writeErr(w, 413, 1006, "文件超过大小上限")
		default:
			writeErr(w, 400, 1007, err.Error())
		}
		return
	}

	name := ""
	if hdr != nil {
		name = hdr.Filename
	}
	meta := &FileMeta{
		ID:       id,
		MD5:      gotMD5,
		Size:     size,
		Mime:     GuessMime(name),
		Width:    atoiDefault(r.FormValue("width"), 0),
		Height:   atoiDefault(r.FormValue("height"), 0),
		Duration: atoiDefault(r.FormValue("duration"), 0),
		// 记下是谁传的：下载和秒传都要靠它判"这是不是你的文件"。
		// 同一份字节被别人重传时不覆盖（SaveFileMeta 里的 CASE）。
		UploaderUID: uidFrom(r),
	}
	if err := s.store.SaveFileMeta(r.Context(), meta); err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	if s.storageWake != nil {
		select {
		case s.storageWake <- struct{}{}:
		default:
		}
	}
	slog.Info("file uploaded", "id", id, "size", size, "mime", meta.Mime)
	writeJSON(w, 200, map[string]any{"ok": true, "file": meta})
}

// inlineMime 判断这种类型能不能让浏览器内联渲染。
//
// 用白名单而不是黑名单：text/html、image/svg+xml、application/xhtml+xml 内联
// 在浏览器里就是同源脚本执行（SVG 也能带 <script>）。猜错的代价是一张图变成
// 下载，猜"放行"的代价是被打 XSS —— 所以只放行确定的媒体类型。
func inlineMime(m string) bool {
	m = strings.ToLower(strings.TrimSpace(strings.SplitN(m, ";", 2)[0]))
	switch m {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp":
		return true
	}
	return strings.HasPrefix(m, "audio/") || strings.HasPrefix(m, "video/")
}

// handleFileDownload 直接把字节流出去。
// M3 是单机本地存储，没有签名 URL、没有 CDN——那是上量之后的事。
//
// 授权：谁能看这个文件由 Store.CanReadFile 判（上传者 / 会话消息引用 /
// 公开头像 / 我能看到的动态）。拒绝时统一回 404 —— 回 403 等于告诉探测者
// "这个 file_id 是真的，只是不给你看"，那正好把存在性泄出去。
func (s *Server) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	meta, err := s.store.fileByID(r.Context(), id)
	if err != nil {
		// 附件被存储清理后行和 blob 都没了。普通 404 还可能是无权限
		// 或从未存在，只有清理记录才能确定是「已清理」。
		if evicted, qerr := s.store.WasEvicted(r.Context(), id); qerr == nil && evicted {
			// 已清理也要过权限：无关账号只能看到普通 404。
			if can, aerr := s.store.CanReadEvictedFile(r.Context(), id, uidFrom(r)); aerr == nil && can {
				writeErr(w, 410, 4010, "附件已清理")
				return
			}
		}
		writeErr(w, 404, 4006, "文件不存在")
		return
	}
	ok, err := s.store.CanReadFile(r.Context(), id, uidFrom(r))
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	if !ok {
		writeErr(w, 404, 4006, "文件不存在")
		return
	}
	fh, err := s.files.open(id)
	if err != nil {
		writeErr(w, 404, 4006, "文件已丢失")
		return
	}
	defer fh.Close()

	ct := meta.Mime
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	// 不许客户端/浏览器自己猜类型：猜出来的 text/html 就是同源 XSS。
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if inlineMime(ct) {
		w.Header().Set("Content-Disposition", `inline; filename="`+id+`"`)
	} else {
		// 不在白名单里的一律当附件下载，不给"在浏览器里渲染"的机会
		w.Header().Set("Content-Disposition", `attachment; filename="`+id+`"`)
	}
	w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	if _, err := io.Copy(w, fh); err != nil {
		slog.Warn("file stream interrupted", "id", id, "err", err)
	}
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// ─── 群资料编辑 ──────────────────────────────────────────

type patchGroupBody struct {
	Name   *string `json:"name"`
	Notice *string `json:"notice"`
	Avatar *string `json:"avatar"`
}

func (s *Server) handlePatchGroup(w http.ResponseWriter, r *http.Request) {
	gid, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var b patchGroupBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if b.Avatar != nil {
		avatar := strings.TrimSpace(*b.Avatar)
		if len(avatar) > 64 {
			writeErr(w, 400, 4008, "群头像过长")
			return
		}
		if strings.HasPrefix(avatar, "f_") {
			ok, err := s.store.CanReadFile(r.Context(), avatar, uidFrom(r))
			if err != nil || !ok {
				writeErr(w, 400, 4008, "头像文件不可用")
				return
			}
		}
		b.Avatar = &avatar
	}
	if err := s.store.UpdateGroupProfile(r.Context(), gid, uidFrom(r), b.Name, b.Notice, b.Avatar); err != nil {
		writeErr(w, 403, 4009, err.Error())
		return
	}
	// 成员都该看到新群名
	members, _ := s.store.conversationMembers(r.Context(), GroupCID(gid))
	for _, uid := range members {
		s.hub.pushTo(uid, Frame{Cmd: PushEvents, Data: mustJSON(map[string]any{
			"reason": "group_profile", "gid": gid,
		})})
	}
	g, _ := s.store.GetGroup(r.Context(), gid, uidFrom(r))
	writeJSON(w, 200, map[string]any{"ok": true, "group": g})
}

// ─── 空间 ────────────────────────────────────────────────

func (s *Server) handleFeed(w http.ResponseWriter, r *http.Request) {
	var before int64
	if v := r.URL.Query().Get("before_id"); v != "" {
		before, _ = strconv.ParseInt(v, 10, 64)
	}
	scope := r.URL.Query().Get("scope")
	// author_uid 用于「从资料页看他的空间」
	var authorUID int64
	if v := r.URL.Query().Get("author_uid"); v != "" {
		authorUID, _ = strconv.ParseInt(v, 10, 64)
	}
	posts, err := s.store.Feed(r.Context(), uidFrom(r), before, 20, scope, authorUID)
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"posts": posts, "count": len(posts)})
}

type createPostBody struct {
	Content    string   `json:"content"`
	Images     []string `json:"images"`
	Visibility int      `json:"visibility"`
}

func (s *Server) handleCreatePost(w http.ResponseWriter, r *http.Request) {
	var b createPostBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	if len(b.Images) > 9 {
		writeErr(w, 400, 4003, "最多 9 张图")
		return
	}
	for _, id := range b.Images {
		ok, err := s.store.CanReadFile(r.Context(), id, uidFrom(r))
		if err != nil || !ok {
			writeErr(w, 400, 4008, "图片文件不可用")
			return
		}
	}
	p, err := s.store.CreatePost(r.Context(), uidFrom(r), b.Content, b.Images, b.Visibility)
	if err != nil {
		writeErr(w, 400, 4003, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "post": p})
}

func (s *Server) handleDeletePost(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.store.DeletePost(r.Context(), uidFrom(r), id); err != nil {
		code := 4003
		status := 400
		if err == ErrPostNoPerm {
			status, code = 403, 4011
		}
		writeErr(w, status, code, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleLike(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	visible, err := s.store.canViewPost(r.Context(), uidFrom(r), id)
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	if !visible {
		writeErr(w, 404, 4004, "动态不可访问")
		return
	}
	liked := true
	var count int
	if r.Method == http.MethodPut {
		count, err = s.store.likePost(r.Context(), uidFrom(r), id)
	} else {
		liked, count, err = s.store.ToggleLike(r.Context(), uidFrom(r), id)
	}
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "liked": liked, "like_count": count})
}

func (s *Server) handleComments(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	visible, err := s.store.canViewPost(r.Context(), uidFrom(r), id)
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	if !visible {
		writeErr(w, 404, 4004, "动态不可访问")
		return
	}
	const pageSize = 100
	after, _ := strconv.ParseInt(r.URL.Query().Get("after_id"), 10, 64)
	list, err := s.store.commentsAfter(r.Context(), id, uidFrom(r), after, pageSize+1)
	if err != nil {
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	more := len(list) > pageSize
	if more {
		list = list[:pageSize]
	}
	if len(list) > 0 {
		after = list[len(list)-1].ID
	}
	writeJSON(w, 200, map[string]any{"comments": list, "has_more": more, "next_after_id": after})
}

type commentBody struct {
	Content string `json:"content"`
	ReplyTo *int64 `json:"reply_to"`
}

func (s *Server) handleAddComment(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var b commentBody
	if err := decode(r, &b); err != nil {
		writeErr(w, 400, 1001, "请求体格式错误")
		return
	}
	c, err := s.store.addCommentReply(r.Context(), uidFrom(r), id, b.Content, b.ReplyTo)
	if err != nil {
		writeErr(w, 400, 4003, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "comment": c})
}

func (s *Server) handleDeleteComment(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.store.DeleteComment(r.Context(), uidFrom(r), id); err != nil {
		writeErr(w, 403, 4011, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
