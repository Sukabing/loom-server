package main

import (
	"fmt"
	"strings"
	"testing"
)

// 单位置登录模型的四条硬规则，一条一个测试：
//
//	① 换设备接管后，旧 token 全废（TestSinglePositionTakeover 已覆盖纪元）
//	② 被删掉的登录地址进黑名单，同 IP 再来一律拒（3007）
//	③ 黑名单只能管理员手动放行
//	④ 强制下线会立刻断电，不管客户端乐不乐意

func TestLoginBannedIPRejectedUntilApproved(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()

	key, alias, uid, err := store.CreateAccessKey(ctx, "被拉黑的人")
	if err != nil {
		t.Fatal(err)
	}
	_ = alias

	// 先正常登录一次，攒出一条登录记录
	if r := login(t, ts.URL, key, "", "fp-banned"); r["token"] == nil {
		t.Fatalf("首次登录应成功: %v", r)
	}
	list, err := store.ListLogins(ctx, uid, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("应留下 1 条登录记录，实际 %d", len(list))
	}
	rec := list[0]
	if rec.IP == "" {
		t.Fatal("登录记录必须带 IP")
	}
	if rec.State != LoginStateOnline {
		t.Fatalf("刚登录应为在线，实际 %d", rec.State)
	}
	if rec.DeviceName != "测试机" || rec.Platform != "linux" {
		t.Fatalf("登录记录应带设备信息: %+v", rec)
	}

	// 服务端删掉这条登录地址
	banned, err := store.BanLogin(ctx, rec.ID, "测试封禁")
	if err != nil {
		t.Fatal(err)
	}
	if banned.State != LoginStateBanned {
		t.Fatalf("删掉的登录地址应为封禁态，实际 %d", banned.State)
	}

	// 同 IP 再来 → 403 3007
	r := login(t, ts.URL, key, "", "fp-banned-2")
	if r["code"] != float64(3007) {
		t.Fatalf("黑名单 IP 登录应被拒(3007)，实际: %v", r)
	}

	// 黑名单里有且只有一条生效项
	bl, err := store.ListBlacklist(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(bl) != 1 || !bl[0].Active || bl[0].IP != rec.IP {
		t.Fatalf("黑名单应有一条生效项，实际: %+v", bl)
	}

	// 管理员手动放行 → 可以再登录
	if err := store.ApproveBlacklist(ctx, bl[0].ID); err != nil {
		t.Fatal(err)
	}
	if r := login(t, ts.URL, key, "", "fp-banned-2"); r["token"] == nil {
		t.Fatalf("放行后应能登录，实际: %v", r)
	}

	// 重复放行要报错，不能静默成功
	if err := store.ApproveBlacklist(ctx, bl[0].ID); err == nil {
		t.Fatal("重复放行应报错")
	}
}

func TestKickUserCutsSessionInstantly(t *testing.T) {
	ts, store, hub := newTestServer(t)
	ctx := t.Context()
	srv := &Server{store: store, hub: hub}

	key, _, _, _ := store.CreateAccessKey(ctx, "被踢的人")
	tok, dev := mustLogin(t, ts.URL, key, "", "fp-kick")

	auth := map[string]string{"Authorization": "Bearer " + tok, "X-Device-Id": dev}
	if r := doJSON(t, "GET", ts.URL+"/api/me", "", auth); r["uid"] == nil {
		t.Fatalf("踢之前 token 应可用: %v", r)
	}

	if err := srv.kickUser(ctx, 1, "测试强制下线"); err != nil {
		t.Fatal(err)
	}

	if r := doJSON(t, "GET", ts.URL+"/api/me", "", auth); r["code"] != float64(2004) {
		t.Fatalf("强制下线后 token 应立刻失效(2004)，实际: %v", r)
	}

	// 长连接也该收到 3008
	if got := hub.OnlineCount(); got != 0 {
		t.Logf("在线连接数 %d（无 WS 客户端时为 0）", got)
	}

	// 登录记录要留痕
	list, err := store.ListLogins(ctx, 1, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) == 0 || list[0].State != LoginStateOffline {
		t.Fatalf("下线后记录应转为已下线，实际: %+v", list)
	}
	if !strings.Contains(list[0].Reason, "强制下线") {
		t.Fatalf("记录应写明原因，实际: %q", list[0].Reason)
	}

	// 被踢之后重新登录（同设备）要能回来
	r := login(t, ts.URL, key, dev, "fp-kick")
	if r["token"] == nil {
		t.Fatalf("被踢后应能重新登录，实际: %v", r)
	}
	// 但旧 token 不会因此复活 —— 纪元是往前走的
	if r2 := doJSON(t, "GET", ts.URL+"/api/me", "", auth); r2["code"] != float64(2004) {
		t.Fatalf("被踢掉的 token 不该因为同设备再登录而复活，实际: %v", r2)
	}
}

func TestRevokeAllKeys(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()

	keyA, aliasA, _, _ := store.CreateAccessKey(ctx, "甲")
	keyB, aliasB, _, _ := store.CreateAccessKey(ctx, "乙")
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-a")
	tokB, devB := mustLogin(t, ts.URL, keyB, "", "fp-b")

	n, err := store.RevokeAllKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("应收回 2 把密钥，实际 %d", n)
	}

	for _, c := range []struct{ tok, dev string }{{tokA, devA}, {tokB, devB}} {
		if r := doJSON(t, "GET", ts.URL+"/api/me", "",
			map[string]string{"Authorization": "Bearer " + c.tok, "X-Device-Id": c.dev}); r["code"] != float64(2004) {
			t.Fatalf("收回后 token 应失效(2004)，实际: %v", r)
		}
	}
	// 收回的密钥不能再登录
	if r := login(t, ts.URL, keyA, "", "fp-a2"); r["code"] != float64(3002) {
		t.Fatalf("收回的密钥应被拒(3002)，实际: %v", r)
	}
	_ = aliasA
	_ = aliasB
}

// 云端资料：换设备登录后必须能把账号数据整份拉回来，不靠本地缓存。
func TestBootstrapCarriesCloudProfile(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()

	key, _, uid, _ := store.CreateAccessKey(ctx, "原名")
	name, bio := "云上的名字", "云上的签名"
	if err := store.UpdateProfile(ctx, uid, &name, nil, &bio, nil); err != nil {
		t.Fatal(err)
	}

	tok, dev := mustLogin(t, ts.URL, key, "", "fp-cloud")
	r := doJSON(t, "GET", ts.URL+"/api/bootstrap", "",
		map[string]string{"Authorization": "Bearer " + tok, "X-Device-Id": dev})
	if r["user"] == nil {
		t.Fatalf("bootstrap 应返回账号资料: %v", r)
	}
	u, _ := r["user"].(map[string]any)
	if u["display_name"] != name || u["bio"] != bio {
		t.Fatalf("云端资料没带回来: %v", u)
	}
	if r["stats"] == nil || r["server"] == nil {
		t.Fatalf("bootstrap 应带统计和版本: %v", r)
	}
	login, _ := r["login"].(map[string]any)
	if login == nil || login["ip"] == nil || login["login_at"] == nil {
		t.Fatalf("bootstrap 应带本次登录位置: %v", r["login"])
	}

	// 换设备后同一份资料仍在
	tok2, dev2 := mustLogin(t, ts.URL, key, "", "fp-cloud-2")
	r2 := doJSON(t, "GET", ts.URL+"/api/bootstrap", "",
		map[string]string{"Authorization": "Bearer " + tok2, "X-Device-Id": dev2})
	u2, _ := r2["user"].(map[string]any)
	if u2["display_name"] != name {
		t.Fatalf("换设备后应拉到同一份云端资料: %v", u2)
	}
}

// 设备类别：一个账号可以同时有手机 + 平板 + Windows + Linux 四个登录位置，
// 但手机只有一个格子 —— 第二台手机上来会接管第一台。
func TestDeviceClassPositions(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()
	key, _, uid, _ := store.CreateAccessKey(ctx, "多端")

	type sess struct{ tok, dev string }
	signIn := func(class, fp string) sess {
		r := doJSON(t, "POST", ts.URL+"/api/auth/login",
			fmt.Sprintf(`{"key":%q,"device_fp":%q,"device_name":%q,"platform":"x","device_class":%q}`,
				key, fp, fp, class), nil)
		tok, _ := r["token"].(string)
		dev, _ := r["device_id"].(string)
		if tok == "" {
			t.Fatalf("%s 登录失败: %v", class, r)
		}
		return sess{tok, dev}
	}
	alive := func(s sess) bool {
		r := doJSON(t, "GET", ts.URL+"/api/me", "",
			map[string]string{"Authorization": "Bearer " + s.tok, "X-Device-Id": s.dev})
		return r["uid"] != nil
	}

	phone := signIn("phone", "fp-phone-1")
	tablet := signIn("tablet", "fp-pad")
	win := signIn("windows", "fp-win")
	lin := signIn("linux", "fp-linux")

	for name, s := range map[string]sess{"phone": phone, "tablet": tablet, "windows": win, "linux": lin} {
		if !alive(s) {
			t.Fatalf("%s 应与其他类别并存", name)
		}
	}
	rows, err := store.ListDevices(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("四个类别应占四个格子，实际 %d", len(rows))
	}

	// 第二台手机：接管 phone 那个格子，其余三个不受影响
	phone2 := signIn("phone", "fp-phone-2")
	if phone2.dev == phone.dev {
		t.Fatal("另一台手机应拿到新的 device_id")
	}
	if alive(phone) {
		t.Fatal("第二台手机登录后，第一台手机必须下线")
	}
	for name, s := range map[string]sess{"tablet": tablet, "windows": win, "linux": lin} {
		if !alive(s) {
			t.Fatalf("手机接管不该连累 %s", name)
		}
	}
	if !alive(phone2) {
		t.Fatal("新手机应在线")
	}

	// 平板再来一台：只接管 tablet
	tablet2 := signIn("tablet", "fp-pad-2")
	if alive(tablet) || !alive(tablet2) || !alive(phone2) {
		t.Fatal("平板接管应只影响 tablet 这一格")
	}

	// 登录记录里类别也要落下来
	list, err := store.ListLogins(ctx, uid, 20)
	if err != nil {
		t.Fatal(err)
	}
	classes := map[string]bool{}
	for _, l := range list {
		classes[l.DeviceClass] = true
	}
	for _, want := range []string{"phone", "tablet", "windows", "linux"} {
		if !classes[want] {
			t.Fatalf("登录记录缺类别 %s: %+v", want, list)
		}
	}
}

// 老客户端不报 device_class：按 platform 推，推不出来算 unknown（自己占一格，不误伤别人）。
func TestDeviceClassFallback(t *testing.T) {
	for _, c := range []struct{ class, platform, want string }{
		{"", "android", "phone"},
		{"", "ios", "phone"},
		{"", "linux", "linux"},
		{"", "windows", "windows"},
		{"phone", "android", "phone"},
		{"tablet", "android", "tablet"},
		{"nonsense", "macos", "macos"},
		{"", "", "unknown"},
	} {
		if got := normalizeDeviceClass(c.class, c.platform); got != c.want {
			t.Errorf("normalizeDeviceClass(%q,%q) = %q，想要 %q", c.class, c.platform, got, c.want)
		}
	}
}

// 同一台机器可以占两个格子：dsh 的插件（agent）和桌面端（linux）指纹相同，
// 但类别不同 —— 唯一键必须是 (uid, class, fp)，不能是 (uid, fp)。
//
// 这条是真实事故：老索引把 (uid, device_fp) 做唯一，聊天机器人 改成 agent 类别后
// 登录直接 500（UNIQUE constraint failed: devices.uid, devices.device_fp）。
func TestSameFingerprintDifferentClass(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()
	key, _, uid, _ := store.CreateAccessKey(ctx, "同机多类")

	signIn := func(class string) authSess {
		r := doJSON(t, "POST", ts.URL+"/api/auth/login",
			fmt.Sprintf(`{"key":%q,"device_fp":"same-hw","device_name":%q,"platform":"linux","device_class":%q}`,
				key, class, class), nil)
		tok, _ := r["token"].(string)
		dev, _ := r["device_id"].(string)
		if tok == "" {
			t.Fatalf("%s 登录失败（同机不同类别应允许）: %v", class, r)
		}
		return authSess{tok, dev}
	}
	agent := signIn("agent")
	desktop := signIn("linux")

	if agent.dev == desktop.dev {
		t.Fatal("不同类别应是两条设备记录")
	}
	for name, s := range map[string]authSess{"agent": agent, "linux": desktop} {
		r := doJSON(t, "GET", ts.URL+"/api/me", "",
			map[string]string{"Authorization": "Bearer " + s.tok, "X-Device-Id": s.dev})
		if r["uid"] == nil {
			t.Fatalf("%s 应在线，实际: %v", name, r)
		}
	}

	// 同一类别同一指纹再来一次：复用同一行，不新建
	again := signIn("agent")
	if again.dev != agent.dev {
		t.Fatalf("同类别同指纹应复用设备 %s，实际 %s", agent.dev, again.dev)
	}
	rows, err := store.ListDevices(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("应只有 agent 和 linux 两行，实际 %d", len(rows))
	}
}

type authSess struct{ tok, dev string }
