package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// ─── 分页测试辅助 ────────────────────────────────────────

// pageBody 是分页模式的回包形状。HasMore 用指针：要能区分
// "字段是 false" 和 "字段根本没出现" —— 旧 after_seq 模式必须没有这个键。
type pageBody struct {
	Messages []Message `json:"messages"`
	CID      string    `json:"cid"`
	MaxSeq   int64     `json:"max_seq"`
	HasMore  *bool     `json:"has_more"`
}

// fetchMessages 发一次带鉴权的历史请求，同时把原始键集合带回来，
// 好断言"旧模式没有 has_more 字段"这种必须在 JSON 层看的要求。
func fetchMessages(t *testing.T, base, cid, query, tok, dev string) (pageBody, map[string]json.RawMessage, int) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+"/api/conversations/"+cid+"/messages"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Device-Id", dev)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求 %s 失败: %v", query, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatalf("回包不是 JSON 对象 %s: %v", raw, err)
	}
	var page pageBody
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatalf("解析分页回包失败 %s: %v", raw, err)
		}
	}
	return page, keys, resp.StatusCode
}

// seedHistory 直接写库灌历史：走 SendMessage 一千次是每条一个事务 + 推送 + 未读，
// 分页测试只关心 (conversation_id, seq) 上的顺序，没必要背着发送链路跑。
func seedHistory(t *testing.T, store *Store, cid string, fromUID int64, n int) {
	t.Helper()
	ctx := t.Context()
	if err := store.EnsureConversation(ctx, cid); err != nil {
		t.Fatal(err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	for i := 1; i <= n; i++ {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO messages(conversation_id, seq, from_uid, client_msg_id, kind, content, created_at)
VALUES(?, ?, ?, ?, 1, ?, ?)`,
			cid, i, fromUID, fmt.Sprintf("seed-%s-%d", cid, i), fmt.Sprintf("历史 %d", i), now+int64(i)); err != nil {
			t.Fatalf("灌第 %d 条失败: %v", i, err)
		}
	}
	// 会话的 seq 游标必须跟上，否则之后的真实发送会从 1 重新分配、撞 UNIQUE
	if _, err := tx.ExecContext(ctx, `UPDATE conversations SET seq = ? WHERE id = ?`, n, cid); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func requireAscending(t *testing.T, msgs []Message, what string) {
	t.Helper()
	for i := 1; i < len(msgs); i++ {
		if msgs[i-1].Seq >= msgs[i].Seq {
			t.Fatalf("%s 不是升序: 第 %d 条 seq=%d，第 %d 条 seq=%d",
				what, i-1, msgs[i-1].Seq, i, msgs[i].Seq)
		}
	}
}

// requireContiguous 断言这一页内部 seq 连续：一页取的就是相邻的 N 条，
// 中间缺号说明有行被过滤逻辑悄悄吃掉了。
func requireContiguous(t *testing.T, msgs []Message, what string) {
	t.Helper()
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Seq != msgs[i-1].Seq+1 {
			t.Fatalf("%s 的 seq 不连续: %d 之后是 %d", what, msgs[i-1].Seq, msgs[i].Seq)
		}
	}
}

// ─── 最新一页 ────────────────────────────────────────────

func TestMessagesLatestPage(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()
	keyA, _, uidA, _ := store.CreateAccessKey(ctx, "page-a")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "page-b")
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-page-a")
	cid := C2CID(uidA, uidB)
	seedHistory(t, store, cid, uidA, 1005)

	// 灌完历史后再真实发一条：分页接口首屏必须看得见它，seq 也要接得上
	sent, dup, err := store.SendMessage(ctx, cid, uidA, "d", "after-seed", 1, "灌完历史后的一条")
	if err != nil || dup || sent.Seq != 1006 {
		t.Fatalf("seed 后真实发送应拿到 seq=1006，实际 %+v dup=%v err=%v", sent, dup, err)
	}

	cases := []struct {
		name     string
		query    string
		wantLen  int
		wantFrom int64
		wantTo   int64
		wantMore bool
	}{
		{"首屏 10 条", "?limit=10&latest=1", 10, 997, 1006, true},
		{"整页 200", "?limit=200&latest=1", 200, 807, 1006, true},
		{"201 夹到 200", "?limit=201&latest=1", 200, 807, 1006, true},
		{"最小 1 条", "?limit=1&latest=1", 1, 1006, 1006, true},
		{"不给 limit 默认 200", "?latest=1", 200, 807, 1006, true},
		{"只给 limit 也当最新页", "?limit=50", 50, 957, 1006, true},
		{"latest=true", "?limit=10&latest=true", 10, 997, 1006, true},
		{"未知参数忽略", "?limit=10&latest=1&foo=bar", 10, 997, 1006, true},
	}
	for _, c := range cases {
		page, keys, status := fetchMessages(t, ts.URL, cid, c.query, tokA, devA)
		if status != http.StatusOK {
			t.Fatalf("%s: 状态码 = %d", c.name, status)
		}
		if page.CID != cid {
			t.Fatalf("%s: cid = %q，期望 %q", c.name, page.CID, cid)
		}
		if page.MaxSeq != 1006 {
			t.Fatalf("%s: max_seq = %d，期望 1006", c.name, page.MaxSeq)
		}
		if page.HasMore == nil {
			t.Fatalf("%s: 分页模式必须有 has_more", c.name)
		}
		if _, ok := keys["messages"]; !ok {
			t.Fatalf("%s: 回包缺 messages", c.name)
		}
		if len(page.Messages) != c.wantLen {
			t.Fatalf("%s: 条数 = %d，期望 %d", c.name, len(page.Messages), c.wantLen)
		}
		if page.Messages[0].Seq != c.wantFrom || page.Messages[len(page.Messages)-1].Seq != c.wantTo {
			t.Fatalf("%s: seq 范围 = [%d,%d]，期望 [%d,%d]", c.name,
				page.Messages[0].Seq, page.Messages[len(page.Messages)-1].Seq, c.wantFrom, c.wantTo)
		}
		if *page.HasMore != c.wantMore {
			t.Fatalf("%s: has_more = %v，期望 %v", c.name, *page.HasMore, c.wantMore)
		}
		requireAscending(t, page.Messages, c.name)
		requireContiguous(t, page.Messages, c.name)
		// 内容也要按 seq 对得上：只比 seq 数字会漏掉"翻转了但内容错位"
		for _, m := range page.Messages {
			want := fmt.Sprintf("历史 %d", m.Seq)
			if m.Seq == 1006 {
				want = "灌完历史后的一条" // 这条是 seed 之后真实发的
			}
			if m.Content != want {
				t.Fatalf("%s: seq=%d 的内容 = %q，期望 %q", c.name, m.Seq, m.Content, want)
			}
		}
	}
}

func TestMessagesLatestShortAndEmptyConversation(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()
	keyA, _, uidA, _ := store.CreateAccessKey(ctx, "short-a")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "short-b")
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-short-a")

	cidShort := C2CID(uidA, uidB)
	seedHistory(t, store, cidShort, uidA, 3)
	page, _, status := fetchMessages(t, ts.URL, cidShort, "?limit=10&latest=1", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 3 {
		t.Fatalf("短会话 latest=10: status=%d 条数=%d", status, len(page.Messages))
	}
	if page.HasMore == nil || *page.HasMore {
		t.Fatalf("只有 3 条的会话 has_more 应为 false，实际 %v", page.HasMore)
	}
	if page.Messages[2].Seq != 3 {
		t.Fatalf("短会话末条 seq = %d，期望 3", page.Messages[2].Seq)
	}
	requireAscending(t, page.Messages, "短会话最新页")

	// 空会话：回包必须是 [] 而不是 null，客户端不用为空值写分支
	cidEmpty := C2CID(uidA, 999999999)
	page, _, status = fetchMessages(t, ts.URL, cidEmpty, "?limit=10&latest=1", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 0 {
		t.Fatalf("空会话 latest=10: status=%d 条数=%d", status, len(page.Messages))
	}
	if page.HasMore == nil || *page.HasMore {
		t.Fatalf("空会话 has_more 应为 false，实际 %v", page.HasMore)
	}
	if page.MaxSeq != 0 {
		t.Fatalf("空会话 max_seq = %d，期望 0", page.MaxSeq)
	}
}

// ─── 向前翻页 ────────────────────────────────────────────

func TestMessagesBeforeSeqPaging(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()
	keyA, _, uidA, _ := store.CreateAccessKey(ctx, "before-a")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "before-b")
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-before-a")
	cid := C2CID(uidA, uidB)
	// 1030 条 = 51 整页 + 最后 10 条，故意让最早一页不满
	const total = 1030
	seedHistory(t, store, cid, uidA, total)

	page, _, status := fetchMessages(t, ts.URL, cid, "?limit=20&latest=1", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 20 {
		t.Fatalf("首屏: status=%d 条数=%d", status, len(page.Messages))
	}
	if page.HasMore == nil || !*page.HasMore {
		t.Fatal("首屏之后还有历史，has_more 应为 true")
	}

	seen := make(map[int64]bool, total)
	pageFirsts := make([]int64, 0, 64) // 每页最小的 seq，必须严格递减
	pages := 0
	for {
		pages++
		if pages > 200 {
			t.Fatal("翻页没有收敛：游标可能没往前走")
		}
		requireAscending(t, page.Messages, fmt.Sprintf("第 %d 页", pages))
		requireContiguous(t, page.Messages, fmt.Sprintf("第 %d 页", pages))
		pageFirsts = append(pageFirsts, page.Messages[0].Seq)
		for _, m := range page.Messages {
			if seen[m.Seq] {
				t.Fatalf("第 %d 页重复返回 seq=%d", pages, m.Seq)
			}
			seen[m.Seq] = true
		}
		if page.HasMore == nil {
			t.Fatal("分页模式必须有 has_more")
		}
		if !*page.HasMore {
			if len(page.Messages) != 10 {
				t.Fatalf("最早一页应有 10 条，实际 %d", len(page.Messages))
			}
			break
		}
		before := page.Messages[0].Seq
		page, _, status = fetchMessages(t, ts.URL, cid,
			fmt.Sprintf("?limit=20&before_seq=%d", before), tokA, devA)
		if status != http.StatusOK {
			t.Fatalf("before_seq=%d: 状态码 = %d", before, status)
		}
		if len(page.Messages) == 0 {
			t.Fatalf("before_seq=%d 之后还有历史，却返回空页", before)
		}
	}

	// 不重不漏：1030 条每条恰好出现一次
	if len(seen) != total {
		t.Fatalf("翻完只覆盖 %d 条，期望 %d 条", len(seen), total)
	}
	for seq := int64(1); seq <= total; seq++ {
		if !seen[seq] {
			t.Fatalf("seq=%d 没被任何一页返回（翻页出现缺口）", seq)
		}
	}
	// 每页的起点必须比上一页更早，否则游标在原地打转
	for i := 1; i < len(pageFirsts); i++ {
		if pageFirsts[i] >= pageFirsts[i-1] {
			t.Fatalf("第 %d 页起点 seq=%d 没有往前走（上一页 %d）", i+1, pageFirsts[i], pageFirsts[i-1])
		}
	}
	if got := pageFirsts[len(pageFirsts)-1]; got != 1 {
		t.Fatalf("最后一页应从 seq=1 开始，实际 %d", got)
	}

	// 边界游标
	page, _, status = fetchMessages(t, ts.URL, cid, "?limit=20&before_seq=1031", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 20 ||
		page.Messages[19].Seq != total || *page.HasMore != true {
		t.Fatalf("before_seq 超过最大 seq 应等价最新一页: status=%d 条数=%d", status, len(page.Messages))
	}
	page, _, status = fetchMessages(t, ts.URL, cid, "?limit=20&before_seq=21", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 20 || page.Messages[0].Seq != 1 ||
		page.Messages[19].Seq != 20 || *page.HasMore != false {
		t.Fatalf("before_seq=21 应是第 1~20 条且 has_more=false: status=%d", status)
	}
	for _, q := range []string{"?limit=20&before_seq=0", "?limit=20&before_seq=1"} {
		page, _, status = fetchMessages(t, ts.URL, cid, q, tokA, devA)
		if status != http.StatusOK || len(page.Messages) != 0 {
			t.Fatalf("%s 应是空页，实际 status=%d 条数=%d", q, status, len(page.Messages))
		}
		if page.HasMore == nil || *page.HasMore {
			t.Fatalf("%s 的 has_more 应为 false，实际 %v", q, page.HasMore)
		}
	}
}

// ─── 参数校验 ────────────────────────────────────────────

func TestMessagesPagingParamValidation(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()
	keyA, _, uidA, _ := store.CreateAccessKey(ctx, "param-a")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "param-b")
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-param-a")
	cid := C2CID(uidA, uidB)
	seedHistory(t, store, cid, uidA, 300)

	bad := []string{
		"?limit=abc&latest=1",
		"?limit=0&latest=1",
		"?limit=-1&latest=1",
		"?limit=1.5&latest=1",
		"?limit=abc&before_seq=100",
		"?before_seq=abc&limit=10",
		"?before_seq=-1&limit=10",
		"?latest=1&before_seq=100&limit=10",
		"?latest=maybe&limit=10",
		"?after_seq=0&latest=1",
		"?after_seq=0&before_seq=100&limit=10",
	}
	for _, q := range bad {
		_, keys, status := fetchMessages(t, ts.URL, cid, q, tokA, devA)
		if status != http.StatusBadRequest {
			t.Fatalf("%s 应回 400，实际 %d（body=%v）", q, status, keys)
		}
		var code float64
		_ = json.Unmarshal(keys["code"], &code)
		if code != 1001 {
			t.Fatalf("%s 的业务码 = %v，期望 1001", q, code)
		}
		if _, ok := keys["messages"]; ok {
			t.Fatalf("%s 被拒时不该带回消息", q)
		}
	}

	// 合法边界：limit=1 与 limit=200 都按请求给
	page, _, status := fetchMessages(t, ts.URL, cid, "?limit=1&latest=1", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 1 || page.Messages[0].Seq != 300 {
		t.Fatalf("limit=1: status=%d 条数=%d", status, len(page.Messages))
	}
	page, _, status = fetchMessages(t, ts.URL, cid, "?limit=200&latest=1", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 200 || page.Messages[0].Seq != 101 {
		t.Fatalf("limit=200: status=%d 条数=%d", status, len(page.Messages))
	}
	// limit=201 夹到 200，不报错
	page, _, status = fetchMessages(t, ts.URL, cid, "?limit=201&latest=1", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 200 {
		t.Fatalf("limit=201 应夹到 200: status=%d 条数=%d", status, len(page.Messages))
	}

	// 空的 after_seq= 按旧语义当没带：不能因为新参数校验把老请求打成 400
	page, keys, status := fetchMessages(t, ts.URL, cid, "?after_seq=", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 200 || page.Messages[0].Seq != 1 {
		t.Fatalf("after_seq= 空值应沿用旧语义: status=%d 条数=%d", status, len(page.Messages))
	}
	if _, ok := keys["has_more"]; ok {
		t.Fatal("after_seq= 空值属于旧模式，不该出现 has_more")
	}
	page, _, status = fetchMessages(t, ts.URL, cid, "?after_seq=&limit=10&latest=1", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 10 || page.HasMore == nil {
		t.Fatalf("空 after_seq 不该挡住分页: status=%d 条数=%d", status, len(page.Messages))
	}
}

// ─── 旧 after_seq 回归 ───────────────────────────────────

func TestMessagesAfterSeqRegression(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()
	keyA, _, uidA, _ := store.CreateAccessKey(ctx, "regress-a")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "regress-b")
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-regress-a")
	cid := C2CID(uidA, uidB)
	seedHistory(t, store, cid, uidA, 450)

	page, keys, status := fetchMessages(t, ts.URL, cid, "?after_seq=0", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 200 {
		t.Fatalf("after_seq=0: status=%d 条数=%d", status, len(page.Messages))
	}
	if page.Messages[0].Seq != 1 || page.Messages[199].Seq != 200 {
		t.Fatalf("after_seq=0 的 seq 范围 = [%d,%d]，期望 [1,200]",
			page.Messages[0].Seq, page.Messages[199].Seq)
	}
	requireAscending(t, page.Messages, "after_seq=0")
	if _, ok := keys["has_more"]; ok {
		t.Fatal("旧 after_seq 模式不该出现 has_more：旧客户端的字段断言会受影响")
	}
	if _, ok := keys["max_seq"]; !ok {
		t.Fatal("旧模式的 max_seq 字段必须保留")
	}

	// 沿末条 seq 继续追新
	page, _, status = fetchMessages(t, ts.URL, cid, "?after_seq=200", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 200 || page.Messages[0].Seq != 201 {
		t.Fatalf("after_seq=200: status=%d 条数=%d", status, len(page.Messages))
	}
	page, _, status = fetchMessages(t, ts.URL, cid, "?after_seq=450", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 0 {
		t.Fatalf("追到顶应回空页: status=%d 条数=%d", status, len(page.Messages))
	}

	// 旧模式忽略 limit（老客户端不传，传了也不该改变 200 上限）
	page, _, status = fetchMessages(t, ts.URL, cid, "?after_seq=0&limit=10", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 200 {
		t.Fatalf("after_seq 模式应忽略 limit: status=%d 条数=%d", status, len(page.Messages))
	}
	// 非法 after_seq 沿用旧语义：解析失败当 0
	page, keys, status = fetchMessages(t, ts.URL, cid, "?after_seq=abc", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 200 || page.Messages[0].Seq != 1 {
		t.Fatalf("after_seq=abc 应沿用旧语义当 0: status=%d", status)
	}
	if _, ok := keys["has_more"]; ok {
		t.Fatal("after_seq=abc 也不该出现 has_more")
	}
	// 裸请求（无任何参数）也走旧路径：从头 200 条，不带 has_more
	page, keys, status = fetchMessages(t, ts.URL, cid, "", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 200 || page.Messages[0].Seq != 1 {
		t.Fatalf("裸请求: status=%d 条数=%d", status, len(page.Messages))
	}
	if _, ok := keys["has_more"]; ok {
		t.Fatal("裸请求属于旧模式，不该出现 has_more")
	}
}

// ─── 鉴权 ────────────────────────────────────────────────

func TestMessagesPagingAuthz(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()
	keyA, _, uidA, _ := store.CreateAccessKey(ctx, "authz-a")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "authz-b")
	keyC, _, uidC, _ := store.CreateAccessKey(ctx, "authz-c")
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-authz-a")
	tokC, devC := mustLogin(t, ts.URL, keyC, "", "fp-authz-c")
	cid := C2CID(uidA, uidB)
	seedHistory(t, store, cid, uidA, 5)

	// 局外人：三种取消息的方式都必须 403，且不能漏出正文
	for _, q := range []string{"?after_seq=0", "?limit=10&latest=1", "?limit=10&before_seq=6"} {
		_, keys, status := fetchMessages(t, ts.URL, cid, q, tokC, devC)
		if status != http.StatusForbidden {
			t.Fatalf("局外人 %s 应回 403，实际 %d", q, status)
		}
		var code float64
		_ = json.Unmarshal(keys["code"], &code)
		if code != codeNoAccess {
			t.Fatalf("局外人 %s 的业务码 = %v，期望 %d", q, code, codeNoAccess)
		}
		if strings.Contains(string(keys["message"]), "历史 5") {
			t.Fatalf("被拒的 %s 不该带回消息内容", q)
		}
	}

	// 不存在的群：不区分"不存在"和"没权限"，统一 403，免得变成探针
	if _, _, status := fetchMessages(t, ts.URL, "grp_987654321", "?limit=10&latest=1", tokA, devA); status != http.StatusForbidden {
		t.Fatalf("不存在的群应回 403，实际 %d", status)
	}

	// cid 合法、自己也是当事方，但对方 uid 根本不存在：这是真的没有消息，回空页
	const ghost = int64(999999999)
	if _, err := store.GetUser(ctx, ghost); err == nil {
		t.Fatalf("测试前提失败：uid %d 竟然存在", ghost)
	}
	ghostCID := C2CID(uidA, ghost)
	page, _, status := fetchMessages(t, ts.URL, ghostCID, "?limit=10&latest=1", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 0 || page.HasMore == nil || *page.HasMore {
		t.Fatalf("空会话应回 200 + 空页: status=%d 条数=%d", status, len(page.Messages))
	}

	// 群聊里的局外人也要挡住（群成员判定走 memberRole，不是看 cid 猜）
	gid, err := store.CreateGroup(ctx, uidA, "分页测试群", nil)
	if err != nil {
		t.Fatal(err)
	}
	grpCID := GroupCID(gid.ID)
	if _, _, err := store.SendMessage(ctx, grpCID, uidA, "d", "grp-seed", 1, "群里的一条"); err != nil {
		t.Fatal(err)
	}
	if _, _, status := fetchMessages(t, ts.URL, grpCID, "?limit=10&latest=1", tokC, devC); status != http.StatusForbidden {
		t.Fatalf("非群成员应回 403，实际 %d", status)
	}
	page, _, status = fetchMessages(t, ts.URL, grpCID, "?limit=10&latest=1", tokA, devA)
	if status != http.StatusOK || len(page.Messages) != 1 || page.Messages[0].Content != "群里的一条" {
		t.Fatalf("群成员应能取到最新页: status=%d 条数=%d", status, len(page.Messages))
	}
	// uidC 是 c2c_A_C 的当事方，不该被误拒
	if _, _, status := fetchMessages(t, ts.URL, C2CID(uidA, uidC), "?limit=10&latest=1", tokC, devC); status != http.StatusOK {
		t.Fatalf("uidC 是 c2c_A_C 的当事方，不该被拒: %d", status)
	}
}

// ─── 查询计划：必须走索引，不许全量拉取后切片 ────────────

func TestMessagesPagingQueryPlan(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	cid := C2CID(1, 2)
	seedHistory(t, store, cid, 1, 50)

	for _, bounded := range []bool{true, false} {
		args := []any{cid}
		if bounded {
			args = append(args, 25)
		}
		args = append(args, 11) // limit+1
		rows, err := store.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+messagePageSQL(bounded), args...)
		if err != nil {
			t.Fatalf("EXPLAIN 失败: %v", err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		joined := strings.Join(plan, " | ")
		t.Logf("bounded=%v plan: %s", bounded, joined)
		if !strings.Contains(joined, "idx_msg_seq") {
			t.Fatalf("bounded=%v 没走 idx_msg_seq，长会话会退化成全表拉取: %s", bounded, joined)
		}
		// 出现临时 B 树就说明它在整表排序后再切片
		if strings.Contains(joined, "TEMP B-TREE") {
			t.Fatalf("bounded=%v 在整表排序: %s", bounded, joined)
		}
	}
}
