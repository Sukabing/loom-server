package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// 版本标识。改里程碑时同步改这两个值，登录响应会带出去，
// 客户端能立刻看出「服务端是不是新的」。
const (
	AppVersion = "1.3.1"
	Milestone  = "M8"
)

type Server struct {
	store           *Store
	hub             *Hub
	files           *FileStore
	mobilePush      mobilePushProvider
	mobilePushWake  chan struct{}
	storageWake     chan struct{}
	attachmentLimit int64
	backupDir       string
	lastBackup      time.Time
	backupAttempt   time.Time
	storageStatusMu sync.Mutex
	storageStatusAt time.Time
	storageStatus   map[string]any
	// 上次统计失败的时刻。失败后不要每个请求都再撞一次 3s 超时：
	// 在缓存窗口内直接给 stale，让状态页保持"能打开、但知道自己旧了"。
	storageStatusFailedAt time.Time
	// 状态页快照的两个可调参数。零值 = 生产默认（15s 缓存 / 3s 统计超时），
	// 测试会把它们调小来验证缓存命中与超时降级。
	statusCacheTTL     time.Duration
	statusStatsTimeout time.Duration

	// 在线状态的心跳判定窗口。零值 = presenceHeartbeatTTL。
	// 只用于测试，生产不需要改：窗口和 WS 心跳节奏是配套的。
	presenceTTL time.Duration

	// 输入状态只在内存里（见 typing.go）。懒初始化是因为测试里经常
	// 直接写 &Server{...}，不该强迫每个测试都记得初始化它。
	typingMgr   *TypingManager
	typingOnce  sync.Once
	typingClock func() time.Time // 只有测试会赋值，留空 = time.Now

	adminWebUI bool
	adminToken string    // 管理控制台令牌；空 = 控制台不可用
	startedAt  time.Time // 启动时刻，控制台用它算已运行多久
}

func main() {
	var (
		addr      = flag.String("addr", "0.0.0.0:18080", "监听地址（默认所有接口，Tailscale 与局域网都可达）")
		dbPath    = flag.String("db", "data/loom.db", "SQLite 文件路径")
		keygen    = flag.Bool("keygen", false, "管理员模式：生成密钥")
		count     = flag.Int("count", 1, "生成数量")
		names     = flag.String("names", "", "逗号分隔的显示名，如 alice,bob")
		list      = flag.Bool("list", false, "管理员模式：列出所有密钥状态")
		unbind    = flag.String("unbind", "", "管理员模式：按账号 ID 或 uid:<n> 解绑设备")
		revoke    = flag.String("revoke", "", "管理员模式：按账号 ID 或 uid:<n> 移除访问密钥（聊天记录保留）")
		revokeAll = flag.Bool("revoke-all", false, "管理员模式：收回全部密钥")
		logins    = flag.String("logins", "", "管理员：列出登录记录（账号 ID 或 uid:<n>，空或 - = 全部）")
		debug     = flag.Bool("debug", false, "输出调试日志")

		adminWebUI     = flag.Bool("admin-web-ui", false, "启用浏览器管理台（默认关闭，管理 API 始终可用）")
		adminTokenFile = flag.String("admin-token", "", "管理控制台令牌（缺省用环境变量 LOOM_ADMIN_TOKEN 或 data/admin-token 文件）")

		// M6 起固定单位置：一把密钥同一时刻只保持一个登录（新登录接管旧的）。
		// 参数留着是为了老启动脚本不报错，实际不再参与判断。
		maxDevices         = flag.Int("max-devices", 1, "（M6 起固定为 1）一把密钥只绑一个登录位置")
		devices            = flag.String("devices", "", "管理员：列出某账号 ID 或 uid:<n> 的已绑设备")
		rmDevice           = flag.String("rm-device", "", "管理员：删除设备，格式 账号ID或uid:<n>=设备ID")
		aliasCutover       = flag.Bool("alias-cutover", false, "管理员：停用旧 4 位 alias 的公开解析（需先预检与备份）")
		aliasCutoverDry    = flag.Bool("alias-cutover-dry-run", false, "管理员：只做切换预检，不写状态")
		aliasCutoverBackup = flag.String("alias-cutover-backup", "", "管理员：切换前必须提供的数据库备份文件")
		aliasRollback      = flag.Bool("alias-rollback", false, "管理员：恢复旧 alias 的公开解析")
		authMode           = flag.String("auth-mode", "", "管理员：设置认证模式 legacy/dual/custom_id")
		authCutoverDry     = flag.Bool("auth-cutover-dry-run", false, "管理员：认证迁移预检，不写状态")
		authRollback       = flag.Bool("auth-rollback", false, "管理员：认证模式回退到 legacy")
	)
	backupDir := flag.String("backup-dir", "", "每周备份目录（默认数据库同级的 backups）")
	attachmentLimit := flag.Int64("attachment-limit-bytes", defaultAttachmentLimit, "附件容量上限（字节）")
	flag.Parse()
	if *attachmentLimit <= 0 {
		fatal("附件容量上限必须大于零", nil)
	}
	if *backupDir == "" {
		*backupDir = filepath.Join(filepath.Dir(*dbPath), "backups")
	}

	lvl := slog.LevelInfo
	if *debug {
		lvl = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lvl})))

	if err := os.MkdirAll(filepath.Dir(*dbPath), 0o755); err != nil {
		fatal("创建数据目录失败", err)
	}
	store, err := OpenStore(*dbPath, *maxDevices)
	if err != nil {
		fatal("打开数据库失败", err)
	}
	defer store.Close()
	if store.legacyAliasDisabledNow() {
		slog.Info("身份解析：旧 4 位 alias 已停用，只接受账号 ID")
	} else {
		slog.Info("身份解析：旧 4 位 alias 仍可作为兼容寻址")
	}

	// ─── 管理员子命令 ───────────────────────────────────
	if *aliasCutover || *aliasCutoverDry {
		if err := RunAliasCutover(context.Background(), store, *dbPath, *aliasCutoverBackup, *aliasCutoverDry, os.Stdout); err != nil {
			fatal("旧 alias 切换失败", err)
		}
		return
	}
	if *aliasRollback {
		if err := RunAliasRollback(context.Background(), store); err != nil {
			fatal("恢复旧 alias 失败", err)
		}
		fmt.Println("已恢复旧 alias 的公开解析。重启服务端后生效。")
		return
	}
	if *authCutoverDry {
		if err := RunAuthCutover(context.Background(), store, authModeCustomID, true, os.Stdout); err != nil {
			fatal("认证迁移预检失败", err)
		}
		return
	}
	if *authMode != "" {
		if err := RunAuthCutover(context.Background(), store, *authMode, false, os.Stdout); err != nil {
			fatal("设置认证模式失败", err)
		}
		return
	}
	if *authRollback {
		if err := RunAuthCutover(context.Background(), store, authModeLegacy, false, os.Stdout); err != nil {
			fatal("认证模式回退失败", err)
		}
		return
	}
	if *keygen {
		runKeygen(store, *count, *names)
		return
	}
	if *list {
		runList(store)
		return
	}
	if *devices != "" {
		u, err := resolveAdminTarget(context.Background(), store, *devices)
		if err != nil {
			fatal("找不到该账号 ID", err)
		}
		list, err := store.ListDevices(context.Background(), u.UID)
		if err != nil {
			fatal("查询失败", err)
		}
		fmt.Printf("%s (@%s) 绑定的设备：\n", u.DisplayName, u.CustomID)
		for _, d := range list {
			fmt.Printf("  %-16s %-20s %-8s last_seen=%v\n",
				d["device_id"], d["device_name"], d["platform"], d["last_seen"])
		}
		return
	}
	if *rmDevice != "" {
		parts := strings.SplitN(*rmDevice, "=", 2)
		if len(parts) != 2 {
			fatal("格式应为 账号ID=设备ID", nil)
		}
		u, err := resolveAdminTarget(context.Background(), store, parts[0])
		if err != nil {
			fatal("找不到该账号 ID", err)
		}
		if err := store.RemoveDevice(context.Background(), u.UID, parts[1]); err != nil {
			fatal("删除设备失败", err)
		}
		fmt.Printf("已移除 %s 的设备 %s\n", parts[0], parts[1])
		return
	}
	if *unbind != "" {
		// 把该账号的所有设备都清掉。
		u, err := resolveAdminTarget(context.Background(), store, *unbind)
		if err != nil {
			fatal("找不到该账号 ID", err)
		}
		list, _ := store.ListDevices(context.Background(), u.UID)
		for _, d := range list {
			_ = store.RemoveDevice(context.Background(), u.UID, d["device_id"].(string))
		}
		fmt.Printf("已清空 %s 的所有设备绑定（%d 台）。\n", *unbind, len(list))
		return
	}
	if *revoke != "" {
		// 和 /admin/api/revoke 同一份存储逻辑：换 key_hash 占位值、吊销、
		// 推会话纪元、收尾登录记录。区别只在这条路没有服务进程的 hub，
		// 所以没法主动关连接；已打开的 WS 会在下一次读或心跳时
		// 过 sessionCurrent 发现撤销并断开（最迟 30 秒）。
		target, resolveErr := resolveAdminTarget(context.Background(), store, *revoke)
		if resolveErr != nil {
			fatal("找不到该账号 ID", resolveErr)
		}
		u, err := store.RemoveAccessKeyByUID(context.Background(), target.UID)
		switch {
		case errors.Is(err, ErrAliasNotFound):
			auditLog("remove_access_key", strconv.FormatInt(target.UID, 10), "not_found")
			fatal("找不到该账号 ID", err)
		case errors.Is(err, ErrAccessKeyRemoved):
			auditLog("remove_access_key", strconv.FormatInt(target.UID, 10), "already_removed")
			fmt.Printf("%s 的访问密钥已经移除过，无需重复操作。\n", *revoke)
			return
		case err != nil:
			auditLog("remove_access_key", strconv.FormatInt(target.UID, 10), "error")
			fatal("移除访问密钥失败", err)
		}
		auditLog("remove_access_key", strconv.FormatInt(u.UID, 10), "removed")
		fmt.Printf("已移除 %s（@%s）的访问密钥。旧密钥和现有登录已失效，聊天记录与账户历史保留。\n",
			u.DisplayName, u.CustomID)
		return
	}
	if *revokeAll {
		n, err := store.RevokeAllKeys(context.Background())
		if err != nil {
			fatal("收回失败", err)
		}
		fmt.Printf("已收回 %d 把密钥。\n", n)
		return
	}
	if *logins != "" {
		var uid int64
		if *logins != "-" {
			u, err := resolveAdminTarget(context.Background(), store, *logins)
			if err != nil {
				fatal("找不到该账号 ID", err)
			}
			uid = u.UID
		}
		list, err := store.ListLogins(context.Background(), uid, 100)
		if err != nil {
			fatal("查询失败", err)
		}
		for _, l := range list {
			fmt.Printf("  #%-4d %-6s %-16s %-15s %-8s %s\n",
				l.ID, l.CustomID, l.IP, l.DeviceName, l.StateText,
				time.UnixMilli(l.LoginAt).Format("01-02 15:04:05"))
		}
		return
	}

	// ─── 服务模式 ───────────────────────────────────────
	if err := checkLegacyAliasEnv(store.legacyAliasDisabledNow()); err != nil {
		fatal("身份解析配置冲突", err)
	}
	// 上线前最后一道闸：非开发环境必须显式配置签名密钥。
	// 放在管理员子命令之后 —— 那些命令只碰数据库，不需要 token 密钥。
	if err := CheckSecretConfig(); err != nil {
		fatal("拒绝启动", err)
	}
	fileStore, err := NewFileStore(filepath.Join(filepath.Dir(*dbPath), "files"), 64<<20)
	if err != nil {
		fatal("初始化文件目录失败", err)
	}
	// 管理令牌：显式参数 → 环境变量 → data/admin-token（没有就生成一个写进去）
	adminToken, adminTokenPath, adminNew, err := loadAdminToken(*adminTokenFile, *dbPath)
	if err != nil {
		fatal("准备管理令牌失败", err)
	}

	mobilePush, err := loadFCMPush()
	if err == nil && mobilePush == nil {
		mobilePush, err = loadXiaomiPush()
	}
	if err != nil {
		fatal("系统推送配置无效", err)
	}

	s := &Server{
		store:           store,
		hub:             NewHub(),
		files:           fileStore,
		adminToken:      adminToken,
		adminWebUI:      *adminWebUI,
		startedAt:       time.Now(),
		mobilePush:      mobilePush,
		storageWake:     make(chan struct{}, 1),
		attachmentLimit: *attachmentLimit,
		backupDir:       *backupDir,
	}

	if err := s.reconcileFiles(context.Background()); err != nil {
		fatal("恢复附件存储失败", err)
	}
	storageCtx, stopStorage := context.WithCancel(context.Background())
	defer stopStorage()
	storageDone := make(chan struct{})
	go func() {
		defer close(storageDone)
		s.runStorage(storageCtx)
	}()

	pushCtx, stopPush := context.WithCancel(context.Background())
	defer stopPush()
	if mobilePush != nil {
		s.mobilePushWake = make(chan struct{}, 1)
		go s.runMobilePush(pushCtx)
	}
	// 输入状态的过期清扫必须有后台这一步：惰性清扫只在有人查询/上报时
	// 才发生，而"发送者已经停了/掉线了"这件事没人会来主动问。
	go s.runTypingSweeper(pushCtx)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           s.routes(),
		MaxHeaderBytes:    16 << 10,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second, // WebSocket 升级会清除 HTTP 截止时间
		IdleTimeout:       30 * time.Second,
	}

	go func() {
		slog.Info("Loom 服务已启动", "addr", *addr, "db", *dbPath)
		for _, line := range reachableURLs(*addr) {
			slog.Info("可达地址", "url", line)
		}
		slog.Info("健康检查: GET /health")
		if s.adminToken != "" {
			base := "http://127.0.0.1:" + portOf(*addr)
			slog.Info("终端管理台", "command", "loom-server-tui --url "+base)
			if s.adminWebUI {
				slog.Info("浏览器管理台: " + base + "/admin")
			}
			if adminTokenPath != "" {
				if adminNew {
					slog.Info("管理令牌已生成", "path", adminTokenPath)
				} else {
					slog.Info("已读取管理令牌文件", "path", adminTokenPath)
				}
			}
		}
		listener, err := net.Listen("tcp", srv.Addr)
		if err != nil {
			fatal("监听失败", err)
		}
		if err := srv.Serve(newLimitedListener(listener, 64)); err != nil && err != http.ErrServerClosed {
			fatal("服务启动失败", err)
		}
	}()

	// 优雅退出
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	slog.Info("正在关闭…")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	stopStorage()
	select {
	case <-storageDone:
	case <-ctx.Done():
	}
	slog.Info("已关闭")
}

// resolveAdminTarget 只接受 custom ID；未领取 ID 的账号可用 uid:<n> 管理。
// 管理操作始终不接受旧 alias 或已退役的 ID history。
func resolveAdminTarget(ctx context.Context, store *Store, target string) (*User, error) {
	target = strings.TrimSpace(target)
	if strings.HasPrefix(strings.ToLower(target), "uid:") {
		uid, err := strconv.ParseInt(strings.TrimSpace(target[4:]), 10, 64)
		if err != nil || uid <= 0 {
			return nil, ErrAliasNotFound
		}
		return store.GetUser(ctx, uid)
	}
	id, err := NormalizeCustomID(target)
	if err != nil {
		return nil, ErrAliasNotFound
	}
	var uid int64
	if err := store.db.QueryRowContext(ctx, `SELECT uid FROM users WHERE custom_id = ?`, id).Scan(&uid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrAliasNotFound
		}
		return nil, err
	}
	return store.GetUser(ctx, uid)
}

// portOf 从监听地址里抠出端口，抠不出来就用默认值。
func portOf(listen string) string {
	if _, port, err := net.SplitHostPort(listen); err == nil && port != "" {
		return port
	}
	return "18080"
}

// reachableURLs 列出这台机器上别人可能用来访问服务的地址。
// 手机连电脑、Tailscale 组网、局域网直连，填的 IP 都不一样，
// 与其让用户自己 ip addr 翻，不如启动时打出来。
func reachableURLs(listen string) []string {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		port = "18080"
	}
	var out []string
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return []string{"http://127.0.0.1:" + port}
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() || ipnet.IP.To4() == nil {
			continue
		}
		ip := ipnet.IP.String()
		label := "http://" + ip + ":" + port
		if strings.HasPrefix(ip, "100.") {
			label += "   <- Tailscale，手机装了 Tailscale 就用这个"
		}
		out = append(out, label)
	}
	out = append(out, "http://127.0.0.1:"+port+"   <- 只在本机")
	return out
}

func fatal(msg string, err error) {
	slog.Error(msg, "err", err)
	os.Exit(1)
}

// ─── 管理员命令实现 ──────────────────────────────────────

// runKeygen 生成密钥并打印。明文只出现这一次，库里只有 hash。
func runKeygen(store *Store, count int, names string) {
	if count <= 0 {
		count = 1
	}
	nameList := splitNames(names)

	fmt.Println("── 生成的访问密钥 ────────────────────────────────")
	fmt.Printf("%-22s %-16s %-16s %s\n", "密钥（只显示一次）", "账号 ID", "显示名", "UID")
	fmt.Println("─────────────────────────────────────────────────────────────")

	for i := 0; i < count; i++ {
		name := "用户"
		if i < len(nameList) {
			name = nameList[i]
		} else if len(nameList) > 0 {
			name = fmt.Sprintf("%s%d", nameList[len(nameList)-1], i+1)
		} else {
			name = fmt.Sprintf("用户%d", i+1)
		}

		key, _, uid, err := store.CreateAccessKey(context.Background(), name)
		if err != nil {
			fatal("生成失败", err)
			continue
		}
		fmt.Printf("%-22s %-16s %-16s %d\n", key, "未设置（登录后领取）", name, uid)
	}

	fmt.Println("─────────────────────────────────────────────────")
	fmt.Println("把「密钥」私发给对应用户；登录后由用户自己领取账号 ID，再用账号 ID 互相添加。")
	fmt.Println("密钥已哈希存储，此后再也无法查看明文。丢了只能重新生成。")
}

func runList(store *Store) {
	rows, err := store.db.Query(`
SELECT u.uid, COALESCE(u.custom_id,''), u.display_name,
       COALESCE((SELECT COUNT(*) FROM devices d WHERE d.uid = u.uid), 0),
       u.status, u.created_at
  FROM users u ORDER BY u.uid`)
	if err != nil {
		fatal("查询失败", err)
	}
	defer rows.Close()

	statusText := map[int]string{0: "未激活", 1: "已绑定", 2: "已吊销"}

	fmt.Printf("%-6s %-18s %-16s %-8s %-8s %s\n", "UID", "账号 ID", "显示名", "设备数", "状态", "创建时间")
	fmt.Println("────────────────────────────────────────────────────────────────────────────")
	for rows.Next() {
		var uid, createdAt, devCount int64
		var customID, name string
		var status int
		if err := rows.Scan(&uid, &customID, &name, &devCount, &status, &createdAt); err != nil {
			continue
		}
		if customID == "" {
			customID = "未设置"
		}
		fmt.Printf("%-6d %-18s %-16s %-8s %-8s %s\n",
			uid, customID, truncRunes(name, 14),
			fmt.Sprintf("%d 台", devCount), statusText[status],
			time.UnixMilli(createdAt).Format("2006-01-02"))
	}
}

func splitNames(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	cur := ""
	for _, r := range s {
		if r == ',' {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
