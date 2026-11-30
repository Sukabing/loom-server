package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// ─── M4 · 空间 ──────────────────────────────────────────
//
// 只有说说这一层：发文字/图、点赞、评论。
// 不做相册、访客、日志、权限分组——那些是"功能"，这里是"结构"。
//
// 可见性三档：
//   0 好友可见（默认）  1 公开  2 私密
//
// 动态流 = 公开的 ∪ 我自己的 ∪ 好友的好友可见。一次 SQL 全搞定，
// 不要在应用层逐条判权限——那是 N+1。

const (
	PostFriends = 0
	PostPublic  = 1
	PostPrivate = 2
)

var (
	ErrPostNotFound   = errors.New("动态不存在")
	ErrPostNoPerm     = errors.New("无权操作这条动态")
	ErrPostTooLong    = errors.New("内容过长")
	ErrCommentTooLong = errors.New("评论过长")
)

type Post struct {
	ID             int64         `json:"id"`
	AuthorUID      int64         `json:"author_uid"`
	AuthorName     string        `json:"author_name"`
	AuthorAlias    string        `json:"author_alias"`
	AuthorCustomID string        `json:"author_custom_id"`
	Content        string        `json:"content"`
	Images         []string      `json:"images"`
	Visibility     int           `json:"visibility"`
	LikeCount      int           `json:"like_count"`
	CommentCount   int           `json:"comment_count"`
	Liked          bool          `json:"liked"`
	Mine           bool          `json:"mine"`
	CreatedAt      int64         `json:"created_at"`
	Comments       []PostComment `json:"comments,omitempty"`
}

type PostComment struct {
	ID        int64  `json:"id"`
	PostID    int64  `json:"post_id"`
	ReplyTo   *int64 `json:"reply_to,omitempty"`
	ReplyName string `json:"reply_name,omitempty"`
	UID       int64  `json:"uid"`
	Name      string `json:"display_name"`
	Alias     string `json:"alias"`
	CustomID  string `json:"custom_id"`
	Content   string `json:"content"`
	CreatedAt int64  `json:"created_at"`
	Mine      bool   `json:"mine"`
}

// CreatePost 发布动态，每条最多附带 9 张图片。
func (s *Store) CreatePost(ctx ctxT, uid int64, content string, images []string, visibility int) (*Post, error) {
	body := strings.TrimSpace(content)
	if body == "" && len(images) == 0 {
		return nil, errors.New("说点什么，或者至少放张图")
	}
	if len([]rune(body)) > 2000 {
		return nil, ErrPostTooLong
	}
	if len(images) > 9 {
		return nil, errors.New("最多 9 张图")
	}
	if visibility < 0 || visibility > 2 {
		visibility = PostFriends
	}

	imgs, _ := json.Marshal(images)
	now := nowMs()
	res, err := s.db.ExecContext(ctx, `
INSERT INTO posts(author_uid, content, images, visibility, created_at)
VALUES(?,?,?,?,?)`, uid, body, string(imgs), visibility, now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()

	// 返回完整对象，省得客户端再查一次
	list, err := s.getPosts(ctx, uid, "p.id = ?", []any{id}, 1)
	if err != nil || len(list) == 0 {
		return &Post{ID: id, AuthorUID: uid, Content: body, Images: images,
			Visibility: visibility, CreatedAt: now}, nil
	}
	return &list[0], nil
}

// Feed 动态流。scope=all 看所有人的公开 + 我的好友的；
// scope=mine 只看自己的。
func (s *Store) Feed(ctx ctxT, viewer int64, beforeID int64, limit int, scope string, authorUID int64) ([]Post, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	var (
		where string
		args  []any
	)

	if scope == "mine" {
		where = "p.author_uid = ?"
		args = append(args, viewer)
	} else {
		// 公开的 ∪ 我自己的 ∪ 好友的好友可见
		where = `(
			p.visibility = 1
			OR p.author_uid = ?
			OR (p.visibility = 0 AND EXISTS (
				SELECT 1 FROM friendships f
				 WHERE f.uid = ? AND f.peer_uid = p.author_uid AND f.status = 1
			))
		)`
		args = append(args, viewer, viewer)
	}

	// 看某个人的主页时只要他的动态。可见性规则不变：
	// 公开的谁都能看，好友可见的只有好友能看，私密的只有他自己。
	if authorUID > 0 {
		where += " AND p.author_uid = ?"
		args = append(args, authorUID)
	}

	if beforeID > 0 {
		where += " AND p.id < ?"
		args = append(args, beforeID)
	}

	// 再过滤一遍：作者本人能看自己的私密
	where += " AND (p.visibility != 2 OR p.author_uid = ?)"
	args = append(args, viewer)

	return s.getPosts(ctx, viewer, where, args, limit)
}

// getPosts 统一的取数逻辑：拼作者信息、点赞状态、评论数。
func (s *Store) getPosts(ctx ctxT, viewer int64, where string, args []any, limit int) ([]Post, error) {
	q := `
SELECT p.id, p.author_uid, COALESCE(u.display_name,''), COALESCE(u.alias,''), COALESCE(u.custom_id,''),
       p.content, COALESCE(p.images,'[]'), p.visibility,
       p.like_count, p.comment_count, p.created_at,
       EXISTS (SELECT 1 FROM post_likes l WHERE l.post_id = p.id AND l.uid = ?)
  FROM posts p LEFT JOIN users u ON u.uid = p.author_uid
 WHERE ` + where + `
 ORDER BY p.id DESC LIMIT ?`

	// viewer 在第一个占位符，后面才是 where 的参数
	full := append([]any{viewer}, args...)
	full = append(full, limit)

	rows, err := s.db.QueryContext(ctx, q, full...)
	if err != nil {
		return nil, err
	}

	// 空结果给 []，不给 null：客户端不必为"没有动态"写一个 null 分支
	out := []Post{}
	for rows.Next() {
		var p Post
		var imgs string
		var liked int
		if err := rows.Scan(&p.ID, &p.AuthorUID, &p.AuthorName, &p.AuthorAlias, &p.AuthorCustomID,
			&p.Content, &imgs, &p.Visibility, &p.LikeCount, &p.CommentCount,
			&p.CreatedAt, &liked); err != nil {
			rows.Close()
			return nil, err
		}
		p.Liked = liked == 1
		p.Mine = p.AuthorUID == viewer
		p.Images = []string{}
		_ = json.Unmarshal([]byte(imgs), &p.Images)
		out = append(out, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}

	// 重要：rows 必须先关，否则下面查评论会占死唯一连接
	for i := range out {
		out[i].Comments, _ = s.CommentsOf(ctx, out[i].ID, viewer, 3)
	}
	return out, nil
}

// DeletePost 只能删自己的。
func (s *Store) DeletePost(ctx ctxT, uid, postID int64) error {
	var author int64
	err := s.db.QueryRowContext(ctx, `SELECT author_uid FROM posts WHERE id = ?`, postID).Scan(&author)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPostNotFound
	}
	if err != nil {
		return err
	}
	if author != uid {
		return ErrPostNoPerm
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM posts WHERE id = ?`, postID); err != nil {
		return err
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM post_likes WHERE post_id = ?`, postID)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM post_comments WHERE post_id = ?`, postID)
	return nil
}

// ToggleLike 点赞/取消。返回新的点赞数和当前状态。
func (s *Store) ToggleLike(ctx ctxT, uid, postID int64) (liked bool, count int, err error) {
	var exists int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM post_likes WHERE post_id = ? AND uid = ?`, postID, uid).Scan(&exists); err != nil {
		return false, 0, err
	}

	if exists > 0 {
		if _, err := s.db.ExecContext(ctx,
			`DELETE FROM post_likes WHERE post_id = ? AND uid = ?`, postID, uid); err != nil {
			return false, 0, err
		}
	} else {
		if _, err := s.db.ExecContext(ctx,
			`INSERT INTO post_likes(post_id, uid, created_at) VALUES(?,?,?)`, postID, uid, nowMs()); err != nil {
			return false, 0, err
		}
	}

	// 计数从明细算，不做自增字段——不会飘
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM post_likes WHERE post_id = ?`, postID).Scan(&count); err != nil {
		return false, 0, err
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE posts SET like_count = ? WHERE id = ?`, count, postID); err != nil {
		return false, 0, err
	}
	return exists == 0, count, nil
}

func (s *Store) likePost(ctx ctxT, uid, postID int64) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO post_likes(post_id, uid, created_at)
        VALUES (?, ?, ?) ON CONFLICT(post_id, uid) DO NOTHING`, postID, uid, nowMs())
	if err != nil {
		return 0, err
	}
	var count int
	err = tx.QueryRowContext(ctx, `UPDATE posts SET like_count =
        (SELECT COUNT(*) FROM post_likes WHERE post_id = ?) WHERE id = ? RETURNING like_count`,
		postID, postID).Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, tx.Commit()
}

func (s *Store) canViewPost(ctx ctxT, uid, postID int64) (bool, error) {
	var visible bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
        SELECT 1 FROM posts p WHERE p.id = ? AND (
            p.author_uid = ? OR p.visibility = 1 OR
            (p.visibility = 0 AND EXISTS (
                SELECT 1 FROM friendships f WHERE f.uid = ? AND f.peer_uid = p.author_uid AND f.status = 1
            ))
        ))`, postID, uid, uid).Scan(&visible)
	return visible, err
}

// AddComment 评论。
func (s *Store) AddComment(ctx ctxT, uid, postID int64, content string) (*PostComment, error) {
	return s.addCommentReply(ctx, uid, postID, content, nil)
}

func (s *Store) addCommentReply(ctx ctxT, uid, postID int64, content string, replyTo *int64) (*PostComment, error) {
	visible, err := s.canViewPost(ctx, uid, postID)
	if err != nil {
		return nil, err
	}
	if !visible {
		return nil, errors.New("动态不可访问")
	}
	var replyName string
	if replyTo != nil {
		err := s.db.QueryRowContext(ctx, `SELECT COALESCE(u.display_name, '') FROM post_comments c
            LEFT JOIN users u ON u.uid = c.uid WHERE c.id = ? AND c.post_id = ?`, *replyTo, postID).Scan(&replyName)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errors.New("评论已删除或不属于该动态")
		}
		if err != nil {
			return nil, err
		}
	}
	body := strings.TrimSpace(content)
	if body == "" {
		return nil, errors.New("评论不能为空")
	}
	if len([]rune(body)) > 500 {
		return nil, ErrCommentTooLong
	}

	now := nowMs()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO post_comments(post_id, uid, content, created_at, reply_to) VALUES(?,?,?,?,?)`,
		postID, uid, body, now, replyTo)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()

	// 计数同样是算出来的
	var n int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM post_comments WHERE post_id = ?`, postID).Scan(&n)
	_, _ = s.db.ExecContext(ctx, `UPDATE posts SET comment_count = ? WHERE id = ?`, n, postID)

	u, _ := s.GetUser(ctx, uid)
	c := &PostComment{ID: id, PostID: postID, UID: uid, Content: body, CreatedAt: now, Mine: true, ReplyTo: replyTo, ReplyName: replyName}
	if u != nil {
		c.Name, c.Alias = u.DisplayName, u.Alias
	}
	return c, nil
}

// CommentsOf 取评论，limit<=0 表示全部。
func (s *Store) CommentsOf(ctx ctxT, postID, viewer int64, limit int) ([]PostComment, error) {
	return s.commentsAfter(ctx, postID, viewer, 0, limit)
}

func (s *Store) commentsAfter(ctx ctxT, postID, viewer, after int64, limit int) ([]PostComment, error) {
	q := `
SELECT c.id, c.post_id, c.uid, COALESCE(u.display_name,''), COALESCE(u.alias,''), COALESCE(u.custom_id,''),
       c.content, c.created_at, c.reply_to, COALESCE(parent_user.display_name,'')
  FROM post_comments c LEFT JOIN users u ON u.uid = c.uid
  LEFT JOIN post_comments parent ON parent.id = c.reply_to AND parent.post_id = c.post_id
  LEFT JOIN users parent_user ON parent_user.uid = parent.uid
 WHERE c.post_id = ? AND c.id > ? ORDER BY c.id ASC`
	args := []any{postID, after}
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []PostComment{}
	for rows.Next() {
		var c PostComment
		if err := rows.Scan(&c.ID, &c.PostID, &c.UID, &c.Name, &c.Alias, &c.CustomID, &c.Content, &c.CreatedAt, &c.ReplyTo, &c.ReplyName); err != nil {
			return nil, err
		}
		c.Mine = c.UID == viewer
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteComment 自己发的、或者动态作者，都能删。
func (s *Store) DeleteComment(ctx ctxT, uid, commentID int64) error {
	var owner, postAuthor int64
	err := s.db.QueryRowContext(ctx, `
SELECT c.uid, COALESCE(p.author_uid,0)
  FROM post_comments c LEFT JOIN posts p ON p.id = c.post_id
 WHERE c.id = ?`, commentID).Scan(&owner, &postAuthor)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPostNotFound
	}
	if err != nil {
		return err
	}
	if uid != owner && uid != postAuthor {
		return ErrPostNoPerm
	}

	var postID int64
	_ = s.db.QueryRowContext(ctx, `SELECT post_id FROM post_comments WHERE id = ?`, commentID).Scan(&postID)
	if _, err := s.db.ExecContext(ctx, `DELETE FROM post_comments WHERE id = ?`, commentID); err != nil {
		return err
	}
	var n int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM post_comments WHERE post_id = ?`, postID).Scan(&n)
	_, _ = s.db.ExecContext(ctx, `UPDATE posts SET comment_count = ? WHERE id = ?`, n, postID)
	return nil
}
