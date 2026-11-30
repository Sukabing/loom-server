package main

import (
	"fmt"
	"testing"
)

func mkUsers(t *testing.T, store *Store, names ...string) []int64 {
	t.Helper()
	out := make([]int64, len(names))
	for i, n := range names {
		_, _, uid, err := store.CreateAccessKey(t.Context(), n)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = uid
	}
	return out
}

// ─── 建群与成员 ──────────────────────────────────────────

func TestCreateGroupAndMembers(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "owner", "a", "b")

	g, err := store.CreateGroup(ctx, u[0], "测试群", []int64{u[1], u[2]})
	if err != nil {
		t.Fatal(err)
	}
	if g.MemberCount != 3 {
		t.Fatalf("成员数应为 3，实际 %d", g.MemberCount)
	}
	if g.MyRole != RoleOwner {
		t.Fatalf("创建者应是群主，实际 role=%d", g.MyRole)
	}

	members, _ := store.ListMembers(ctx, g.ID)
	if len(members) != 3 {
		t.Fatalf("成员列表应有 3 人，实际 %d", len(members))
	}
	// 排序：群主在最前
	if members[0].Role != RoleOwner {
		t.Fatalf("列表首位应是群主，实际 role=%d", members[0].Role)
	}

	// 每个成员都该看到这个群
	for _, uid := range u {
		gs, _ := store.ListGroups(ctx, uid)
		if len(gs) != 1 {
			t.Fatalf("uid=%d 应看到 1 个群，实际 %d", uid, len(gs))
		}
	}
}

func TestGroupMemberLimit(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "o", "a")

	g, _ := store.CreateGroup(ctx, u[0], "小群", nil)
	// 把上限压到 2
	if _, err := store.db.Exec(`UPDATE groups SET max_members = 2 WHERE id = ?`, g.ID); err != nil {
		t.Fatal(err)
	}

	if err := store.InviteMembers(ctx, g.ID, u[0], []int64{u[1]}); err != nil {
		t.Fatalf("第 2 人应能进: %v", err)
	}

	u3 := mkUsers(t, store, "c")
	if err := store.InviteMembers(ctx, g.ID, u[0], []int64{u3[0]}); err != ErrGroupFull {
		t.Fatalf("超上限应报 ErrGroupFull，实际: %v", err)
	}

	// 计数不能超卖
	var count int
	_ = store.db.QueryRow(`SELECT member_count FROM groups WHERE id = ?`, g.ID).Scan(&count)
	if count != 2 {
		t.Fatalf("计数应为 2，实际 %d", count)
	}
}

// ─── 权限矩阵 ────────────────────────────────────────────

func TestPermissionMatrix(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "owner", "admin", "member", "outsider")

	g, _ := store.CreateGroup(ctx, u[0], "权限测试群", []int64{u[1], u[2]})
	owner, admin, member, outsider := u[0], u[1], u[2], u[3]

	// 群主设管理员
	if err := store.SetAdmin(ctx, g.ID, owner, admin, true); err != nil {
		t.Fatalf("群主应能设管理员: %v", err)
	}
	// 管理员不能设管理员
	if err := store.SetAdmin(ctx, g.ID, admin, member, true); err != ErrPermission {
		t.Fatalf("管理员设管理员应被拒，实际: %v", err)
	}

	// 管理员能踢普通成员
	if err := store.KickMember(ctx, g.ID, admin, member, false); err != nil {
		t.Fatalf("管理员应能踢成员: %v", err)
	}
	// 但踢完要能加回来继续测
	if err := store.InviteMembers(ctx, g.ID, owner, []int64{member}); err != nil {
		t.Fatal(err)
	}

	// 管理员不能踢管理员
	if err := store.KickMember(ctx, g.ID, admin, admin, false); err != ErrPermission {
		t.Fatalf("管理员踢管理员应被拒，实际: %v", err)
	}
	// 管理员不能踢群主
	if err := store.KickMember(ctx, g.ID, admin, owner, false); err != ErrPermission {
		t.Fatalf("管理员踢群主应被拒，实际: %v", err)
	}
	// 普通成员不能踢人
	if err := store.KickMember(ctx, g.ID, member, admin, false); err != ErrPermission {
		t.Fatalf("成员踢人应被拒，实际: %v", err)
	}
	// 局外人什么都不能做
	if err := store.KickMember(ctx, g.ID, outsider, member, false); err != ErrNotMember {
		t.Fatalf("局外人应报 ErrNotMember，实际: %v", err)
	}

	// 群主不能直接退群
	if err := store.LeaveGroup(ctx, g.ID, owner); err != ErrOwnerLeave {
		t.Fatalf("群主退群应被拒，实际: %v", err)
	}
	// 成员能退
	if err := store.LeaveGroup(ctx, g.ID, member); err != nil {
		t.Fatalf("成员应能退群: %v", err)
	}
}

func TestMuteAndSpeak(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "boss", "mod", "pleb")

	g, _ := store.CreateGroup(ctx, u[0], "禁言测试", []int64{u[1], u[2]})
	boss, mod, pleb := u[0], u[1], u[2]
	store.SetAdmin(ctx, g.ID, boss, mod, true)
	cid := GroupCID(g.ID)

	// 正常能发
	if _, _, err := store.SendMessage(ctx, cid, pleb, "d", "msg-0", 1, "hi"); err != nil {
		t.Fatalf("正常发言应成功: %v", err)
	}

	// 禁言 60 秒
	if err := store.MuteMember(ctx, g.ID, mod, pleb, nowMs()+60000); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.SendMessage(ctx, cid, pleb, "d", "m1", 1, "hi"); err != ErrMuted {
		t.Fatalf("被禁言应发不出去，实际: %v", err)
	}
	// 管理员不受单点禁言影响（这里 mod 没被禁）
	if _, _, err := store.SendMessage(ctx, cid, mod, "d", "m2", 1, "mod"); err != nil {
		t.Fatalf("管理员应能发言: %v", err)
	}

	// 解除禁言
	store.MuteMember(ctx, g.ID, mod, pleb, 0)
	if _, _, err := store.SendMessage(ctx, cid, pleb, "d", "m3", 1, "hi again"); err != nil {
		t.Fatalf("解除后应能发言: %v", err)
	}

	// 全员禁言：普通成员哑火，管理员照说
	store.SetGroupMuteAll(ctx, g.ID, boss, true)
	if _, _, err := store.SendMessage(ctx, cid, pleb, "d", "m4", 1, "?"); err != ErrGroupMuted {
		t.Fatalf("全员禁言下成员应发不出去，实际: %v", err)
	}
	if _, _, err := store.SendMessage(ctx, cid, mod, "d", "m5", 1, "admin still here"); err != nil {
		t.Fatalf("管理员不受全员禁言限制: %v", err)
	}
}

// ─── 群消息扇出 ──────────────────────────────────────────

func TestGroupMessageFanout(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "one", "two", "three")

	g, _ := store.CreateGroup(ctx, u[0], "扇出测试", []int64{u[1], u[2]})
	cid := GroupCID(g.ID)

	if _, _, err := store.SendMessage(ctx, cid, u[0], "d", "gm-1", 1, "大家好"); err != nil {
		t.Fatal(err)
	}

	// 其他两人各 +1 未读，发送者自己 0
	for i, uid := range u {
		st, err := store.GetConversationState(ctx, uid, cid)
		if err != nil {
			t.Fatal(err)
		}
		want := 1
		if i == 0 {
			want = 0
		}
		if st.Unread != want {
			t.Fatalf("uid=%d 未读应为 %d，实际 %d", uid, want, st.Unread)
		}
	}

	// 群会话出现在每个人的列表里
	for _, uid := range u {
		list, _ := store.ListConversations(ctx, uid)
		found := false
		for _, c := range list {
			if c.ID == cid && c.Kind == 2 {
				found = true
				if c.MemberCount != 3 {
					t.Fatalf("群会话应带成员数 3，实际 %d", c.MemberCount)
				}
			}
		}
		if !found {
			t.Fatalf("uid=%d 的会话列表里没有群会话", uid)
		}
	}
}

// ─── 撤回 ────────────────────────────────────────────────

func TestRecallWindow(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "x", "y")
	cid := C2CID(u[0], u[1])

	msg, _, err := store.SendMessage(ctx, cid, u[0], "d", "r1", 1, "说错话了")
	if err != nil {
		t.Fatal(err)
	}

	// 本人 2 分钟内能撤
	m, err := store.RecallMessage(ctx, cid, u[0], msg.ID)
	if err != nil {
		t.Fatalf("窗口内应能撤回: %v", err)
	}
	if m.Status != 1 || m.Content != "" {
		t.Fatalf("撤回后 status=1 且正文清空，实际 status=%d content=%q", m.Status, m.Content)
	}

	// 幂等
	if _, err := store.RecallMessage(ctx, cid, u[0], msg.ID); err != nil {
		t.Fatalf("重复撤回应幂等成功，实际: %v", err)
	}

	// 别人不能撤我的
	msg2, _, _ := store.SendMessage(ctx, cid, u[0], "d", "r2", 1, "另一条")
	if _, err := store.RecallMessage(ctx, cid, u[1], msg2.ID); err != ErrRecallPerm {
		t.Fatalf("非本人应报 ErrRecallPerm，实际: %v", err)
	}

	// 超时不能撤（把时间往前挪 3 分钟）
	var id int64
	_ = store.db.QueryRow(`SELECT id FROM messages WHERE client_msg_id = 'r2'`).Scan(&id)
	_, _ = store.db.Exec(`UPDATE messages SET created_at = created_at - 180000 WHERE id = ?`, id)
	if _, err := store.RecallMessage(ctx, cid, u[0], id); err != ErrRecallWindow {
		t.Fatalf("超时应报 ErrRecallWindow，实际: %v", err)
	}
}

func TestGroupAdminCanRecallOthers(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "boss", "member")

	g, _ := store.CreateGroup(ctx, u[0], "管理员撤回", []int64{u[1]})
	cid := GroupCID(g.ID)

	msg, _, _ := store.SendMessage(ctx, cid, u[1], "d", "bad-1", 1, "违规内容")

	// 群主可以撤成员的（且不受 2 分钟限制）
	m, err := store.RecallMessage(ctx, cid, u[0], msg.ID)
	if err != nil {
		t.Fatalf("群主应能撤他人消息: %v", err)
	}
	if m.RecalledBy != u[0] {
		t.Fatalf("撤回人应记录为群主 %d，实际 %d", u[0], m.RecalledBy)
	}
}

// ─── @ 提及 ──────────────────────────────────────────────

func TestMentionParsing(t *testing.T) {
	cases := []struct {
		content string
		want    int
	}{
		{`{"text":"@张三 看这个","at":[3]}`, 1},
		{`{"text":"@全体","at":[]}`, 0},
		{`{"text":"@a @b","at":[1,2,1]}`, 2}, // 去重
		{`普通文本`, 0},
		{`{"text":"x","at":[0]}`, 0}, // 0 无效
	}
	for _, c := range cases {
		got := ParseMentions(c.content)
		if len(got) != c.want {
			t.Fatalf("ParseMentions(%q) 期望 %d 个，实际 %d (%v)", c.content, c.want, len(got), got)
		}
	}
}

func TestMentionFilteredToMembers(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "p1", "p2", "stranger")

	g, _ := store.CreateGroup(ctx, u[0], "@过滤", []int64{u[1]})
	cid := GroupCID(g.ID)

	// @ 了群成员 + 局外人
	got := store.FilterMentions(ctx, cid, []int64{u[0], u[1], u[2]})
	if len(got) != 2 {
		t.Fatalf("@ 应只保留 2 个群成员，实际 %v", got)
	}
	for _, uid := range got {
		if uid == u[2] {
			t.Fatal("局外人不该出现在 @ 结果里")
		}
	}

	// 单聊不支持 @
	if got := store.FilterMentions(ctx, C2CID(u[0], u[1]), []int64{u[1]}); len(got) != 0 {
		t.Fatalf("单聊不该有 @，实际 %v", got)
	}
}

// ─── 群生命周期 ──────────────────────────────────────────

func TestDismissAndTransfer(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "old", "new")

	g, _ := store.CreateGroup(ctx, u[0], "转让测试", []int64{u[1]})

	// 转让
	if err := store.TransferOwner(ctx, g.ID, u[0], u[1]); err != nil {
		t.Fatalf("转让失败: %v", err)
	}
	g2, _ := store.GetGroup(ctx, g.ID, u[1])
	if g2.OwnerUID != u[1] || g2.MyRole != RoleOwner {
		t.Fatalf("转让后群主应为 %d，实际 owner=%d role=%d", u[1], g2.OwnerUID, g2.MyRole)
	}

	// 原群主现在能退群了
	if err := store.LeaveGroup(ctx, g.ID, u[0]); err != nil {
		t.Fatalf("转让后退群应成功: %v", err)
	}

	// 解散
	if err := store.DismissGroup(ctx, g.ID, u[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetGroup(ctx, g.ID, u[1]); err != ErrGroupNotFound {
		t.Fatalf("解散后应查不到，实际: %v", err)
	}
	// 解散后列表里也没了
	gs, _ := store.ListGroups(ctx, u[1])
	if len(gs) != 0 {
		t.Fatalf("解散后不该出现在列表里，实际 %d 个", len(gs))
	}
	convs, err := store.ListConversations(ctx, u[1])
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range convs {
		if c.ID == GroupCID(g.ID) {
			t.Fatal("解散的群仍出现在会话列表")
		}
	}
}

func TestGroupSeqSharedByAll(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "g1", "g2", "g3")
	g, _ := store.CreateGroup(ctx, u[0], "seq 测试", []int64{u[1], u[2]})
	cid := GroupCID(g.ID)

	// 三个人轮流发，seq 应该连续递增
	for i := 0; i < 6; i++ {
		sender := u[i%3]
		if _, _, err := store.SendMessage(ctx, cid, sender, "d",
			fmt.Sprintf("g-%d", i), 1, fmt.Sprintf("msg%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	msgs, _ := store.MessagesAfter(ctx, cid, 0, 100)
	if len(msgs) != 6 {
		t.Fatalf("应有 6 条，实际 %d", len(msgs))
	}
	for i, m := range msgs {
		if m.Seq != int64(i+1) {
			t.Fatalf("seq 应连续，第 %d 条是 %d", i+1, m.Seq)
		}
	}
}

// 群短码：创建时有、能反查、三种叫法都能定位到同一个群。
//
// "给群一个 id"不是为了好看：聊天机器人 这类外部接入方手里只有用户念得出来的东西
// （短码或群号），不该被要求知道 grp_<自增id>。
func TestGroupAlias(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "owner", "bob")

	g, err := store.CreateGroup(ctx, u[0], "有短码的群", []int64{u[1]})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Alias) != 4 {
		t.Fatalf("群短码应为 4 字符，got %q", g.Alias)
	}

	// 三种叫法都该命中同一个群
	for _, ref := range []string{g.Alias, g.GroupNo, fmt.Sprintf("grp_%d", g.ID), fmt.Sprintf("%d", g.ID)} {
		got, err := store.ResolveGroup(ctx, ref)
		if err != nil {
			t.Fatalf("用 %q 定位群失败: %v", ref, err)
		}
		if got.ID != g.ID {
			t.Fatalf("用 %q 定位到错误的群: %d != %d", ref, got.ID, g.ID)
		}
		if got.Alias != g.Alias || got.GroupNo != g.GroupNo {
			t.Fatalf("定位回来的群字段不一致: %+v", got)
		}
	}

	// 不存在的短码要报错，不能静默返回第一个群
	if _, err := store.ResolveGroup(ctx, "zzzz"); err == nil {
		t.Fatal("不存在的短码应当报错")
	}

	// 列表里也要带短码（客户端要显示）
	list, err := store.ListGroups(ctx, u[1])
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Alias != g.Alias {
		t.Fatalf("群列表应带短码，got %+v", list)
	}
}

// 邀请制：被邀请的人**同意之后**才进群。
//
// 以前是直接把人塞进群 —— 对方一觉醒来发现自己在陌生群里。这里盯三件事：
//  1. 邀请只生成待处理记录，成员数不变
//  2. 同意后才真的入群（计数/成员列表/会话行都到位）
//  3. 拒绝或重复处理不能把人拉进去
func TestGroupInviteNeedsConsent(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "owner", "guest", "other")
	owner, guest, other := u[0], u[1], u[2]

	g, err := store.CreateGroup(ctx, owner, "需要同意才能进", nil)
	if err != nil {
		t.Fatal(err)
	}

	// ① 发邀请：只落记录，不入群
	invited, err := store.InviteToGroup(ctx, g.ID, owner, []int64{guest}, "来玩")
	if err != nil {
		t.Fatal(err)
	}
	if len(invited) != 1 || invited[0] != guest {
		t.Fatalf("应该产生一条邀请，got %v", invited)
	}
	members, _ := store.ListMembers(ctx, g.ID)
	if len(members) != 1 {
		t.Fatalf("邀请阶段不该入群，成员数应为 1，got %d", len(members))
	}

	list, err := store.ListGroupInvites(ctx, guest)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].GroupName != "需要同意才能进" || list[0].Message != "来玩" {
		t.Fatalf("待处理邀请应带群名与留言，got %+v", list)
	}

	// 别人不能替我处理
	if _, err := store.AnswerGroupInvite(ctx, list[0].ID, other, true); err == nil {
		t.Fatal("非收件人处理邀请应当失败")
	}

	// ② 同意 → 入群
	g2, err := store.AnswerGroupInvite(ctx, list[0].ID, guest, true)
	if err != nil {
		t.Fatal(err)
	}
	if g2.MemberCount != 2 {
		t.Fatalf("同意后成员数应为 2，got %d", g2.MemberCount)
	}
	members, _ = store.ListMembers(ctx, g.ID)
	if len(members) != 2 {
		t.Fatalf("同意后成员列表应为 2，got %d", len(members))
	}

	// ③ 重复处理要拒绝（不能因为"再同意一次"把计数加两遍）
	if _, err := store.AnswerGroupInvite(ctx, list[0].ID, guest, true); err == nil {
		t.Fatal("已处理的邀请不应能再处理")
	}
	if g3, _ := store.GetGroup(ctx, g.ID, owner); g3.MemberCount != 2 {
		t.Fatalf("重复处理不该改变成员数，got %d", g3.MemberCount)
	}

	// ④ 拒绝：不入群
	inv2, _ := store.InviteToGroup(ctx, g.ID, owner, []int64{other}, "")
	if len(inv2) != 1 {
		t.Fatalf("应发出第二条邀请，got %v", inv2)
	}
	l2, _ := store.ListGroupInvites(ctx, other)
	if _, err := store.AnswerGroupInvite(ctx, l2[0].ID, other, false); err != nil {
		t.Fatal(err)
	}
	members, _ = store.ListMembers(ctx, g.ID)
	if len(members) != 2 {
		t.Fatalf("拒绝后成员数应保持 2，got %d", len(members))
	}
	if left, _ := store.ListGroupInvites(ctx, other); len(left) != 0 {
		t.Fatalf("拒绝后不该还有待处理邀请，got %d", len(left))
	}
}
