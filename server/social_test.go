package main

import (
	"testing"
)

// ─── 好友关系：双向、tombstone、反向自动互加 ───────────────

func TestFriendRequestDoubleSided(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()

	_, aliasA, uidA, _ := store.CreateAccessKey(ctx, "alice")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "bob")

	// A 申请 B
	req, err := store.SendFriendRequest(ctx, uidA, uidB, "加个好友")
	if err != nil {
		t.Fatalf("发申请失败: %v", err)
	}

	// 此时还不是好友
	if ok, _ := store.AreFriends(ctx, uidA, uidB); ok {
		t.Fatal("申请阶段不应是好友")
	}

	// B 同意
	changed, err := store.AcceptFriendRequest(ctx, req.ID, uidB)
	if err != nil || !changed {
		t.Fatalf("同意失败: changed=%v err=%v", changed, err)
	}

	// 双向都要成立 —— 这是最容易漏的一条
	for _, pair := range [][2]int64{{uidA, uidB}, {uidB, uidA}} {
		ok, err := store.AreFriends(ctx, pair[0], pair[1])
		if err != nil || !ok {
			t.Fatalf("(%d→%d) 应为好友，实际 ok=%v err=%v", pair[0], pair[1], ok, err)
		}
	}

	// 双方列表里都有对方
	fa, _ := store.ListFriends(ctx, uidA)
	fb, _ := store.ListFriends(ctx, uidB)
	if len(fa) != 1 || len(fb) != 1 {
		t.Fatalf("双方好友列表都该有 1 人，实际 A=%d B=%d", len(fa), len(fb))
	}
	_ = aliasA
}

func TestFriendRequestIdempotent(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()

	_, _, uidA, _ := store.CreateAccessKey(ctx, "a")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "b")

	req, _ := store.SendFriendRequest(ctx, uidA, uidB, "")

	// 连点两次同意
	c1, _ := store.AcceptFriendRequest(ctx, req.ID, uidB)
	c2, _ := store.AcceptFriendRequest(ctx, req.ID, uidB)
	if !c1 || c2 {
		t.Fatalf("第一次应变更，第二次应幂等不重复，实际 c1=%v c2=%v", c1, c2)
	}
}

func TestReverseRequestAutoAccept(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()

	_, _, uidA, _ := store.CreateAccessKey(ctx, "x")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "y")

	// A 申请 B，B 还没处理
	if _, err := store.SendFriendRequest(ctx, uidA, uidB, ""); err != nil {
		t.Fatal(err)
	}

	// B 反过来申请 A —— 应该直接互加，不再走一次确认
	if _, err := store.SendFriendRequest(ctx, uidB, uidA, ""); err != nil {
		t.Fatalf("反向申请应自动互加，实际: %v", err)
	}

	ok, _ := store.AreFriends(ctx, uidA, uidB)
	if !ok {
		t.Fatal("反向申请后应已是好友")
	}
}

func TestDeleteFriendLeavesTombstone(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()

	_, _, uidA, _ := store.CreateAccessKey(ctx, "p")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "q")

	req, _ := store.SendFriendRequest(ctx, uidA, uidB, "")
	store.AcceptFriendRequest(ctx, req.ID, uidB)

	// A 删除 B
	if err := store.DeleteFriend(ctx, uidA, uidB); err != nil {
		t.Fatal(err)
	}

	// 双方列表都清空
	fa, _ := store.ListFriends(ctx, uidA)
	fb, _ := store.ListFriends(ctx, uidB)
	if len(fa) != 0 || len(fb) != 0 {
		t.Fatalf("删除后双方列表都该为空，实际 A=%d B=%d", len(fa), len(fb))
	}

	// tombstone 还在（status=2）
	var status int
	if err := store.db.QueryRow(
		`SELECT status FROM friendships WHERE uid = ? AND peer_uid = ?`, uidA, uidB).Scan(&status); err != nil {
		t.Fatalf("tombstone 丢了: %v", err)
	}
	if status != 2 {
		t.Fatalf("tombstone status 应为 2，实际 %d", status)
	}

	// 删了还能重新申请（tombstone 不阻止新申请）
	if _, err := store.SendFriendRequest(ctx, uidA, uidB, "再加一次"); err != nil {
		t.Fatalf("删除后应能重新申请，实际: %v", err)
	}
}

func TestBlockEndsFriendshipAndFilterMessages(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()

	_, _, uidA, _ := store.CreateAccessKey(ctx, "blocker")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "blocked")

	req, _ := store.SendFriendRequest(ctx, uidA, uidB, "")
	store.AcceptFriendRequest(ctx, req.ID, uidB)

	// A 拉黑 B
	if err := store.Block(ctx, uidA, uidB); err != nil {
		t.Fatal(err)
	}

	if ok, _ := store.IsBlocked(ctx, uidA, uidB); !ok {
		t.Fatal("A 应已拉黑 B")
	}
	// 拉黑即断关系
	if ok, _ := store.AreFriends(ctx, uidA, uidB); ok {
		t.Fatal("拉黑后不应还是好友")
	}
	// B 不能再申请 B→A
	if _, err := store.SendFriendRequest(ctx, uidB, uidA, ""); err != ErrBlocked {
		t.Fatalf("被拉黑方申请应被拒，实际: %v", err)
	}

	// 解除拉黑后不自动恢复好友
	if err := store.Unblock(ctx, uidA, uidB); err != nil {
		t.Fatal(err)
	}
	if ok, _ := store.AreFriends(ctx, uidA, uidB); ok {
		t.Fatal("解除拉黑不该恢复好友关系")
	}
}

// ─── 未读数 / 会话状态 ──────────────────────────────────

func TestUnreadCount(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()

	_, _, uidA, _ := store.CreateAccessKey(ctx, "sender")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "receiver")
	cid := C2CID(uidA, uidB)

	// A 发 3 条，B 的未读应该是 3
	for i := 0; i < 3; i++ {
		if _, _, err := store.SendMessage(ctx, cid, uidA, "dev-a", "cm-"+string(rune('a'+i)), 1, "hi"); err != nil {
			t.Fatal(err)
		}
	}

	st, err := store.GetConversationState(ctx, uidB, cid)
	if err != nil {
		t.Fatal(err)
	}
	if st.Unread != 3 {
		t.Fatalf("B 的未读应为 3，实际 %d", st.Unread)
	}

	// 发送者自己不该有未读
	stA, _ := store.GetConversationState(ctx, uidA, cid)
	if stA.Unread != 0 {
		t.Fatalf("发送者不该有未读，实际 %d", stA.Unread)
	}

	// B 读到 seq=2
	if err := store.MarkRead(ctx, uidB, cid, 2); err != nil {
		t.Fatal(err)
	}
	st, _ = store.GetConversationState(ctx, uidB, cid)
	if st.Unread != 1 {
		t.Fatalf("读到 2 后未读应为 1，实际 %d", st.Unread)
	}

	// 读到 3
	store.MarkRead(ctx, uidB, cid, 3)
	st, _ = store.GetConversationState(ctx, uidB, cid)
	if st.Unread != 0 {
		t.Fatalf("全读后未读应为 0，实际 %d", st.Unread)
	}

	// 已读不回退：上报更小的 seq 不该把未读加回去
	store.MarkRead(ctx, uidB, cid, 1)
	st, _ = store.GetConversationState(ctx, uidB, cid)
	if st.Unread != 0 || st.LastReadSeq != 3 {
		t.Fatalf("已读不该回退，实际 unread=%d last_read=%d", st.Unread, st.LastReadSeq)
	}

	total, _ := store.TotalUnread(ctx, uidB)
	if total != 0 {
		t.Fatalf("总未读应为 0，实际 %d", total)
	}
}

func TestConversationPinAndMute(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()

	_, _, uidA, _ := store.CreateAccessKey(ctx, "a1")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "b1")
	cid := C2CID(uidA, uidB)
	store.SendMessage(ctx, cid, uidA, "d", "m1", 1, "hello")

	pin, mute := true, true
	if err := store.SetConversationFlags(ctx, uidB, cid, &pin, &mute, nil); err != nil {
		t.Fatal(err)
	}

	list, _ := store.ListConversations(ctx, uidB)
	if len(list) != 1 {
		t.Fatalf("应有 1 个会话，实际 %d", len(list))
	}
	if !list[0].IsPinned || !list[0].IsMuted {
		t.Fatalf("置顶/免打扰没生效: pin=%v mute=%v", list[0].IsPinned, list[0].IsMuted)
	}
	if list[0].Unread != 1 {
		t.Fatalf("未读应为 1，实际 %d", list[0].Unread)
	}

	// 置顶应该排在最前
	_, _, uidC, _ := store.CreateAccessKey(ctx, "c1")
	cid2 := C2CID(uidB, uidC)
	store.SendMessage(ctx, cid2, uidC, "d", "m2", 1, "newer")
	list, _ = store.ListConversations(ctx, uidB)
	if len(list) != 2 {
		t.Fatalf("应有 2 个会话，实际 %d", len(list))
	}
	if list[0].ID != cid {
		t.Fatalf("置顶会话应排第一，实际第一是 %s", list[0].ID)
	}
}

// 拉黑后，被拉黑方发消息必须失败
func TestBlockedUserCannotSend(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()

	_, _, uidA, _ := store.CreateAccessKey(ctx, "owner")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "spammer")
	cid := C2CID(uidA, uidB)

	// 拉黑前能发
	if _, _, err := store.SendMessage(ctx, cid, uidB, "d", "cm-1", 1, "hi"); err != nil {
		t.Fatalf("拉黑前应能发消息: %v", err)
	}

	// A 拉黑 B
	if err := store.Block(ctx, uidA, uidB); err != nil {
		t.Fatal(err)
	}

	// B 再发 → 必须被拒
	if _, _, err := store.SendMessage(ctx, cid, uidB, "d", "cm-2", 1, "still here"); err != ErrBlocked {
		t.Fatalf("被拉黑方发消息应被拒(ErrBlocked)，实际: %v", err)
	}

	// A 发给 B 不受影响（单向）
	if _, _, err := store.SendMessage(ctx, cid, uidA, "d", "cm-3", 1, "你被拒收了"); err != nil {
		t.Fatalf("拉黑方自己发消息不该被拦: %v", err)
	}
}

// ─── 离线事件 ────────────────────────────────────────────

func TestOfflineEventsForFriendFlow(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()

	_, _, uidA, _ := store.CreateAccessKey(ctx, "eve")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "mal")

	// A 申请 B → B 应收到一条 EvFriendRequest
	req, err := store.SendFriendRequest(ctx, uidA, uidB, "hi")
	if err != nil {
		t.Fatal(err)
	}
	evsB, cursor, err := store.PullEvents(ctx, uidB, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(evsB) != 1 || evsB[0].Kind != EvFriendRequest {
		t.Fatalf("B 应有 1 条好友申请事件，实际: %+v", evsB)
	}

	// 拉过之后游标前进，再拉为空
	again, _, _ := store.PullEvents(ctx, uidB, cursor, 100)
	if len(again) != 0 {
		t.Fatalf("游标之后不应再有事件，实际 %d 条", len(again))
	}

	// B 同意 → A 应收到 EvFriendAccept
	store.AcceptFriendRequest(ctx, req.ID, uidB)
	evsA, _, _ := store.PullEvents(ctx, uidA, 0, 100)
	if len(evsA) != 1 || evsA[0].Kind != EvFriendAccept {
		t.Fatalf("A 应有 1 条被同意事件，实际: %+v", evsA)
	}

	// A 删 B → B 应收到 EvFriendDelete
	store.DeleteFriend(ctx, uidA, uidB)
	evsB2, _, _ := store.PullEvents(ctx, uidB, cursor, 100)
	if len(evsB2) != 1 || evsB2[0].Kind != EvFriendDelete {
		t.Fatalf("B 应有 1 条被删事件，实际: %+v", evsB2)
	}
}

func TestPruneEvents(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()

	_, _, uid, _ := store.CreateAccessKey(ctx, "p")
	store.emitEvent(ctx, uid, EvConvChange, map[string]any{"cid": "c2c_1_2"})

	// 用未来时间当阈值，全部清掉
	n, err := store.PruneEvents(ctx, nowMs()+1000)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("应清理 1 条，实际 %d", n)
	}
	left, _, _ := store.PullEvents(ctx, uid, 0, 100)
	if len(left) != 0 {
		t.Fatalf("清理后不该还有事件，实际 %d", len(left))
	}
}

func TestFriendRequestOnlyRecipientCanAccept(t *testing.T) {
	store, err := OpenStore(t.TempDir()+"/loom.db", 3)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	_, _, a, err := store.CreateAccessKey(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	_, _, b, err := store.CreateAccessKey(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	request, err := store.SendFriendRequest(ctx, a, b, "")
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := store.AcceptFriendRequest(ctx, request.ID, a); changed || err != ErrForbidden {
		t.Fatalf("sender acceptance = %v, %v", changed, err)
	}
	if changed, err := store.AcceptFriendRequest(ctx, request.ID, b); !changed || err != nil {
		t.Fatalf("recipient acceptance = %v, %v", changed, err)
	}
}
