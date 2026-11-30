package main

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const defaultAttachmentLimit int64 = 10_000_000_000

const storageSchema = `
CREATE INDEX IF NOT EXISTS idx_files_retention ON files(created_at, id);
CREATE TABLE IF NOT EXISTS file_evictions (
    id TEXT PRIMARY KEY,
    size INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS storage_notices (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    uid INTEGER NOT NULL,
    kind TEXT NOT NULL,
    file_id TEXT NOT NULL DEFAULT '',
    bytes INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_storage_notices_uid ON storage_notices(uid, id);
CREATE INDEX IF NOT EXISTS idx_storage_notices_file ON storage_notices(kind, file_id);
`

// At boot there are no active uploads. An unexpected exit before the SQL
// commit can leave a published blob without a row, or an unfinished staging file.
func (s *Server) reconcileFiles(ctx context.Context) error {
	if err := s.finishEvictions(ctx); err != nil {
		return err
	}
	root := s.files.root
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || !entry.Type().IsRegular() {
			return walkErr
		}
		id := entry.Name()
		if validFileID(id) && path == s.files.pathOf(id) {
			exists, err := s.store.HasFile(ctx, id)
			if err != nil || exists {
				return err
			}
		} else if filepath.Dir(path) != root || !strings.HasPrefix(id, "up-") {
			return nil
		}
		return removeStorageFile(path)
	})
}

func removeStorageFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		// A previous attempt may have unlinked the file before syncing the
		// directory. Retry the sync when its directory still exists.
		err = nil
	}
	if err != nil {
		return err
	}
	err = syncDir(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type eviction struct {
	id   string
	size int64
}

func (s *Server) finishEvictions(ctx context.Context) error {
	rows, err := s.store.db.QueryContext(ctx, `SELECT id,size FROM file_evictions ORDER BY id`)
	if err != nil {
		return err
	}
	var queued []eviction
	for rows.Next() {
		var file eviction
		if err := rows.Scan(&file.id, &file.size); err != nil {
			rows.Close()
			return err
		}
		queued = append(queued, file)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(queued) == 0 {
		return nil
	}
	var removed int64
	for _, file := range queued {
		if !validFileID(file.id) {
			return errors.New("invalid attachment ID in eviction queue")
		}
		if err := removeStorageFile(s.files.pathOf(file.id)); err != nil {
			return err
		}
		removed += file.size
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM file_evictions`); err != nil {
		return err
	}
	if err := insertStorageNotice(ctx, tx, "cleanup_completed", removed); err != nil {
		return err
	}
	return tx.Commit()
}

func insertStorageNotice(ctx context.Context, tx *sql.Tx, kind string, bytes int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO storage_notices(uid,kind,bytes,created_at) VALUES(0,?,?,?)`, kind, bytes, nowMs())
	return err
}

func (s *Server) enforceAttachmentLimit(ctx context.Context) error {
	if s.attachmentLimit <= 0 {
		return errors.New("attachment limit is not configured")
	}
	s.files.mu.Lock()
	defer s.files.mu.Unlock()
	if err := s.finishEvictions(ctx); err != nil {
		return err
	}
	for {
		count, err := s.queueEvictions(ctx)
		if err != nil || count == 0 {
			return err
		}
		if err := s.finishEvictions(ctx); err != nil {
			return err
		}
	}
}

func (s *Server) queueEvictions(ctx context.Context) (int, error) {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var total int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(size),0) FROM files`).Scan(&total); err != nil {
		return 0, err
	}
	if total <= s.attachmentLimit {
		return 0, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,size FROM files ORDER BY created_at,id LIMIT 128`)
	if err != nil {
		return 0, err
	}
	var planned []eviction
	var bytes int64
	for total-bytes > s.attachmentLimit && rows.Next() {
		var file eviction
		if err := rows.Scan(&file.id, &file.size); err != nil {
			rows.Close()
			return 0, err
		}
		if !validFileID(file.id) {
			rows.Close()
			return 0, errors.New("invalid attachment ID in catalog")
		}
		planned = append(planned, file)
		bytes += file.size
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := insertStorageNotice(ctx, tx, "cleanup_planned", bytes); err != nil {
		return 0, err
	}
	for _, file := range planned {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO storage_notices(uid,kind,file_id,bytes,created_at)
SELECT uid,'attachment_evicted',?,?,? FROM (
    SELECT uid FROM file_uploaders WHERE file_id=?
    UNION SELECT uploader_uid FROM files WHERE id=? AND uploader_uid>0
)`, file.id, file.size, nowMs(), file.id, file.id); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO file_evictions(id,size) VALUES(?,?)`, file.id, file.size); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM files WHERE id=?`, file.id); err != nil {
			return 0, err
		}
	}
	return len(planned), tx.Commit()
}

func (s *Server) runStorage(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		if err := s.enforceAttachmentLimit(ctx); err != nil && ctx.Err() == nil {
			slog.Error("attachment cleanup failed", "error", err)
		}
		if err := s.backupIfDue(ctx); err != nil && ctx.Err() == nil {
			slog.Error("weekly storage backup failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.storageWake:
		}
	}
}

func (s *Server) handleStorageStatus(w http.ResponseWriter, r *http.Request) {
	status, err := s.sampleStorageStatus(r.Context())
	if err != nil {
		writeErr(w, 503, 5003, "存储状态暂不可用")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, status)
}

const (
	// statusCacheTTLDefault 是状态页快照的复用窗口。全表统计（消息条数、
	// 正文总字节）是 O(表大小) 的，不能让每次刷新都全量扫一遍。
	statusCacheTTLDefault = 15 * time.Second
	// statusStatsTimeoutDefault 是单次统计的预算。库太大时宁可给一份
	// 旧快照 + stale=true，也不要把请求线程（和唯一的 SQLite 连接）拖死。
	statusStatsTimeoutDefault = 3 * time.Second
)

func (s *Server) statusCacheWindow() time.Duration {
	if s.statusCacheTTL > 0 {
		return s.statusCacheTTL
	}
	return statusCacheTTLDefault
}

func (s *Server) statusStatsWindow() time.Duration {
	if s.statusStatsTimeout > 0 {
		return s.statusStatsTimeout
	}
	return statusStatsTimeoutDefault
}

// sampleStorageStatus 返回状态页的一份快照。
//
// 缓存语义：
//   - 窗口内重复请求 → 直接给上一份快照（sampled_at 不变，客户端据此知道
//     这个数字是几秒前的）
//   - 窗口外重新统计 → 成功就换新的；失败/超时且手里有旧快照 → 旧快照
//     加 stale=true（保留原始 sampled_at，不假装是刚采的）
//   - 第一次就失败 → 仍然 503，保持老行为，不拿空 map 糊弄客户端
func (s *Server) sampleStorageStatus(ctx context.Context) (map[string]any, error) {
	s.storageStatusMu.Lock()
	defer s.storageStatusMu.Unlock()

	now := time.Now()
	if s.storageStatus != nil && now.Sub(s.storageStatusAt) < s.statusCacheWindow() {
		return cloneStatus(s.storageStatus), nil
	}
	// 上一个窗口统计失败过：这个窗口内直接用旧快照，别让每次刷新都把
	// 唯一的 SQLite 连接占满 3 秒。窗口过后再试一次。
	if s.storageStatus != nil && !s.storageStatusFailedAt.IsZero() &&
		now.Sub(s.storageStatusFailedAt) < s.statusCacheWindow() {
		return degradedStatus(s.storageStatus), nil
	}

	statsCtx, cancel := context.WithTimeout(ctx, s.statusStatsWindow())
	defer cancel()
	fresh, err := s.collectStatusSnapshot(statsCtx)
	if err == nil {
		s.storageStatus = fresh
		s.storageStatusAt = now
		s.storageStatusFailedAt = time.Time{}
		return cloneStatus(fresh), nil
	}
	if s.storageStatus == nil {
		return nil, err
	}
	s.storageStatusFailedAt = now
	slog.Warn("status snapshot degraded to cache", "error", err)
	return degradedStatus(s.storageStatus), nil
}

func cloneStatus(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// degradedStatus 保留上一份快照的所有数字和它真实的 sampled_at，
// 只额外标 stale —— 客户端据此显示"数据已过期"，而不是清零重画。
func degradedStatus(cached map[string]any) map[string]any {
	stale := cloneStatus(cached)
	stale["stale"] = true
	return stale
}

// collectStatusSnapshot 做一次完整统计。
//
// 所有数据库聚合放在同一条语句里：连接池只有 1 条连接，多条语句会让
// 统计期间的其他请求排在后面，单条更容易被 context 一次性取消。
func (s *Server) collectStatusSnapshot(ctx context.Context) (map[string]any, error) {
	var messages, messageBytes, attachmentBytes, noticeCount, cleanupCount, backupNoticeAt int64
	err := s.store.db.QueryRowContext(ctx, `
SELECT (SELECT COUNT(*) FROM messages),
       (SELECT COALESCE(SUM(length(CAST(content AS BLOB))), 0) FROM messages),
       (SELECT COALESCE(SUM(size), 0) FROM files)
         + (SELECT COALESCE(SUM(size), 0) FROM file_evictions),
       (SELECT COUNT(*) FROM storage_notices),
       (SELECT COUNT(*) FROM storage_notices
         WHERE kind IN ('cleanup_planned', 'cleanup_completed', 'attachment_evicted')),
       (SELECT COALESCE(MAX(created_at), 0) FROM storage_notices
         WHERE kind = 'backup_completed')
`).Scan(&messages, &messageBytes, &attachmentBytes, &noticeCount, &cleanupCount, &backupNoticeAt)
	if err != nil {
		return nil, err
	}

	// 主库与 WAL 分开报，再给一个总数：只看 main 文件会低估正在热写的库，
	// 只看总数又没法判断 WAL 是不是异常膨胀。
	var mainBytes, walBytes int64
	if s.store.path != "" {
		if info, err := os.Stat(s.store.path); err == nil {
			mainBytes = info.Size()
		}
		if info, err := os.Stat(s.store.path + "-wal"); err == nil {
			walBytes = info.Size()
		}
	}
	lastBackupAt := s.latestBackupAt(backupNoticeAt)

	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	proc := collectProcMetrics(s.startedAt)

	snapshot := map[string]any{
		"ok":                    true,
		"version":               AppVersion,
		"stale":                 false,
		"sampled_at":            nowMs(),
		"message_count":         messages,
		"message_content_bytes": messageBytes,
		"sqlite_main_bytes":     mainBytes,
		"sqlite_wal_bytes":      walBytes,
		"sqlite_bytes":          mainBytes + walBytes,
		"attachment_bytes":      attachmentBytes,
		"storage_notice_count":  noticeCount,
		"cleanup_notice_count":  cleanupCount,
		// 连接数与账号数必须分开：一个人重连过就是两条连接、一个账号。
		"websocket_connections": s.onlineConnections(),
		"online_accounts":       s.onlineAccounts(),
		"go_heap_bytes":         memory.HeapAlloc,
		"go_runtime_bytes":      memory.Sys,
		"go_goroutines":         runtime.NumGoroutine(),
		"go_gc_count":           memory.NumGC,
		"cgroup_available":      proc.CgroupOK,
	}

	// 进程启动时刻未知（测试里常见的零值）就不编运行时长。
	if s.startedAt.IsZero() {
		snapshot["uptime_seconds"] = nil
	} else {
		snapshot["uptime_seconds"] = int64(time.Since(s.startedAt).Seconds())
	}

	// 未知项一律 null：0 是"真的没有"，null 是"读不到"，两者不能混。
	// 附件上限 <=0 表示没有配置，报 0 会被读成"限额 0 字节"。
	putPositiveInt64(snapshot, "attachment_limit_bytes", s.attachmentLimit)
	putPositiveInt64(snapshot, "last_backup_at", lastBackupAt)
	putFloatPtr(snapshot, "cpu_percent_avg", proc.CPUPercent)
	putFloatPtr(snapshot, "cpu_seconds_total", proc.CPUSeconds)
	putInt64Ptr(snapshot, "rss_bytes", proc.RSSBytes)
	putInt64Ptr(snapshot, "cgroup_memory_bytes", proc.CgroupMemory)
	putInt64Ptr(snapshot, "cgroup_memory_limit_bytes", proc.CgroupLimit)
	putFloatPtr(snapshot, "cgroup_cpu_quota_cores", proc.CgroupCPUQuota)
	return snapshot, nil
}

// latestBackupAt 找最近一次成功备份的时间（毫秒），没有就返回 0。
//
// 两个来源取最大：库里的 backup_completed 通知（跨重启可读）和备份目录里
// 完好的快照目录（旧版本可能只写了目录没写通知）。不读 Server.lastBackup：
// 那个字段由后台 goroutine 更新，读它要额外加锁，直接看目录更省事。
func (s *Server) latestBackupAt(fromNotices int64) int64 {
	if s.backupDir == "" {
		return fromNotices
	}
	entries, err := os.ReadDir(s.backupDir)
	if err != nil {
		return fromNotices
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".incomplete-") {
			continue
		}
		stamp, err := time.Parse(backupLayout, entry.Name())
		if err != nil {
			continue
		}
		// createBackup 最后一步才把 loom.db 原子 rename 进快照目录，
		// 所以它的存在就是"这份备份完整"的证据。
		info, err := os.Stat(filepath.Join(s.backupDir, entry.Name(), "loom.db"))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if ms := stamp.UnixMilli(); ms > fromNotices {
			fromNotices = ms
		}
	}
	return fromNotices
}

func putPositiveInt64(m map[string]any, key string, v int64) {
	if v > 0 {
		m[key] = v
		return
	}
	m[key] = nil
}

func putInt64Ptr(m map[string]any, key string, v *int64) {
	if v == nil {
		m[key] = nil
		return
	}
	m[key] = *v
}

func putFloatPtr(m map[string]any, key string, v *float64) {
	if v == nil {
		m[key] = nil
		return
	}
	m[key] = math.Round(*v*100) / 100
}

func (s *Server) handleStorageNotices(w http.ResponseWriter, r *http.Request) {
	after, err := strconv.ParseInt(r.URL.Query().Get("after_id"), 10, 64)
	if r.URL.Query().Has("after_id") && (err != nil || after < 0) {
		writeErr(w, 400, 1001, "无效的通知游标")
		return
	}
	rows, err := s.store.db.QueryContext(r.Context(), `
SELECT id,kind,file_id,bytes,created_at FROM storage_notices
WHERE id>? AND uid IN (0,?) ORDER BY id LIMIT 101`, after, uidFrom(r))
	if err != nil {
		writeErr(w, 503, 5003, "通知暂不可用")
		return
	}
	defer rows.Close()
	type notice struct {
		ID        int64  `json:"id"`
		Kind      string `json:"kind"`
		FileID    string `json:"file_id,omitempty"`
		Bytes     int64  `json:"bytes"`
		CreatedAt int64  `json:"created_at"`
	}
	items := make([]notice, 0)
	for rows.Next() {
		var item notice
		if err := rows.Scan(&item.ID, &item.Kind, &item.FileID, &item.Bytes, &item.CreatedAt); err != nil {
			writeErr(w, 503, 5003, "通知暂不可用")
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeErr(w, 503, 5003, "通知暂不可用")
		return
	}
	// 显式关闭：连接池只有 1 条连接，下面的计数查询不能和未释放的 rows 抢。
	rows.Close()
	// 计数按"这次调用能看到的通知"算（公共通知 + 自己的），
	// 和列表的口径一致，不要给一个会对不上的总数。
	var total, cleanup, backups int64
	if err := s.store.db.QueryRowContext(r.Context(), `
SELECT COUNT(*),
       COALESCE(SUM(CASE WHEN kind IN ('cleanup_planned', 'cleanup_completed', 'attachment_evicted')
                         THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN kind = 'backup_completed' THEN 1 ELSE 0 END), 0)
  FROM storage_notices WHERE uid IN (0, ?)`, uidFrom(r)).Scan(&total, &cleanup, &backups); err != nil {
		writeErr(w, 503, 5003, "通知暂不可用")
		return
	}
	more := len(items) > 100
	if more {
		items = items[:100]
	}
	if len(items) > 0 {
		after = items[len(items)-1].ID
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{
		"ok": true, "notices": items, "next_after_id": after, "has_more": more,
		"counts": map[string]any{"total": total, "cleanup": cleanup, "backup": backups},
	})
}

// WasEvicted 判断某个附件是否是被存储清理主动删掉的。
// 清理会先删 files 行再删 blob，下载侧只看到 404；靠通知表才能和
// 「不存在 / 无权限」区分开，给客户端一个明确的「附件已清理」。
func (s *Store) WasEvicted(ctx ctxT, fileID string) (bool, error) {
	if !validFileID(fileID) {
		return false, nil
	}
	var one int
	err := s.db.QueryRowContext(ctx, `
SELECT 1 FROM storage_notices
WHERE kind='attachment_evicted' AND file_id=? LIMIT 1`, fileID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
