package main

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// 「资料可以公开，也可以不公开」。
//
// 这条规则有两个方向要同时成立：
//   - 关掉之后，别人拿不到头像/昵称/签名（只留别名，否则连"这个人是谁"都说不清）
//   - 但**本人永远看得见自己**，不因为开关关了就看不见自己的资料页
//
// 还有个容易写错的地方：动态条数要按"这个查看者能看到几条"来数，
// 不然会出现「资料页写着 20 条，点进去只有 3 条」。
func TestProfileVisibility(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "alice", "bob", "carol")
	alice, bob, carol := u[0], u[1], u[2]

	// alice 与 bob 是好友；carol 什么都不是
	req, _ := store.SendFriendRequest(ctx, alice, bob, "")
	if _, err := store.AcceptFriendRequest(ctx, req.ID, bob); err != nil {
		t.Fatal(err)
	}

	// 给 alice 填一份资料
	name, bio := "爱丽丝", "睡不着的兔子"
	if err := store.UpdateProfile(ctx, alice, &name, nil, &bio, nil); err != nil {
		t.Fatal(err)
	}

	// 直接签 token，省掉再走一遍登录
	auth := func(tok, dev string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + tok, "X-Device-Id": dev}
	}
	signIn := func(uid int64, alias string) (string, string) {
		dev := "d_TEST" + alias
		if _, err := store.db.ExecContext(ctx,
			`INSERT OR IGNORE INTO devices(uid, device_id, device_fp, device_name, platform, created_at, last_seen)
			 VALUES(?,?,?,?,?,?,?)`, uid, dev, "fp-"+alias, "t", "test", 0, 0); err != nil {
			t.Fatal(err)
		}
		// 真实登录会顺带激活账号（status 0 → 1）。这里省掉了登录流程，
		// 但要保持"已登录账号"的状态，否则过不了 sessionAlive 的吊销检查。
		if _, err := store.db.ExecContext(ctx,
			`UPDATE users SET status = 1 WHERE uid = ?`, uid); err != nil {
			t.Fatal(err)
		}
		return IssueToken(uid, dev, 0, time.Hour*24), dev
	}

	getProfile := func(tok, dev string, uid int64) map[string]any {
		return doJSON(t, "GET", fmt.Sprintf("%s/api/users/%d", ts.URL, uid), "", auth(tok, dev))
	}

	// ① 公开（默认）: bob 是好友，能看到全部资料
	bobTok, bobDev := signIn(bob, "bob")
	p := getProfile(bobTok, bobDev, alice)
	if p["display_name"] != "爱丽丝" || p["bio"] != "睡不着的兔子" {
		t.Fatalf("好友应当看到公开资料，got %v", p)
	}
	if p["friend"] != true {
		t.Fatalf("bob 与 alice 是好友，friend 应为 true: %v", p)
	}

	// ② 非好友也能看到公开资料（公开就是公开）
	carolTok, carolDev := signIn(carol, "carol")
	p = getProfile(carolTok, carolDev, alice)
	if p["display_name"] != "爱丽丝" {
		t.Fatalf("公开资料对非好友也应可见，got %v", p)
	}
	if p["friend"] != false {
		t.Fatalf("carol 不是好友，friend 应为 false: %v", p)
	}

	// ③ alice 关掉公开
	off := false
	if err := store.UpdateProfile(ctx, alice, nil, nil, nil, &off); err != nil {
		t.Fatal(err)
	}
	p = getProfile(bobTok, bobDev, alice)
	if p["display_name"] != "" || p["bio"] != "" || p["avatar"] != "" {
		t.Fatalf("关掉公开后不该再外露资料，got %v", p)
	}
	if p["alias"] != "alice" && p["alias"] == "" {
		t.Fatalf("关掉公开也必须留下别名，got %v", p)
	}
	if p["public"] != false {
		t.Fatalf("public 应反映对方的选择: %v", p)
	}

	// ④ 本人不受开关影响
	aliceTok, aliceDev := signIn(alice, "alice")
	p = getProfile(aliceTok, aliceDev, alice)
	if p["display_name"] != "爱丽丝" || p["is_self"] != true {
		t.Fatalf("本人应始终看到自己的资料，got %v", p)
	}

	// ⑤ 按别名查同一个结果（两条路由共用渲染逻辑）。
	// 注意别名是服务端随机生成的短码，不是显示名 —— 显示名不参与寻址。
	aliceU, _ := store.GetUser(ctx, alice)
	q := doJSON(t, "GET", ts.URL+"/api/users/by-alias/"+aliceU.Alias, "", auth(aliceTok, aliceDev))
	if q["uid"] != float64(alice) {
		t.Fatalf("按别名 %s 查应命中 uid %d: %v", aliceU.Alias, alice, q)
	}

	// ⑥ 动态条数按查看者可见范围算
	pub, _ := store.CreatePost(ctx, alice, "公开动态", nil, PostPublic)
	fri, _ := store.CreatePost(ctx, alice, "好友可见", nil, PostFriends)
	_, _ = store.CreatePost(ctx, alice, "私密", nil, PostPrivate)

	// bob 是好友：公开 + 好友可见 = 2
	if n := getProfile(bobTok, bobDev, alice)["post_count"]; n != float64(2) {
		t.Fatalf("好友应看到 2 条，got %v", n)
	}
	// carol 不是好友：只有公开的 1 条
	if n := getProfile(carolTok, carolDev, alice)["post_count"]; n != float64(1) {
		t.Fatalf("非好友应看到 1 条，got %v", n)
	}
	// 自己：3 条（含私密）
	if n := getProfile(aliceTok, aliceDev, alice)["post_count"]; n != float64(3) {
		t.Fatalf("本人应看到 3 条，got %v", n)
	}

	// ⑦ 资料页里点进空间：只要他的、且我能看的
	list, err := store.Feed(ctx, bob, 0, 50, "all", alice)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[int64]bool{}
	for _, x := range list {
		ids[x.ID] = true
	}
	if !ids[pub.ID] || !ids[fri.ID] || len(list) != 2 {
		t.Fatalf("按作者过滤应得到 2 条（公开+好友可见），got %d", len(list))
	}
}

// 群成员列表要带头像，且尊重对方的公开开关。
func TestGroupMemberAvatarRespectsPrivacy(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "owner", "member")
	owner, member := u[0], u[1]

	g, err := store.CreateGroup(ctx, owner, "群", []int64{member})
	if err != nil {
		t.Fatal(err)
	}
	av := "f_deadbeef"
	if err := store.UpdateProfile(ctx, member, nil, &av, nil, nil); err != nil {
		t.Fatal(err)
	}

	members, err := store.ListMembers(context.Background(), g.ID)
	if err != nil {
		t.Fatal(err)
	}
	var seen string
	for _, m := range members {
		if m.UID == member {
			seen = m.Avatar
		}
	}
	if seen != av {
		t.Fatalf("公开时成员头像应为 %q，got %q", av, seen)
	}

	off := false
	if err := store.UpdateProfile(ctx, member, nil, nil, nil, &off); err != nil {
		t.Fatal(err)
	}
	members, _ = store.ListMembers(context.Background(), g.ID)
	seen = ""
	for _, m := range members {
		if m.UID == member {
			seen = m.Avatar
		}
	}
	if seen != "" {
		t.Fatalf("关掉公开后成员头像应为空，got %q", seen)
	}
}
