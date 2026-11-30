package main

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ─── 群 ─────────────────────────────────────────────────
//
// 角色和权限是 M2 最容易写歪的地方。这里的约定：
//
//	role:   0 成员 · 1 管理员 · 2 群主
//	status: 0 正常 · 1 已退 · 2 被踢 · 3 群黑名单
//
// 三条硬规则：
//   1. 群主不能直接退群（必须先转让或解散），否则群会变成无主群
//   2. 管理员不能踢/禁言另一个管理员，只有群主能
//   3. 成员数用原子计数器，不能 COUNT(*)，否则并发入群会超卖

const (
	RoleMember = 0
	RoleAdmin  = 1
	RoleOwner  = 2
)

const (
	MemberActive  = 0
	MemberLeft    = 1
	MemberKicked  = 2
	MemberBlocked = 3
)

var (
	ErrGroupNotFound = errors.New("群不存在或已解散")
	ErrNotMember     = errors.New("你不在这个群里")
	ErrPermission    = errors.New("权限不足")
	ErrGroupFull     = errors.New("群成员已满")
	ErrOwnerLeave    = errors.New("群主请先转让或解散群")
	ErrMuted         = errors.New("你已被禁言")
	ErrGroupMuted    = errors.New("群已开启全员禁言")
	ErrRecallWindow  = errors.New("超过 2 分钟，无法撤回")
	ErrRecallPerm    = errors.New("只能撤回自己的消息")
)

type Group struct {
	ID int64 `json:"id"`
	// Alias 是对外短码（4 字符），和用户 alias 同一套字符集。
	// 想让外部工具（聊天机器人）引用一个群时用它 —— 自增 id 换库就变。
	Alias       string `json:"alias"`
	GroupNo     string `json:"group_no"`
	Name        string `json:"name"`
	Notice      string `json:"notice"`
	Avatar      string `json:"avatar"`
	OwnerUID    int64  `json:"owner_uid"`
	MemberCount int    `json:"member_count"`
	MaxMembers  int    `json:"max_members"`
	MuteAll     bool   `json:"mute_all"`
	Status      int    `json:"status"`
	CreatedAt   int64  `json:"created_at"`

	// 当前用户在这个群里的身份
	MyRole     int   `json:"my_role"`
	MyMuteTill int64 `json:"my_mute_until"`
}

type GroupMember struct {
	UID      int64  `json:"uid"`
	Alias    string `json:"alias"`
	CustomID string `json:"custom_id"`
	Name     string `json:"display_name"`
	// Avatar 是 file_id；对方把资料设成不公开时留空，前端回退到首字
	Avatar    string `json:"avatar"`
	Role      int    `json:"role"`
	Status    int    `json:"status"`
	MuteUntil int64  `json:"mute_until"`
	JoinTime  int64  `json:"join_time"`
}

// newGroupNo 生成为对外群号。短、纯数字，方便口头传播。
func newGroupNo() string {
	b := make([]byte, 8)
	mustRand(b)
	var sb strings.Builder
	for _, v := range b {
		sb.WriteByte("0123456789"[v%10])
	}
	return sb.String()
}

// ─── 查询 ────────────────────────────────────────────────

func (s *Store) GetGroup(ctx ctxT, gid, viewer int64) (*Group, error) {
	var g Group
	var muteAll int
	err := s.db.QueryRowContext(ctx, `
SELECT id, COALESCE(alias,''), group_no, name, COALESCE(notice,''), COALESCE(avatar,''), owner_uid,
       member_count, max_members, mute_all, status, created_at
  FROM groups WHERE id = ? AND status != 2`, gid).
		Scan(&g.ID, &g.Alias, &g.GroupNo, &g.Name, &g.Notice, &g.Avatar, &g.OwnerUID,
			&g.MemberCount, &g.MaxMembers, &muteAll, &g.Status, &g.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrGroupNotFound
	}
	if err != nil {
		return nil, err
	}
	g.MuteAll = muteAll == 1

	if viewer > 0 {
		var role, mstatus int
		var muteUntil sql.NullInt64
		e := s.db.QueryRowContext(ctx,
			`SELECT role, status, mute_until FROM group_members WHERE group_id = ? AND uid = ?`,
			gid, viewer).Scan(&role, &mstatus, &muteUntil)
		if e == nil && mstatus == MemberActive {
			g.MyRole = role
			g.MyMuteTill = muteUntil.Int64
		}
	}
	return &g, nil
}

// memberRole 返回此人在群里的角色，不在群里则 ok=false。
func (s *Store) memberRole(ctx ctxT, gid, uid int64) (role int, ok bool, err error) {
	var status int
	err = s.db.QueryRowContext(ctx,
		`SELECT role, status FROM group_members WHERE group_id = ? AND uid = ?`, gid, uid).
		Scan(&role, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return role, status == MemberActive, nil
}

func (s *Store) ListMembers(ctx ctxT, gid int64) ([]GroupMember, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT gm.uid, u.alias, COALESCE(u.custom_id,''), u.display_name,
       CASE WHEN COALESCE(u.profile_public,1) = 1 THEN COALESCE(u.avatar,'') ELSE '' END,
       gm.role, gm.status, COALESCE(gm.mute_until,0), gm.join_time
  FROM group_members gm JOIN users u ON u.uid = gm.uid
 WHERE gm.group_id = ? AND gm.status = 0
 ORDER BY gm.role DESC, gm.join_time ASC`, gid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []GroupMember{}
	for rows.Next() {
		var m GroupMember
		if err := rows.Scan(&m.UID, &m.Alias, &m.CustomID, &m.Name, &m.Avatar, &m.Role, &m.Status,
			&m.MuteUntil, &m.JoinTime); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ResolveGroup 用短码、群号或 "grp_N" 找群。
//
// 三个入口都收，是因为「怎么称呼一个群」在不同地方不一样：
// 口头/外部工具用短码，界面上显示群号，内部代码用 cid。
func (s *Store) ResolveGroup(ctx ctxT, ref string) (*Group, error) {
	ref = strings.TrimSpace(ref)
	ref = strings.TrimPrefix(ref, "@")
	ref = strings.TrimPrefix(ref, "grp_")
	if ref == "" {
		return nil, ErrGroupNotFound
	}
	var (
		id int64
		e  error
	)
	// 纯数字可能是 gid 也可能是群号，两个都试
	if n, convErr := strconv.ParseInt(ref, 10, 64); convErr == nil {
		e = s.db.QueryRowContext(ctx, `SELECT id FROM groups WHERE id = ? AND status = 0`, n).Scan(&id)
		if e != nil {
			e = s.db.QueryRowContext(ctx, `SELECT id FROM groups WHERE group_no = ? AND status = 0`, ref).Scan(&id)
		}
	} else {
		e = s.db.QueryRowContext(ctx, `SELECT id FROM groups WHERE alias = ? AND status = 0`, ref).Scan(&id)
	}
	if errors.Is(e, sql.ErrNoRows) {
		return nil, ErrGroupNotFound
	}
	if e != nil {
		return nil, e
	}
	// 用同一个 GetGroup 取详情，保证字段形状一致（viewer=0 表示不关心我的身份）
	return s.GetGroup(ctx, id, 0)
}

func (s *Store) ListGroups(ctx ctxT, uid int64) ([]Group, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT g.id, COALESCE(g.alias,''), g.group_no, g.name, g.notice, g.owner_uid, g.member_count, g.max_members,
       g.mute_all, g.status, g.created_at, gm.role, COALESCE(gm.mute_until,0)
  FROM groups g JOIN group_members gm ON gm.group_id = g.id
 WHERE gm.uid = ? AND gm.status = 0 AND g.status = 0
 ORDER BY gm.join_time DESC`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Group{}
	for rows.Next() {
		var g Group
		var muteAll int
		if err := rows.Scan(&g.ID, &g.Alias, &g.GroupNo, &g.Name, &g.Notice, &g.OwnerUID,
			&g.MemberCount, &g.MaxMembers, &muteAll, &g.Status, &g.CreatedAt,
			&g.MyRole, &g.MyMuteTill); err != nil {
			return nil, err
		}
		g.MuteAll = muteAll == 1
		out = append(out, g)
	}
	return out, rows.Err()
}

// ─── 建群 / 成员操作 ────────────────────────────────────

func (s *Store) CreateGroup(ctx ctxT, ownerUID int64, name string, initialMembers []int64) (*Group, error) {
	if strings.TrimSpace(name) == "" || len([]rune(name)) > 30 {
		return nil, errors.New("群名需要 1~30 个字符")
	}
	now := nowMs()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// 群号唯一
	var groupNo string
	for i := 0; i < 10; i++ {
		groupNo = newGroupNo()
		var n int
		_ = tx.QueryRow(`SELECT COUNT(*) FROM groups WHERE group_no = ?`, groupNo).Scan(&n)
		if n == 0 {
			break
		}
	}

	// 群短码同样要唯一；撞了就重抽（8 位 32 进制的空间足够大，重试几次必成）
	var groupAlias string
	for i := 0; i < 10; i++ {
		groupAlias = newAlias()
		var n int
		_ = tx.QueryRow(`SELECT COUNT(*) FROM groups WHERE alias = ?`, groupAlias).Scan(&n)
		if n == 0 {
			break
		}
	}

	res, err := tx.ExecContext(ctx, `
INSERT INTO groups(group_no, alias, name, owner_uid, member_count, created_at)
VALUES(?,?,?,?,1,?)`, groupNo, groupAlias, name, ownerUID, now)
	if err != nil {
		return nil, err
	}
	gid, _ := res.LastInsertId()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO group_members(group_id, uid, role, status, join_time) VALUES(?,?,2,0,?)`,
		gid, ownerUID, now); err != nil {
		return nil, err
	}

	seen := map[int64]bool{ownerUID: true}
	for _, uid := range initialMembers {
		if uid == 0 || seen[uid] {
			continue
		}
		seen[uid] = true
		if _, err := tx.ExecContext(ctx, `
INSERT INTO group_members(group_id, uid, role, status, inviter_uid, join_time) VALUES(?,?,0,0,?,?)
ON CONFLICT(group_id, uid) DO UPDATE SET status = 0`, gid, uid, ownerUID, now); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE groups SET member_count = member_count + 1 WHERE id = ?`, gid); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	cid := GroupCID(gid)
	if err := s.EnsureConversationKind(ctx, cid, 2); err != nil {
		return nil, err
	}
	// 给建群时的成员都开一个会话行
	members, _ := s.conversationMembers(ctx, cid)
	for _, uid := range members {
		_ = s.ensureUserConversation(ctx, uid, cid, now)
	}

	return s.GetGroup(ctx, gid, ownerUID)
}

// UpdateGroupProfile 改群名/公告/头像颜色。管理员以上。
func (s *Store) UpdateGroupProfile(ctx ctxT, gid, operator int64, name, notice, avatar *string) error {
	opRole, ok, err := s.memberRole(ctx, gid, operator)
	if err != nil {
		return err
	}
	if !ok || opRole < RoleAdmin {
		return ErrPermission
	}
	if name != nil {
		n := strings.TrimSpace(*name)
		if n == "" || len([]rune(n)) > 30 {
			return errors.New("群名需要 1~30 个字符")
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE groups SET name = ? WHERE id = ?`, n, gid); err != nil {
			return err
		}
	}
	if notice != nil {
		if len([]rune(*notice)) > 500 {
			return errors.New("公告最多 500 字")
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE groups SET notice = ? WHERE id = ?`, *notice, gid); err != nil {
			return err
		}
	}
	if avatar != nil {
		// M4 阶段头像用色值/emoji，不做图片上传
		if _, err := s.db.ExecContext(ctx, `UPDATE groups SET avatar = ? WHERE id = ?`, *avatar, gid); err != nil {
			return err
		}
	}
	return nil
}

// InviteMembers 拉人。已退/被踢的可以重新拉进来。
func (s *Store) InviteMembers(ctx ctxT, gid, operator int64, uids []int64) error {
	opRole, ok, err := s.memberRole(ctx, gid, operator)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotMember
	}
	// 普通成员也能拉人，邀请仍需受邀者接受
	if opRole < RoleMember {
		return ErrPermission
	}
	for _, uid := range uids {
		if uid == 0 || uid == operator {
			continue
		}
		if err := s.addMember(ctx, gid, uid, operator); err != nil {
			return err
		}
	}
	return nil
}

// addMember 把一个人加进群，并维护计数、会话行、离线事件。
//
// 抽出来是因为有两条入口要走同一套动作：直接拉人（InviteMembers）和
// 同意邀请（AnswerGroupInvite）。两边各写一遍必然会漂移 —— 计数多加一次、
// 会话行漏建之类，都是这么来的。**不做权限校验**，由调用方负责。
func (s *Store) addMember(ctx ctxT, gid, uid, operator int64) error {
	var limit, count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT max_members, member_count FROM groups WHERE id = ? AND status = 0`, gid).
		Scan(&limit, &count); err != nil {
		return ErrGroupNotFound
	}

	var status int
	e := s.db.QueryRowContext(ctx,
		`SELECT status FROM group_members WHERE group_id = ? AND uid = ?`, gid, uid).Scan(&status)
	if e == nil && status == MemberActive {
		return nil // 已在群里
	}
	if e == nil && status == MemberBlocked {
		return ErrPermission // 在群黑名单里
	}

	now := nowMs()
	cid := GroupCID(gid)

	// 原子占位：只有真正插入/复活成功才加计数
	res, err := s.db.ExecContext(ctx, `
INSERT INTO group_members(group_id, uid, role, status, inviter_uid, join_time)
VALUES(?,?,0,0,?,?)
ON CONFLICT(group_id, uid) DO UPDATE SET status = 0, leave_time = NULL, inviter_uid = ?
 WHERE group_members.status != 0`, gid, uid, operator, now, operator)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}

	// 计数上限用带条件的 UPDATE 挡，不看上面的 count
	r2, err := s.db.ExecContext(ctx, `
UPDATE groups SET member_count = member_count + 1
 WHERE id = ? AND member_count < max_members`, gid)
	if err != nil {
		return err
	}
	if n, _ := r2.RowsAffected(); n == 0 {
		// 满了，回滚这次加入
		_, _ = s.db.ExecContext(ctx,
			`UPDATE group_members SET status = 1, leave_time = ? WHERE group_id = ? AND uid = ?`,
			now, gid, uid)
		return ErrGroupFull
	}

	_ = s.ensureUserConversation(ctx, uid, cid, now)
	_ = s.emitEvent(ctx, uid, EvGroupJoin, map[string]any{
		"gid": gid, "operator": operator,
	})
	return nil
}

// GroupInvite 一条群邀请（待处理或已处理）。
type GroupInvite struct {
	ID           int64  `json:"id"`
	GroupID      int64  `json:"group_id"`
	GroupName    string `json:"group_name"`
	GroupNo      string `json:"group_no"`
	GroupAlias   string `json:"group_alias"`
	FromUID      int64  `json:"from_uid"`
	FromName     string `json:"from_name"`
	FromAlias    string `json:"from_alias"`
	FromCustomID string `json:"from_custom_id"`
	ToUID        int64  `json:"to_uid"`
	Message      string `json:"message"`
	Status       int    `json:"status"` // 0 待处理 1 同意 2 拒绝 3 已失效
	CreatedAt    int64  `json:"created_at"`
}

// InviteToGroup 发群邀请（不是直接拉人）。
//
// 和 InviteMembers 的区别就是这一步：对方**同意之后**才真正入群。
// 返回实际新增的邀请（已在群 / 已有待处理邀请 / 在黑名单里的会被跳过）。
func (s *Store) InviteToGroup(ctx ctxT, gid, operator int64, uids []int64, message string) ([]int64, error) {
	role, ok, err := s.memberRole(ctx, gid, operator)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotMember
	}
	if role < RoleMember {
		return nil, ErrPermission
	}

	now := nowMs()
	out := []int64{}
	for _, uid := range uids {
		if uid == 0 || uid == operator {
			continue
		}
		// 已在群里就不再邀请
		var status int
		if e := s.db.QueryRowContext(ctx,
			`SELECT status FROM group_members WHERE group_id = ? AND uid = ?`, gid, uid).Scan(&status); e == nil {
			if status == MemberActive {
				continue
			}
			if status == MemberBlocked {
				continue // 被拉黑过，邀请也不发
			}
		}
		if _, err := s.db.ExecContext(ctx, `
INSERT INTO group_invites(group_id, from_uid, to_uid, message, status, created_at, updated_at)
VALUES(?,?,?,?,0,?,?)
ON CONFLICT(group_id, to_uid) WHERE status = 0
DO UPDATE SET from_uid = excluded.from_uid, message = excluded.message, updated_at = excluded.updated_at`,
			gid, operator, uid, message, now, now); err != nil {
			return out, err
		}
		out = append(out, uid)
	}
	return out, nil
}

// ListGroupInvites 我收到的待处理邀请（带群名与邀请人，前端直接能渲染）。
func (s *Store) ListGroupInvites(ctx ctxT, uid int64) ([]GroupInvite, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT i.id, i.group_id, COALESCE(g.name,''), COALESCE(g.group_no,''), COALESCE(g.alias,''),
       i.from_uid, COALESCE(u.display_name,''), COALESCE(u.alias,''), COALESCE(u.custom_id,''),
       i.to_uid, i.message, i.status, i.created_at
  FROM group_invites i
  LEFT JOIN groups g ON g.id = i.group_id
  LEFT JOIN users  u ON u.uid = i.from_uid
 WHERE i.to_uid = ? AND i.status = 0 AND g.status = 0
 ORDER BY i.id DESC`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GroupInvite{}
	for rows.Next() {
		var v GroupInvite
		if err := rows.Scan(&v.ID, &v.GroupID, &v.GroupName, &v.GroupNo, &v.GroupAlias,
			&v.FromUID, &v.FromName, &v.FromAlias, &v.FromCustomID, &v.ToUID, &v.Message,
			&v.Status, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// AnswerGroupInvite 同意 / 拒绝一条邀请。
//
// 同意才真正入群；入群这一步复用 InviteMembers 的单人逻辑，保证计数、
// 会话行、离线事件和以前"直接拉人"完全一致 —— 只是多了一道同意。
func (s *Store) AnswerGroupInvite(ctx ctxT, inviteID, uid int64, accept bool) (*Group, error) {
	var gid, toUID, fromUID int64
	var status int
	err := s.db.QueryRowContext(ctx,
		`SELECT group_id, to_uid, from_uid, status FROM group_invites WHERE id = ?`, inviteID).
		Scan(&gid, &toUID, &fromUID, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("邀请不存在")
	}
	if err != nil {
		return nil, err
	}
	if toUID != uid {
		return nil, ErrPermission
	}
	if status != 0 {
		return nil, errors.New("这条邀请已经处理过了")
	}

	now := nowMs()
	newStatus := 2
	if accept {
		newStatus = 1
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE group_invites SET status = ?, updated_at = ? WHERE id = ? AND status = 0`,
		newStatus, now, inviteID); err != nil {
		return nil, err
	}

	if accept {
		// 走和"直接拉人"完全相同的入群路径（用邀请人当 inviter，便于追溯来源）
		if err := s.addMember(ctx, gid, uid, fromUID); err != nil {
			// 入群失败（群满/被拉黑）就把邀请退回待处理，让用户知道没成功
			_, _ = s.db.ExecContext(ctx,
				`UPDATE group_invites SET status = 0, updated_at = ? WHERE id = ?`, now, inviteID)
			return nil, err
		}
	}
	return s.GetGroup(ctx, gid, uid)
}

// LeaveGroup 退群。群主必须先把群转让或解散。
func (s *Store) LeaveGroup(ctx ctxT, gid, uid int64) error {
	role, ok, err := s.memberRole(ctx, gid, uid)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotMember
	}
	if role == RoleOwner {
		return ErrOwnerLeave
	}
	now := nowMs()
	if _, err := s.db.ExecContext(ctx,
		`UPDATE group_members SET status = 1, leave_time = ? WHERE group_id = ? AND uid = ?`,
		now, gid, uid); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE groups SET member_count = MAX(0, member_count - 1) WHERE id = ?`, gid)
	return err
}

// KickMember 踢人。管理员不能踢管理员，只有群主能。
func (s *Store) KickMember(ctx ctxT, gid, operator, target int64, blacklist bool) error {
	opRole, ok, err := s.memberRole(ctx, gid, operator)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotMember
	}
	if opRole < RoleAdmin {
		return ErrPermission
	}
	tRole, tok, _ := s.memberRole(ctx, gid, target)
	if !tok {
		return errors.New("对方不在群里")
	}
	if tRole >= opRole {
		return ErrPermission // 不能踢同级或更高级
	}
	if tRole == RoleOwner {
		return ErrPermission
	}

	now := nowMs()
	newStatus := MemberKicked
	if blacklist {
		newStatus = MemberBlocked
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE group_members SET status = ?, leave_time = ? WHERE group_id = ? AND uid = ?`,
		newStatus, now, gid, target); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE groups SET member_count = MAX(0, member_count - 1) WHERE id = ?`, gid)
	return err
}

// SetAdmin 设/撤管理员。只有群主能。
func (s *Store) SetAdmin(ctx ctxT, gid, operator, target int64, on bool) error {
	opRole, ok, err := s.memberRole(ctx, gid, operator)
	if err != nil {
		return err
	}
	if !ok || opRole != RoleOwner {
		return ErrPermission
	}
	tRole, tok, _ := s.memberRole(ctx, gid, target)
	if !tok {
		return errors.New("对方不在群里")
	}
	if tRole == RoleOwner {
		return ErrPermission
	}
	role := RoleMember
	if on {
		role = RoleAdmin
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE group_members SET role = ? WHERE group_id = ? AND uid = ?`, role, gid, target)
	return err
}

// MuteMember 禁言到指定时刻。管理员不能禁言管理员。
func (s *Store) MuteMember(ctx ctxT, gid, operator, target int64, untilMs int64) error {
	opRole, ok, err := s.memberRole(ctx, gid, operator)
	if err != nil {
		return err
	}
	if !ok || opRole < RoleAdmin {
		return ErrPermission
	}
	tRole, tok, _ := s.memberRole(ctx, gid, target)
	if !tok {
		return errors.New("对方不在群里")
	}
	if tRole >= opRole {
		return ErrPermission
	}
	if untilMs <= nowMs() {
		_, err = s.db.ExecContext(ctx,
			`UPDATE group_members SET mute_until = NULL WHERE group_id = ? AND uid = ?`, gid, target)
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE group_members SET mute_until = ? WHERE group_id = ? AND uid = ?`, untilMs, gid, target)
	return err
}

// SetGroupMuteAll 全员禁言。
func (s *Store) SetGroupMuteAll(ctx ctxT, gid, operator int64, on bool) error {
	opRole, ok, err := s.memberRole(ctx, gid, operator)
	if err != nil {
		return err
	}
	if !ok || opRole < RoleAdmin {
		return ErrPermission
	}
	v := 0
	if on {
		v = 1
	}
	_, err = s.db.ExecContext(ctx, `UPDATE groups SET mute_all = ? WHERE id = ?`, v, gid)
	return err
}

// TransferOwner 转让群主。
func (s *Store) TransferOwner(ctx ctxT, gid, operator, target int64) error {
	opRole, ok, err := s.memberRole(ctx, gid, operator)
	if err != nil {
		return err
	}
	if !ok || opRole != RoleOwner {
		return ErrPermission
	}
	_, tok, _ := s.memberRole(ctx, gid, target)
	if !tok {
		return errors.New("对方不在群里")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`UPDATE group_members SET role = ? WHERE group_id = ? AND uid = ?`, RoleAdmin, gid, operator); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE group_members SET role = ? WHERE group_id = ? AND uid = ?`, RoleOwner, gid, target); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE groups SET owner_uid = ? WHERE id = ?`, target, gid); err != nil {
		return err
	}
	return tx.Commit()
}

// DismissGroup 解散。数据保留（status=2），所有查询都会过滤掉。
//
// 成员的会话行要一起隐藏——否则解散后群还在列表里挂着，点进去一片空白。
func (s *Store) DismissGroup(ctx ctxT, gid, operator int64) error {
	opRole, ok, err := s.memberRole(ctx, gid, operator)
	if err != nil {
		return err
	}
	if !ok || opRole != RoleOwner {
		return ErrPermission
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `UPDATE groups SET status = 2 WHERE id = ?`, gid); err != nil {
		return err
	}
	cid := GroupCID(gid)
	if _, err := tx.ExecContext(ctx,
		`UPDATE user_conversations SET hidden = 1, unread = 0, updated_at = ? WHERE conversation_id = ?`,
		nowMs(), cid); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	// 通知在线成员刷新
	members, _ := s.conversationMembers(ctx, cid)
	for _, uid := range members {
		_ = s.emitEvent(ctx, uid, EvGroupLeave, map[string]any{"gid": gid, "reason": "dismissed"})
	}
	return nil
}

// RecalcMemberCount 校准群成员数。
//
// 计数器在正常路径下是准的，但历史数据可能因为早期 bug 飘了。
// 提供这个函数给运维手动跑，也让测试能验证"计数 == 实际人数"。
func (s *Store) RecalcMemberCount(ctx ctxT, gid int64) (int, error) {
	var actual int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM group_members WHERE group_id = ? AND status = 0`, gid).Scan(&actual); err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE groups SET member_count = ? WHERE id = ?`, actual, gid); err != nil {
		return 0, err
	}
	return actual, nil
}

// canSpeak 判断某人在群里是否能发言。
func (s *Store) canSpeak(ctx ctxT, gid, uid int64) error {
	role, ok, err := s.memberRole(ctx, gid, uid)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotMember
	}

	var muteAll int
	var nullMute sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		`SELECT g.mute_all, gm.mute_until FROM groups g
		   JOIN group_members gm ON gm.group_id = g.id AND gm.uid = ?
		  WHERE g.id = ?`, uid, gid).Scan(&muteAll, &nullMute); err != nil {
		return ErrGroupNotFound
	}

	// 管理员和群主不受全员禁言限制
	if muteAll == 1 && role < RoleAdmin {
		return ErrGroupMuted
	}
	if nullMute.Valid && nullMute.Int64 > nowMs() && role < RoleAdmin {
		return ErrMuted
	}
	return nil
}

// GroupCID 群会话 ID。
func GroupCID(gid int64) string { return fmt.Sprintf("grp_%d", gid) }

// parseGroupCID 从会话 ID 解出群号。
func parseGroupCID(cid string) (int64, bool) {
	if !strings.HasPrefix(cid, "grp_") {
		return 0, false
	}
	var gid int64
	if _, err := fmt.Sscanf(cid, "grp_%d", &gid); err != nil {
		return 0, false
	}
	return gid, gid > 0
}
