package main

import "testing"

func TestPostVisibility(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "alice", "bob", "carol")
	alice, bob, carol := u[0], u[1], u[2]

	// alice 和 bob 是好友，carol 不是
	req, _ := store.SendFriendRequest(ctx, alice, bob, "")
	store.AcceptFriendRequest(ctx, req.ID, bob)

	// 三种可见性
	pub, _ := store.CreatePost(ctx, alice, "公开的", nil, PostPublic)
	fri, _ := store.CreatePost(ctx, alice, "好友可见", nil, PostFriends)
	pri, _ := store.CreatePost(ctx, alice, "私密", nil, PostPrivate)

	seen := func(viewer int64) map[int64]bool {
		list, err := store.Feed(ctx, viewer, 0, 50, "all", 0)
		if err != nil {
			t.Fatal(err)
		}
		m := map[int64]bool{}
		for _, p := range list {
			m[p.ID] = true
		}
		return m
	}

	// 作者自己：三条都能看到
	m := seen(alice)
	for _, id := range []int64{pub.ID, fri.ID, pri.ID} {
		if !m[id] {
			t.Fatalf("作者应能看到自己的动态 %d", id)
		}
	}

	// 好友 bob：公开 + 好友可见，看不到私密
	m = seen(bob)
	if !m[pub.ID] || !m[fri.ID] {
		t.Fatal("好友应能看到公开和好友可见的动态")
	}
	if m[pri.ID] {
		t.Fatal("好友不该看到私密动态")
	}

	// 非好友 carol：只有公开
	m = seen(carol)
	if !m[pub.ID] {
		t.Fatal("陌生人应能看到公开动态")
	}
	if m[fri.ID] {
		t.Fatal("陌生人看不到好友可见的动态")
	}
}

func TestPostLikeToggle(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "p1", "p2")

	p, _ := store.CreatePost(ctx, u[0], "点赞测试", nil, PostPublic)

	liked, count, err := store.ToggleLike(ctx, u[1], p.ID)
	if err != nil || !liked || count != 1 {
		t.Fatalf("首次点赞应 liked=true count=1，实际 %v %d %v", liked, count, err)
	}

	// 再点一次取消
	liked, count, _ = store.ToggleLike(ctx, u[1], p.ID)
	if liked || count != 0 {
		t.Fatalf("取消点赞应 liked=false count=0，实际 %v %d", liked, count)
	}

	// 两个人各点一次
	store.ToggleLike(ctx, u[0], p.ID)
	_, count, _ = store.ToggleLike(ctx, u[1], p.ID)
	if count != 2 {
		t.Fatalf("两人点赞应为 2，实际 %d", count)
	}

	// Feed 里能反映出 liked 状态
	list, _ := store.Feed(ctx, u[1], 0, 10, "all", 0)
	for _, x := range list {
		if x.ID == p.ID && !x.Liked {
			t.Fatal("流里应该显示我点过赞")
		}
	}
}

func TestPostComment(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "c1", "c2", "c3")

	p, _ := store.CreatePost(ctx, u[0], "评论测试", nil, PostPublic)

	c1, err := store.AddComment(ctx, u[1], p.ID, "第一条")
	if err != nil {
		t.Fatal(err)
	}
	if !c1.Mine {
		t.Fatal("自己发的评论 Mine 应为 true")
	}
	_, _ = store.AddComment(ctx, u[2], p.ID, "第二条")

	list, _ := store.CommentsOf(ctx, p.ID, u[1], 0)
	if len(list) != 2 {
		t.Fatalf("应有 2 条评论，实际 %d", len(list))
	}
	// 按时间正序
	if list[0].Content != "第一条" {
		t.Fatalf("评论应正序，第一条是 %q", list[0].Content)
	}

	// 计数同步
	list2, _ := store.Feed(ctx, u[0], 0, 10, "all", 0)
	for _, x := range list2 {
		if x.ID == p.ID && x.CommentCount != 2 {
			t.Fatalf("评论数应为 2，实际 %d", x.CommentCount)
		}
	}

	// 别人的评论我删不了
	if err := store.DeleteComment(ctx, u[1], list[1].ID); err != ErrPostNoPerm {
		t.Fatalf("不该能删别人的评论，实际: %v", err)
	}
	// 动态作者能删
	if err := store.DeleteComment(ctx, u[0], list[1].ID); err != nil {
		t.Fatalf("动态作者应能删评论: %v", err)
	}
	// 自己也能删自己的
	if err := store.DeleteComment(ctx, u[1], list[0].ID); err != nil {
		t.Fatalf("应能删自己的评论: %v", err)
	}
}

func TestPostDeletePermission(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "owner", "other")

	p, _ := store.CreatePost(ctx, u[0], "只能自己删", nil, PostPublic)

	if err := store.DeletePost(ctx, u[1], p.ID); err != ErrPostNoPerm {
		t.Fatalf("别人删动态应被拒，实际: %v", err)
	}
	if err := store.DeletePost(ctx, u[0], p.ID); err != nil {
		t.Fatalf("自己应能删: %v", err)
	}
	// 删了之后流里没有了
	list, _ := store.Feed(ctx, u[0], 0, 10, "all", 0)
	for _, x := range list {
		if x.ID == p.ID {
			t.Fatal("删除后不该还在流里")
		}
	}
}

func TestPostValidation(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "v1")

	// 空内容 + 无图
	if _, err := store.CreatePost(ctx, u[0], "   ", nil, PostPublic); err == nil {
		t.Fatal("空动态应被拒")
	}
	// 只有图没文字，可以
	if _, err := store.CreatePost(ctx, u[0], "", []string{"f_AAA"}, PostPublic); err != nil {
		t.Fatalf("只有图应允许: %v", err)
	}
	// 超过 9 张
	imgs := make([]string, 10)
	for i := range imgs {
		imgs[i] = "f_X"
	}
	if _, err := store.CreatePost(ctx, u[0], "太多图", imgs, PostPublic); err == nil {
		t.Fatal("超过 9 张应被拒")
	}
}

func TestFeedPagination(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "page")

	var ids []int64
	for i := 0; i < 25; i++ {
		p, _ := store.CreatePost(ctx, u[0], "动态", nil, PostPublic)
		ids = append(ids, p.ID)
	}

	page1, _ := store.Feed(ctx, u[0], 0, 10, "all", 0)
	if len(page1) != 10 {
		t.Fatalf("第一页应有 10 条，实际 %d", len(page1))
	}
	// 倒序：最新的在前
	if page1[0].ID != ids[len(ids)-1] {
		t.Fatalf("应按 id 倒序，首条应为 %d，实际 %d", ids[len(ids)-1], page1[0].ID)
	}

	page2, _ := store.Feed(ctx, u[0], page1[len(page1)-1].ID, 10, "all", 0)
	if len(page2) != 10 {
		t.Fatalf("第二页应有 10 条，实际 %d", len(page2))
	}
	if page2[0].ID >= page1[len(page1)-1].ID {
		t.Fatal("第二页应该比第一页更早")
	}

	// scope=mine 只看到自己的
	other := mkUsers(t, store, "someone")
	store.CreatePost(ctx, other[0], "别人的", nil, PostPublic)
	mine, _ := store.Feed(ctx, u[0], 0, 50, "mine", 0)
	for _, p := range mine {
		if p.AuthorUID != u[0] {
			t.Fatal("scope=mine 不该出现别人的动态")
		}
	}
}

func TestSpaceRepliesAndIdempotentLike(t *testing.T) {
	s, err := OpenStore(t.TempDir()+"/loom.db", 3)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	_, _, author, err := s.CreateAccessKey(ctx, "author")
	if err != nil {
		t.Fatal(err)
	}
	_, _, visitor, err := s.CreateAccessKey(ctx, "visitor")
	if err != nil {
		t.Fatal(err)
	}
	post, err := s.CreatePost(ctx, author, "public", nil, PostPublic)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := s.AddComment(ctx, author, post.ID, "parent")
	if err != nil {
		t.Fatal(err)
	}
	reply, err := s.addCommentReply(ctx, visitor, post.ID, "reply", &parent.ID)
	if err != nil || reply.ReplyTo == nil || *reply.ReplyTo != parent.ID || reply.ReplyName != "author" {
		t.Fatalf("reply = %+v, err = %v", reply, err)
	}
	rows, err := s.CommentsOf(ctx, post.ID, visitor, 0)
	if err != nil || len(rows) != 2 || rows[1].ReplyName != "author" {
		t.Fatalf("comments = %+v, err = %v", rows, err)
	}
	other, err := s.CreatePost(ctx, author, "another", nil, PostPublic)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.addCommentReply(ctx, visitor, other.ID, "outside the thread", &parent.ID); err == nil {
		t.Fatal("accepted a parent from another post")
	}
	hidden, err := s.CreatePost(ctx, author, "private", nil, PostPrivate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddComment(ctx, visitor, hidden.ID, "invisible"); err == nil {
		t.Fatal("accepted a comment on a private post")
	}
	for i := 0; i < 2; i++ {
		if count, err := s.likePost(ctx, visitor, post.ID); err != nil || count != 1 {
			t.Fatalf("like %d: count = %d, err = %v", i, count, err)
		}
	}
}
