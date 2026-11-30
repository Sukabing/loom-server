package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestNormalizeCustomID(t *testing.T) {
	ok := map[string]string{
		"Alice":                  "alice",
		"  @alice_01 ":          "alice_01",
		"a-b":                   "a-b",
		"abc":                   "abc",
		strings.Repeat("a", 24): strings.Repeat("a", 24),
	}
	for in, want := range ok {
		got, err := NormalizeCustomID(in)
		if err != nil || got != want {
			t.Fatalf("NormalizeCustomID(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{"ab", strings.Repeat("a", 25), "a b", "a@b", "中文", "a/b"}
	for _, in := range bad {
		if _, err := NormalizeCustomID(in); !errors.Is(err, ErrIDInvalid) {
			t.Fatalf("%q 应该被判格式非法，实际 %v", in, err)
		}
	}
	for _, in := range []string{"admin", "ADMIN", "support", "system"} {
		if _, err := NormalizeCustomID(in); !errors.Is(err, ErrIDReserved) {
			t.Fatalf("%q 应该被判保留词，实际 %v", in, err)
		}
	}
}

func TestCustomIDClaimAndResolve(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "a", "b")

	// 首次领取没有冷却；大写输入保存为小写。
	if _, err := store.SetCustomID(ctx, u[0], "Alice"); err != nil {
		t.Fatalf("领取失败: %v", err)
	}
	// 大小写不能绕过唯一性。
	if _, err := store.SetCustomID(ctx, u[1], "ALICE"); !errors.Is(err, ErrIDTaken) {
		t.Fatalf("大小写不同也算同一 ID，实际 %v", err)
	}
	// 解析：custom_id 与旧 alias 都落到同一个 uid。
	byID, err := store.ResolveIdentifier(ctx, "alice")
	if err != nil || byID.UID != u[0] {
		t.Fatalf("按 custom_id 解析失败: %+v %v", byID, err)
	}
	byAlias, err := store.ResolveIdentifier(ctx, byID.Alias)
	if err != nil || byAlias.UID != u[0] {
		t.Fatalf("旧 alias 仍应能解析: %+v %v", byAlias, err)
	}
}

func TestCustomIDChangeCooldownAndHistory(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "a", "b")

	if _, err := store.SetCustomID(ctx, u[0], "first-id"); err != nil {
		t.Fatal(err)
	}
	// 冷却期内不许改。
	if _, err := store.SetCustomID(ctx, u[0], "second-id"); !errors.Is(err, ErrIDCooldown) {
		t.Fatalf("30 天内应拒绝改名，实际 %v", err)
	}
	// 把 changed_at 拨到 31 天前，模拟冷却结束。
	old := nowMs() - customIDCooldown.Milliseconds() - 1000
	if _, err := store.db.ExecContext(ctx,
		`UPDATE users SET custom_id_changed_at = ? WHERE uid = ?`, old, u[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetCustomID(ctx, u[0], "second-id"); err != nil {
		t.Fatalf("冷却结束应允许改名: %v", err)
	}

	// 旧 ID 在 90 天内仍解析到原 uid，且不能被别人注册。
	oldUser, err := store.ResolveIdentifier(ctx, "first-id")
	if err != nil || oldUser.UID != u[0] {
		t.Fatalf("旧 ID 应继续解析到原 uid: %+v %v", oldUser, err)
	}
	if _, err := store.SetCustomID(ctx, u[1], "first-id"); !errors.Is(err, ErrIDTaken) {
		t.Fatalf("保留期内旧 ID 不能被抢，实际 %v", err)
	}
	// 新 ID 生效。
	newUser, err := store.ResolveIdentifier(ctx, "SECOND-ID")
	if err != nil || newUser.UID != u[0] || newUser.CustomID != "second-id" {
		t.Fatalf("新 ID 解析失败: %+v %v", newUser, err)
	}

	// 把保留期提前结束，别人就能注册了。
	if _, err := store.db.ExecContext(ctx,
		`UPDATE user_id_history SET expires_at = ? WHERE custom_id = 'first-id'`, nowMs()-1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetCustomID(ctx, u[1], "first-id"); err != nil {
		t.Fatalf("保留期结束后应可注册: %v", err)
	}
}

func TestCustomIDCannotStealAlias(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "a", "b")
	b, _ := store.GetUser(ctx, u[1])
	if _, err := store.SetCustomID(ctx, u[0], b.Alias); !errors.Is(err, ErrIDTaken) {
		t.Fatalf("不能把别人的旧 alias 抢成新 ID，实际 %v", err)
	}
}

func TestDisplayNameIndependentFromCustomID(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "a")
	if _, err := store.SetCustomID(ctx, u[0], "stable-id"); err != nil {
		t.Fatal(err)
	}
	name := "新的展示名"
	if err := store.UpdateProfile(ctx, u[0], &name, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := store.ResolveIdentifier(ctx, "stable-id")
	if got.UID != u[0] || got.DisplayName != name || got.CustomID != "stable-id" {
		t.Fatalf("改展示名不应影响 ID/uid: %+v", got)
	}
}

// 消息与列表里的身份字段要同步带上 custom_id；否则客户端只能显示旧短码。
func TestCustomIDAppearsInFeeds(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "a", "b")
	if _, err := store.SetCustomID(ctx, u[0], "alice-id"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetCustomID(ctx, u[1], "bob-id"); err != nil {
		t.Fatal(err)
	}

	cid := C2CID(u[0], u[1])
	msg, _, err := store.SendMessage(ctx, cid, u[0], "dev", "id-msg-1", 1, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if msg.FromCustomID != "alice-id" {
		t.Fatalf("发送回执应带 from_custom_id，实际 %+v", msg)
	}
	page, err := store.MessagesAfter(ctx, cid, 0, 10)
	if err != nil || len(page) != 1 || page[0].FromCustomID != "alice-id" {
		t.Fatalf("历史消息应带 from_custom_id: %+v %v", page, err)
	}
	convs, err := store.ListConversations(ctx, u[1])
	if err != nil || len(convs) != 1 || convs[0].PeerCustomID != "alice-id" {
		t.Fatalf("会话列表应带 peer_custom_id: %+v %v", convs, err)
	}
	req, err := store.SendFriendRequest(ctx, u[0], u[1], "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AcceptFriendRequest(ctx, req.ID, u[1]); err != nil {
		t.Fatal(err)
	}
	friends, err := store.ListFriends(ctx, u[1])
	if err != nil || len(friends) != 1 || friends[0].CustomID != "alice-id" {
		t.Fatalf("好友列表应带 custom_id: %+v %v", friends, err)
	}
}

func TestFriendRequestCarriesCustomID(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "a", "b")
	if _, err := store.SetCustomID(ctx, u[0], "requester"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SendFriendRequest(ctx, u[0], u[1], "hi"); err != nil {
		t.Fatal(err)
	}
	list, err := store.ListFriendRequests(ctx, u[1])
	if err != nil || len(list) != 1 || list[0].FromCustomID != "requester" {
		t.Fatalf("好友申请应带 from_custom_id: %+v %v", list, err)
	}
}

func TestConcurrentCustomIDClaim(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "a", "b")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, uid := range u {
		wg.Add(1)
		go func(i int, uid int64) {
			defer wg.Done()
			_, errs[i] = store.SetCustomID(ctx, uid, "same-id")
		}(i, uid)
	}
	wg.Wait()

	success := 0
	taken := 0
	for _, err := range errs {
		switch {
		case err == nil:
			success++
		case errors.Is(err, ErrIDTaken):
			taken++
		default:
			t.Fatalf("并发抢注出现意外错误: %v", err)
		}
	}
	if success != 1 || taken != 1 {
		t.Fatalf("并发抢注应只成功一个，实际 success=%d taken=%d", success, taken)
	}
}

func TestCustomIDHTTPFlow(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "a", "b")

	tokA, devA := mustLogin(t, ts.URL, testKeyOf(t, store, u[0]), "", "fp-a")
	tokB, devB := mustLogin(t, ts.URL, testKeyOf(t, store, u[1]), "", "fp-b")
	authA := map[string]string{"Authorization": "Bearer " + tokA, "X-Device-Id": devA}
	authB := map[string]string{"Authorization": "Bearer " + tokB, "X-Device-Id": devB}

	// 登录响应里带 custom_id（空 = 尚未领取）。
	r := login(t, ts.URL, testKeyOf(t, store, u[0]), devA, "fp-a")
	if _, ok := r["custom_id"]; !ok {
		t.Fatalf("登录响应应包含 custom_id: %v", r)
	}

	// 可用性检查 + 领取。
	if got := doJSON(t, "GET", ts.URL+"/api/ids/check?value=Alice", "", authA); got["available"] != true ||
		got["custom_id"] != "alice" {
		t.Fatalf("可用 ID 检查失败: %v", got)
	}
	patched := doJSON(t, "PATCH", ts.URL+"/api/me", `{"custom_id":"Alice"}`, authA)
	if patched["custom_id"] != "alice" {
		t.Fatalf("领取 ID 失败: %v", patched)
	}

	// 冲突：409 + 代码 1011。
	conflict := doJSON(t, "PATCH", ts.URL+"/api/me", `{"custom_id":"ALICE"}`, authB)
	if conflict["code"] != float64(1011) {
		t.Fatalf("冲突应返回 1011: %v", conflict)
	}
	// 冷却：A 刚改过，再改应 409/1012。
	cool := doJSON(t, "PATCH", ts.URL+"/api/me", `{"custom_id":"another"}`, authA)
	if cool["code"] != float64(1012) {
		t.Fatalf("冷却应返回 1012: %v", cool)
	}
	// 非法与保留词。
	if bad := doJSON(t, "PATCH", ts.URL+"/api/me", `{"custom_id":"a b"}`, authB); bad["code"] != float64(1009) {
		t.Fatalf("非法 ID 应返回 1009: %v", bad)
	}
	if reserved := doJSON(t, "PATCH", ts.URL+"/api/me", `{"custom_id":"admin"}`, authB); reserved["code"] != float64(1010) {
		t.Fatalf("保留词应返回 1010: %v", reserved)
	}

	// 按新 ID 找人 / 查资料 / 旧 alias 兼容。
	peer := doJSON(t, "POST", ts.URL+"/api/peers/resolve", `{"alias":"alice"}`, authB)
	if peer["uid"] != float64(u[0]) || peer["custom_id"] != "alice" {
		t.Fatalf("按 custom ID 找人失败: %v", peer)
	}
	profile := doJSON(t, "GET", ts.URL+"/api/users/by-id/alice", "", authB)
	if profile["uid"] != float64(u[0]) || profile["custom_id"] != "alice" {
		t.Fatalf("by-id 资料失败: %v", profile)
	}
	a, _ := store.GetUser(ctx, u[0])
	old := doJSON(t, "GET", ts.URL+"/api/users/by-alias/"+a.Alias, "", authB)
	if old["uid"] != float64(u[0]) {
		t.Fatalf("旧 alias 路由应继续可用: %v", old)
	}

	// custom ID 不能当登录凭证。
	badLogin := login(t, ts.URL, "alice", "", "fp-x")
	if badLogin["token"] != nil {
		t.Fatalf("custom ID 绝不能被当作密钥登录: %v", badLogin)
	}

	// 展示名可重复：B 也能用同一个展示名。
	if got := doJSON(t, "PATCH", ts.URL+"/api/me", `{"display_name":"同名"}`, authB); got["display_name"] != "同名" {
		t.Fatalf("展示名应可重复设置: %v", got)
	}
}

// testKeyOf 为了走真实登录流程，需要明文密钥。CreateAccessKey 已经不再返回明文，
// 这里从管理器里重新点一把并绑定到指定 uid 不现实 —— 改用 Store 内部的测试后门：
// 直接把 key_hash 换成一个已知明文。
func testKeyOf(t *testing.T, store *Store, uid int64) string {
	t.Helper()
	key := "TEST-KEY-" + fmt.Sprint(uid)
	if _, err := store.db.Exec(`UPDATE users SET key_hash = ? WHERE uid = ?`, hashKey(key), uid); err != nil {
		t.Fatal(err)
	}
	return key
}
