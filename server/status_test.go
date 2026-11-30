package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func (e *presenceEnv) getStatus(tok, dev string) (int, map[string]any, []byte) {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/server/status", nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Device-Id", dev)
	}
	res := httptest.NewRecorder()
	e.handler.ServeHTTP(res, req)
	body := res.Body.Bytes()
	var out map[string]any
	_ = json.Unmarshal(body, &out)
	return res.Code, out, body
}

// TestServerStatusShape 固定状态页的字段形状。旧客户端只读它认识的字段，
// 所以新增字段不能改名、不能改类型，缺失值必须是 null 而不是 0。
func TestServerStatusShape(t *testing.T) {
	e := newPresenceEnv(t)
	_, tok, dev := e.user("alice", "fp-alice")
	e.srv.attachmentLimit = 4096

	code, status, body := e.getStatus(tok, dev)
	if code != http.StatusOK {
		t.Fatalf("状态页应为 200，实际 %d: %s", code, body)
	}
	required := []string{
		"ok", "sampled_at", "version", "stale", "uptime_seconds",
		"message_count", "message_content_bytes",
		"sqlite_bytes", "sqlite_main_bytes", "sqlite_wal_bytes",
		"attachment_bytes", "attachment_limit_bytes",
		"last_backup_at", "storage_notice_count", "cleanup_notice_count",
		"websocket_connections", "online_accounts",
		"cpu_percent_avg", "cpu_seconds_total", "rss_bytes",
		"go_heap_bytes", "go_runtime_bytes", "go_goroutines", "go_gc_count",
		"cgroup_available", "cgroup_memory_bytes", "cgroup_memory_limit_bytes",
		"cgroup_cpu_quota_cores",
	}
	for _, key := range required {
		if _, ok := status[key]; !ok {
			t.Fatalf("状态页缺字段 %q: %s", key, body)
		}
	}
	if status["ok"] != true || status["stale"] != false {
		t.Fatalf("ok/stale 形状不对: %v", status)
	}
	if status["version"] != AppVersion {
		t.Fatalf("version = %v, 期望 %s", status["version"], AppVersion)
	}
	if sampled, ok := status["sampled_at"].(float64); !ok || sampled <= 0 {
		t.Fatalf("sampled_at 必须是毫秒时间戳: %v", status["sampled_at"])
	}
	if uptime, ok := status["uptime_seconds"].(float64); !ok || uptime < 0 {
		t.Fatalf("uptime_seconds 形状不对: %v", status["uptime_seconds"])
	}
	if limit, ok := status["attachment_limit_bytes"].(float64); !ok || limit != 4096 {
		t.Fatalf("attachment_limit_bytes = %v", status["attachment_limit_bytes"])
	}
	// 没有备份过：null，而不是 0（0 会被当成 1970 年备份过）
	if status["last_backup_at"] != nil {
		t.Fatalf("没备份过时 last_backup_at 应为 null: %v", status["last_backup_at"])
	}
	for _, key := range []string{"message_count", "websocket_connections", "online_accounts", "cleanup_notice_count"} {
		if _, ok := status[key].(float64); !ok {
			t.Fatalf("%s 应是数字: %v", key, status[key])
		}
	}
	if heap, ok := status["go_heap_bytes"].(float64); !ok || heap <= 0 {
		t.Fatalf("go_heap_bytes 形状不对: %v", status["go_heap_bytes"])
	}
	if _, ok := status["rss_bytes"].(float64); !ok && status["rss_bytes"] != nil {
		t.Fatalf("rss_bytes 形状不对: %v", status["rss_bytes"])
	}
	available, ok := status["cgroup_available"].(bool)
	if !ok {
		t.Fatalf("cgroup_available 应是 bool: %v", status["cgroup_available"])
	}
	if !available {
		if status["cgroup_memory_bytes"] != nil || status["cgroup_memory_limit_bytes"] != nil {
			t.Fatalf("cgroup 不可用时必须是 null: %v", status)
		}
	} else if status["cgroup_memory_bytes"] == nil && status["cgroup_memory_limit_bytes"] == nil &&
		status["cgroup_cpu_quota_cores"] == nil {
		t.Fatalf("cgroup_available=true 却一个值都没有: %v", status)
	}
}

func TestServerStatusRequiresAuth(t *testing.T) {
	e := newPresenceEnv(t)
	if code, _, body := e.getStatus("", ""); code != http.StatusUnauthorized {
		t.Fatalf("未登录状态页应为 401，实际 %d: %s", code, body)
	}
}

// TestServerStatusMissingDataIsNull 确认"读不到"和"真的是 0"没有混在一起。
func TestServerStatusMissingDataIsNull(t *testing.T) {
	e := newPresenceEnv(t)
	_, tok, dev := e.user("alice", "fp-alice")
	// 进程启动时刻未知：不该编一个运行时长和 CPU 平均值出来
	e.srv.startedAt = time.Time{}
	e.srv.backupDir = filepath.Join(t.TempDir(), "没有这个目录")

	code, status, body := e.getStatus(tok, dev)
	if code != http.StatusOK {
		t.Fatalf("状态页应为 200，实际 %d: %s", code, body)
	}
	for _, key := range []string{"uptime_seconds", "cpu_percent_avg", "last_backup_at", "attachment_limit_bytes"} {
		if status[key] != nil {
			t.Fatalf("未知的 %s 应为 null，实际 %v", key, status[key])
		}
	}
	// 空库的条数是真实的 0，不是"缺失"
	if status["message_count"] != float64(0) || status["message_content_bytes"] != float64(0) {
		t.Fatalf("空库计数应为 0: %v", status)
	}
	// CPU 秒数只要有 /proc 就能读，和 startedAt 无关
	if cpu, ok := status["cpu_seconds_total"].(float64); ok && cpu < 0 {
		t.Fatalf("cpu_seconds_total 不该为负: %v", cpu)
	}
}

// TestServerStatusLastBackup 备份完成后状态页要能看见时间。
func TestServerStatusLastBackup(t *testing.T) {
	e := newPresenceEnv(t)
	_, tok, dev := e.user("alice", "fp-alice")
	files, err := NewFileStore(filepath.Join(t.TempDir(), "files"), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	e.srv.files = files
	e.srv.backupDir = filepath.Join(t.TempDir(), "backups")
	if err := os.MkdirAll(e.srv.backupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const stamp = "20261119T000000Z"
	if err := e.srv.createBackup(t.Context(), stamp); err != nil {
		t.Fatalf("建备份失败: %v", err)
	}
	want, err := time.Parse(backupLayout, stamp)
	if err != nil {
		t.Fatal(err)
	}
	_, status, body := e.getStatus(tok, dev)
	if got, ok := status["last_backup_at"].(float64); !ok || int64(got) != want.UnixMilli() {
		t.Fatalf("last_backup_at = %v, 期望 %d (%s)", status["last_backup_at"], want.UnixMilli(), body)
	}
}

// TestServerStatusCacheAndStaleFallback 验证两层降级：
// 窗口内复用快照；统计超时则返回上一份 + stale=true。
func TestServerStatusCacheAndStaleFallback(t *testing.T) {
	e := newPresenceEnv(t)
	alice, tok, dev := e.user("alice", "fp-alice")
	bob, _, _ := e.user("bob", "fp-bob")

	// 缓存窗口内：即使库变了，数字和 sampled_at 都不变
	e.srv.statusCacheTTL = time.Hour
	code, first, body := e.getStatus(tok, dev)
	if code != http.StatusOK || first["message_count"] != float64(0) {
		t.Fatalf("首次快照不对: %d %v %s", code, first, body)
	}
	sampled := first["sampled_at"].(float64)

	if _, _, err := e.store.SendMessage(t.Context(), C2CID(alice, bob), alice, "d", "m1", 1, "hi"); err != nil {
		t.Fatal(err)
	}
	_, cached, _ := e.getStatus(tok, dev)
	if cached["sampled_at"] != sampled || cached["message_count"] != float64(0) || cached["stale"] != false {
		t.Fatalf("缓存窗口内应复用快照: %v", cached)
	}

	// 统计超时：沿用上一份，并标 stale
	e.srv.statusCacheTTL = time.Nanosecond
	e.srv.statusStatsTimeout = time.Nanosecond
	code, stale, body := e.getStatus(tok, dev)
	if code != http.StatusOK {
		t.Fatalf("降级响应仍应是 200，实际 %d: %s", code, body)
	}
	if stale["stale"] != true || stale["sampled_at"] != sampled || stale["message_count"] != float64(0) {
		t.Fatalf("超时应回上一份快照并标 stale: %v", stale)
	}
	if stale["version"] != AppVersion || stale["ok"] != true {
		t.Fatalf("降级快照仍要带 version/ok: %v", stale)
	}

	// 恢复后重新统计：看到刚写入的那条消息
	e.srv.statusStatsTimeout = 0
	_, fresh, body := e.getStatus(tok, dev)
	if fresh["stale"] != false || fresh["message_count"] != float64(1) {
		t.Fatalf("恢复后应重新统计: %v (%s)", fresh, body)
	}
	// 同一毫秒内刷新时 sampled_at 可以相等，但不该倒退
	if fresh["sampled_at"].(float64) < sampled {
		t.Fatalf("新快照的 sampled_at 不该倒退: %v", fresh["sampled_at"])
	}
}

// TestServerNoticesCounts 清理/备份通知数：状态页与通知接口口径一致。
func TestServerNoticesCounts(t *testing.T) {
	e := newPresenceEnv(t)
	_, tok, dev := e.user("alice", "fp-alice")
	now := nowMs()
	for _, kind := range []string{"cleanup_completed", "attachment_evicted", "backup_completed"} {
		if _, err := e.store.db.ExecContext(t.Context(),
			`INSERT INTO storage_notices(uid,kind,bytes,created_at) VALUES(0,?,?,?)`, kind, 7, now); err != nil {
			t.Fatal(err)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/server/notices", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Device-Id", dev)
	res := httptest.NewRecorder()
	e.handler.ServeHTTP(res, req)
	var notices struct {
		Counts struct {
			Total   int64 `json:"total"`
			Cleanup int64 `json:"cleanup"`
			Backup  int64 `json:"backup"`
		} `json:"counts"`
	}
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &notices) != nil {
		t.Fatalf("通知接口失败: %d %s", res.Code, res.Body.String())
	}
	if notices.Counts.Total != 3 || notices.Counts.Cleanup != 2 || notices.Counts.Backup != 1 {
		t.Fatalf("通知计数不对: %+v", notices.Counts)
	}

	_, status, body := e.getStatus(tok, dev)
	if status["storage_notice_count"] != float64(3) || status["cleanup_notice_count"] != float64(2) {
		t.Fatalf("状态页通知计数不对: %v (%s)", status, body)
	}
}

// TestServerStatusOnlineCounts 连接数与账号数必须分别标注。
func TestServerStatusOnlineCounts(t *testing.T) {
	e := newPresenceEnv(t)
	_, aliceTok, aliceDev := e.user("alice", "fp-alice")
	_, bobTok, bobDev := e.user("bob", "fp-bob")

	conn1 := e.dial(bobTok, bobDev)
	e.dial(bobTok, bobDev)
	waitFor(t, "两条连接被计入", func() bool {
		_, status, _ := e.getStatus(aliceTok, aliceDev)
		return status["websocket_connections"] == float64(2) && status["online_accounts"] == float64(1)
	})

	_ = conn1.Close()
	waitFor(t, "断开一条后连接数下降、账号数不变", func() bool {
		_, status, _ := e.getStatus(aliceTok, aliceDev)
		return status["websocket_connections"] == float64(1) && status["online_accounts"] == float64(1)
	})
}
