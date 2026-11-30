package main

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ─── 文件 ───────────────────────────────────────────────
//
// 设计要点（抄的是 02 文档 SM-13）：
//
//  1. **先上传再发消息**。消息体只带 file_id + 元信息，
//     10MB 的图塞进长连接会拖死整个会话流。
//  2. **秒传**。客户端先报 md5+size，命中就跳过上传。
//     相同内容只需保存一份。
//  3. file_id 和存储路径解耦。今天存本地磁盘，明天换 OSS 只改 storage_key。

var (
	ErrFileTooLarge = errors.New("文件超过大小上限")
	ErrFileNotFound = errors.New("文件不存在")
)

type FileMeta struct {
	ID       string `json:"id"`
	MD5      string `json:"md5"`
	Size     int64  `json:"size"`
	Mime     string `json:"mime"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	Duration int    `json:"duration,omitempty"` // 语音/视频秒数
	RefCount int    `json:"ref_count"`
	// UploaderUID 是第一个上传这个内容的人。json:"-" 是故意的：
	// 秒传 / 上传的响应体形状不能变，客户端不该从里面读到别人的 uid。
	UploaderUID int64 `json:"-"`
}

// FileStore 管磁盘上的实际字节。
type FileStore struct {
	root     string
	maxBytes int64
	uploads  chan struct{}
	mu       sync.Mutex
}

func NewFileStore(root string, maxBytes int64) (*FileStore, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	return &FileStore{root: filepath.Clean(root), maxBytes: maxBytes, uploads: make(chan struct{}, 2)}, nil
}

// pathOf 把 file_id 拆成两级目录，避免单目录几十万文件。
// f_ABCDEFGH → root/AB/CD/f_ABCDEFGH
func (f *FileStore) pathOf(id string) string {
	h := strings.TrimPrefix(id, "f_")
	if len(h) < 4 {
		h = (h + "0000")[:4]
	}
	return filepath.Join(f.root, h[0:2], h[2:4], id)
}

func (f *FileStore) open(id string) (*os.File, error) {
	fp := f.pathOf(id)
	fh, err := os.Open(fp)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrFileNotFound
	}
	return fh, err
}

// Put 落盘并返回 file_id。reader 只读一次。
func (f *FileStore) Put(r io.Reader, expectedMD5 string) (id, gotMD5 string, size int64, err error) {
	return f.put(r, expectedMD5, nil)
}

func (f *FileStore) put(r io.Reader, expectedMD5 string, resolveID func(string, string, int64) (string, error)) (id, gotMD5 string, size int64, err error) {
	tmp, err := os.CreateTemp(f.root, "up-*")
	if err != nil {
		return "", "", 0, err
	}
	tmpPath := tmp.Name()
	defer func() {
		tmp.Close()
		_ = os.Remove(tmpPath) // 成功时下面会改名，这里删不到
	}()

	m5 := md5.New()
	s256 := sha256.New()
	// 边写边算摘要，避免二次读盘
	n, err := io.Copy(io.MultiWriter(tmp, m5, s256), io.LimitReader(r, f.maxBytes+1))
	if err != nil {
		return "", "", 0, err
	}
	if n > f.maxBytes {
		return "", "", 0, ErrFileTooLarge
	}
	if err := tmp.Sync(); err != nil {
		return "", "", 0, err
	}

	gotMD5 = hex.EncodeToString(m5.Sum(nil))
	if expectedMD5 != "" && !strings.EqualFold(expectedMD5, gotMD5) {
		return "", gotMD5, n, errors.New("md5 校验失败")
	}

	// file_id 用 sha256 前 16 字节，稳定且和内容绑定
	id = "f_" + strings.ToUpper(hex.EncodeToString(s256.Sum(nil)[:16]))
	if resolveID != nil {
		id, err = resolveID(id, gotMD5, n)
		if err != nil {
			return "", gotMD5, n, err
		}
		if !validFileID(id) {
			return "", gotMD5, n, errors.New("invalid attachment ID")
		}
	}
	dst := f.pathOf(id)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", gotMD5, n, err
	}

	if err := tmp.Close(); err != nil {
		return "", gotMD5, n, err
	}
	// Content-addressed files are immutable. A hard link publishes without
	// overwriting an existing copy, and staging and destination share a volume.
	if err := os.Link(tmpPath, dst); err != nil && !errors.Is(err, os.ErrExist) {
		return "", gotMD5, n, err
	}
	for dir := filepath.Dir(dst); ; dir = filepath.Dir(dir) {
		if err := syncDir(dir); err != nil {
			return "", gotMD5, n, err
		}
		if dir == f.root {
			break
		}
	}
	return id, gotMD5, n, nil
}

// ─── 元数据 ─────────────────────────────────────────────

func (s *Store) fileByMD5(ctx ctxT, md5sum string, size int64) (*FileMeta, error) {
	var m FileMeta
	err := s.db.QueryRowContext(ctx, `
SELECT id, md5, size, mime, COALESCE(width,0), COALESCE(height,0), COALESCE(duration,0), ref_count,
       COALESCE(uploader_uid,0)
  FROM files WHERE md5 = ? AND size = ?`, md5sum, size).
		Scan(&m.ID, &m.MD5, &m.Size, &m.Mime, &m.Width, &m.Height, &m.Duration, &m.RefCount, &m.UploaderUID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrFileNotFound
	}
	return &m, err
}

func (s *Store) fileByID(ctx ctxT, id string) (*FileMeta, error) {
	var m FileMeta
	err := s.db.QueryRowContext(ctx, `
SELECT id, md5, size, mime, COALESCE(width,0), COALESCE(height,0), COALESCE(duration,0), ref_count,
       COALESCE(uploader_uid,0)
  FROM files WHERE id = ?`, id).
		Scan(&m.ID, &m.MD5, &m.Size, &m.Mime, &m.Width, &m.Height, &m.Duration, &m.RefCount, &m.UploaderUID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrFileNotFound
	}
	return &m, err
}

// HasFile 判断一个 file_id 有没有登记过。用于把用户可控的字符串
// （比如 avatar）钉死在本站已上传的文件上。
func (s *Store) HasFile(ctx ctxT, id string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM files WHERE id = ?`, id).Scan(&n)
	return n > 0, err
}

func (s *Store) SaveFileMeta(ctx ctxT, m *FileMeta) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
INSERT INTO files(id, md5, size, mime, width, height, duration, ref_count, uploader_uid, created_at)
VALUES(?,?,?,?,?,?,?,1,?,?)
ON CONFLICT(id) DO UPDATE SET
    ref_count = ref_count + 1,
    uploader_uid = CASE WHEN uploader_uid = 0 THEN excluded.uploader_uid ELSE uploader_uid END`,
		m.ID, m.MD5, m.Size, m.Mime, m.Width, m.Height, m.Duration, m.UploaderUID, nowMs())
	if err != nil {
		return err
	}
	if m.UploaderUID > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO file_uploaders(file_id,uid) VALUES(?,?)`, m.ID, m.UploaderUID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Accept both legacy short IDs and the 128-bit IDs issued by Put.
// 挡住把 % 、超长串塞进下面那些 LIKE 模式的探测请求。
func validFileID(id string) bool {
	if (len(id) != 18 && len(id) != 34) || !strings.HasPrefix(id, "f_") {
		return false
	}
	for _, c := range id[2:] {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// CanReadFile 判断 uid 能不能读这个文件的字节。
//
// 放行的四条路径（任一成立）：
//
//  1. 我上传的：自己刚传的图、自己的头像
//  2. 我所在会话里的消息引用了它：单聊只看双方，群聊要求在群（status=0）
//  3. 它是某个公开头像（或我自己的头像）：好友列表 / 群成员列表里就要显示，
//     公开头像本来就是谁都能看的东西
//  4. 它出现在我能看到的动态里（公开的 / 我自己的 / 好友可见的）
//
// 3、4 不是额外开后门：客户端所有图片都走 /api/files/{id} 这一条通道，
// 漏掉这两条就是头像和空间图片全部变叉。
func (s *Store) CanReadFile(ctx ctxT, id string, uid int64) (bool, error) {
	return canReadFile(ctx, s.db, id, uid)
}

func canReadFile(ctx ctxT, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string, uid int64) (bool, error) {
	if uid <= 0 || !validFileID(id) {
		return false, nil
	}
	var n int
	err := db.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1 FROM files f
   WHERE f.id = ?1
     AND (
          f.uploader_uid = ?2
       OR EXISTS (
            SELECT 1 FROM file_uploaders fu WHERE fu.file_id = ?1 AND fu.uid = ?2
          )
       OR EXISTS (
            SELECT 1 FROM messages m
             WHERE m.status = 0 AND m.kind <> 1
               AND CASE WHEN json_valid(m.content) THEN json_extract(m.content, '$.file_id') END = ?1
               AND (
                    m.conversation_id GLOB 'c2c_' || ?2 || '_*'
                 OR m.conversation_id GLOB 'c2c_*_' || ?2
                 OR (m.conversation_id GLOB 'grp_*' AND EXISTS (
                        SELECT 1 FROM group_members gm
                         WHERE gm.group_id = CAST(SUBSTR(m.conversation_id, 5) AS INTEGER)
                           AND gm.uid = ?2 AND gm.status = 0))
               )
          )
       OR EXISTS (
            SELECT 1 FROM users u
             WHERE u.avatar = ?1 AND (COALESCE(u.profile_public,1) = 1 OR u.uid = ?2)
          )
       OR EXISTS (
            SELECT 1 FROM groups g
              JOIN group_members gm2 ON gm2.group_id = g.id AND gm2.uid = ?2 AND gm2.status = 0
             WHERE g.avatar = ?1
          )
       OR EXISTS (
            SELECT 1 FROM posts p
             WHERE EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(p.images) THEN p.images ELSE '[]' END) WHERE value = ?1)
               AND (
                    p.visibility = 1
                 OR p.author_uid = ?2
                 OR (p.visibility = 0 AND EXISTS (
                        SELECT 1 FROM friendships fr
                         WHERE fr.uid = ?2 AND fr.peer_uid = p.author_uid AND fr.status = 1))
               )
          )
     )
)`, id, uid).Scan(&n)
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// ─── 消息类型 ───────────────────────────────────────────
//
//	1 文本  2 图片  3 语音  4 视频  5 文件  6 位置  7 名片
//	8 撤回占位  9 系统

// ValidateMessageContent 按类型做最小校验，防止发一个"图片消息"却没有 file_id。
func ValidateMessageContent(kind int, content string) error {
	if kind == 1 {
		if strings.TrimSpace(content) == "" {
			return errors.New("消息不能为空")
		}
		return nil
	}
	// 其余类型都要求含 file_id
	if !strings.Contains(content, `"file_id"`) {
		return errors.New("非文本消息必须带 file_id")
	}
	return nil
}

// GuessMime 从扩展名猜 MIME，猜不到给 octet-stream。
func GuessMime(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	switch ext {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".m4a", ".aac":
		return "audio/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".opus", ".ogg":
		return "audio/ogg"
	default:
		return "application/octet-stream"
	}
}

// extractFileID 从消息 content 里取 file_id，非富媒体返回空串。
func extractFileID(content string) string {
	var body struct {
		FileID string `json:"file_id"`
	}
	if err := json.Unmarshal([]byte(content), &body); err != nil {
		return ""
	}
	return body.FileID
}

var _ = fmt.Sprintf

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// CanReadEvictedFile 判断一个已经被清理的附件，某个账号原本是否有权查看。
// 清理后 files 行没了，普通 CanReadFile 必然 false；但消息、上传者、
// 头像、群头像和动态里的引用还在，用它们还原权限，避免把 410 发给无关账号。
//
// 上传者不能只看 file_uploaders：它带 ON DELETE CASCADE，files 行一删
// 记录就跟着没了。清理时写下的 storage_notices 是上传者身份唯一还在
// 的地方，只有上传记录、没有消息引用的账号就靠它还原。
func (s *Store) CanReadEvictedFile(ctx ctxT, id string, uid int64) (bool, error) {
	if uid <= 0 || !validFileID(id) {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1 FROM file_uploaders fu WHERE fu.file_id = ?1 AND fu.uid = ?2
  UNION ALL
  SELECT 1 FROM storage_notices n
   WHERE n.kind = 'attachment_evicted' AND n.file_id = ?1 AND n.uid = ?2
  UNION ALL
  SELECT 1 FROM messages m
   WHERE m.status = 0 AND m.kind <> 1
     AND CASE WHEN json_valid(m.content) THEN json_extract(m.content, '$.file_id') END = ?1
     AND (
          m.conversation_id GLOB 'c2c_' || ?2 || '_*'
       OR m.conversation_id GLOB 'c2c_*_' || ?2
       OR (m.conversation_id GLOB 'grp_*' AND EXISTS (
              SELECT 1 FROM group_members gm
               WHERE gm.group_id = CAST(SUBSTR(m.conversation_id, 5) AS INTEGER)
                 AND gm.uid = ?2 AND gm.status = 0))
     )
  UNION ALL
  SELECT 1 FROM users u
   WHERE u.avatar = ?1 AND (COALESCE(u.profile_public,1) = 1 OR u.uid = ?2)
  UNION ALL
  SELECT 1 FROM groups g
    JOIN group_members gm2 ON gm2.group_id = g.id AND gm2.uid = ?2 AND gm2.status = 0
   WHERE g.avatar = ?1
  UNION ALL
  SELECT 1 FROM posts p
   WHERE EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(p.images) THEN p.images ELSE '[]' END) WHERE value = ?1)
     AND (
          p.visibility = 1
       OR p.author_uid = ?2
       OR (p.visibility = 0 AND EXISTS (
              SELECT 1 FROM friendships fr
               WHERE fr.uid = ?2 AND fr.peer_uid = p.author_uid AND fr.status = 1))
     )
)`, id, uid).Scan(&n)
	if err != nil {
		return false, err
	}
	return n == 1, nil
}
