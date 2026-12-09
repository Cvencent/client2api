package openaicompat

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// officeace 的 401 语义：0 积分是账单拒绝，其余一律按凭据死掉处理。
//
// 2026-11-02（#104）曾把否决宽化成「有过任何读数 → auth 一律走 quota 短冷却」，
// 依据是 #85 的「APIG.1009 从来不是 key 死亡」。但 #85 测的是**读数路径**
// （IAM 签名的 models/balance）；chat 用的是长期 App Key / App Secret 的 HTTP
// Basic，这一对真的会被轮换/撤销。
//
// 2026-12-09 操作员现场（账号 oa-9e28…，积分 50，APIG.1009 连续多天）证明宽化
// 的后果是无限循环：5 分钟冷却到点 → 选中 → 401 → 再冷却，面板显示「限流」但
// 永远不会恢复。操作员的口径：
//
//	"401是没有权限，那401这个账号肯定就废了 ... 碰到401，直接就把这个账号停了"
//
// 现行语义：只有**读数为 0** 的 401 走 quota 冷却（这是厂商的账单拒绝，充值/
// 签到即可复活，#57）；正数 / 不限量 / 从未读过一律 kindAuth → 账号异常。
// 拒绝文本仍然不能作为判别信号：厂商对耗尽的订阅回的就是同一句
// `AppKey or AppSecret is invalid` + APIG.1009（officeAceDrainedSubscriptionJSON
// 就是这个形状）。

// TestOfficeAceVetoOnlyZeroCreditIsCredits pins the narrowed veto: a zero
// reading is the billing refusal (quota cooldown), everything else is a
// permission verdict (账号异常) -- including an account no read has touched.
func TestOfficeAceVetoOnlyZeroCreditIsCredits(t *testing.T) {
	o := &officeAceSource{source: &source{now: time.Now, cooling: map[string]time.Time{}}}
	now := time.Now()

	if o.officeAceRefusalIsCredits("never-read") {
		t.Fatal("从未读过余额的账号被豁免了：没有读数就没有账单解释，401 必须按凭据死掉处理")
	}

	o.noteOfficeAcePoints("drained", 0, now)
	if !o.officeAceRefusalIsCredits("drained") {
		t.Fatal("读数为 0 的账号没有走 quota：厂商的耗尽 401 会被标成「账号异常」，充值后也无法自动复活（issue #57）")
	}

	cases := []struct {
		id  string
		pos int64
	}{
		{"one", 1},
		{"funded", 45},
		{"big", 3300},
		{"unlimited", -1},
	}
	for _, c := range cases {
		o.noteOfficeAcePoints(c.id, c.pos, now)
		if o.officeAceRefusalIsCredits(c.id) {
			t.Errorf("读数 %d 的账号仍被豁免：它的 401 会停在 5 分钟冷却里无限循环，而不是直接停用（2026-12-09 操作员口径）", c.pos)
		}
	}
}

// TestOfficeAceVetoReadsTheRefusalText 钉住「文本不是判别信号」这件事本身：这家
// 厂商对耗尽的订阅回的就是那句 AppKey / AppSecret 文本，所以任何按消息内容把
// 它判回死 key 的规则都会重新冻结 #57 的耗尽路径。
func TestOfficeAceVetoReadsTheRefusalText(t *testing.T) {
	o := &officeAceSource{source: &source{now: time.Now, cooling: map[string]time.Time{}}}
	o.noteOfficeAcePoints("drained", 0, time.Now())
	// 这正是 fixture 里代表「耗尽」的那一句（与 premium 测试共用的形状）。
	if !o.officeAceRefusalIsCredits("drained") {
		t.Fatal("耗尽的账号被按拒绝文本判回了死 key：租借包烧穿会被标成「账号异常」并自锁（issue #57/#104）")
	}
}

// TestOfficeAceFundedKeyStopsOnTheFirstRefusal is the operator's 2026-12-09
// shape: a positive-balance account whose model key is rejected with a 401 must
// be taken out of rotation immediately (账号异常), not cooled down and retried
// every five minutes while the panel shows 限流.
func TestOfficeAceFundedKeyStopsOnTheFirstRefusal(t *testing.T) {
	var chatCalls atomic.Int32
	// 5300 额度、用了 0：积分充足，chat 仍回 401 APIG.1009。
	funded := `{
  "subscribe_status": "SUBSCRIBED",
  "skus": [{
    "sku_code": "officeace.personal.package.trial",
    "subscribe_status": "SUBSCRIBED",
    "quotas": [
      {"sku_attr_code": "officeace_points", "sku_value": "5300", "current_value": "0",
       "effective_time": "2026-10-16T09:21:49.739Z", "expired_time": "2099-01-01T00:00:00.000Z"}
    ]
  }],
  "bonus_skus": []
}`
	srv := officeAceChatServer(t, funded, &chatCalls)
	defer srv.Close()

	o := officeAcePremiumSource(t, srv)
	id := officeAceAddChatAccount(t, o, srv)
	if _, err := o.AccountBalance(context.Background(), id, 0); err != nil {
		t.Fatalf("balance: %v", err)
	}
	if err := officeAceChatOnce(t, o.source); err == nil {
		t.Fatal("chat against a refused key unexpectedly succeeded")
	}
	records, err := o.source.Accounts(context.Background())
	if err != nil {
		t.Fatalf("accounts: %v", err)
	}
	for _, a := range records {
		if a.ID != id {
			continue
		}
		if a.State != "invalid" {
			t.Fatalf("state after a funded 401 = %q, want invalid：有积分的 401 是凭据被拒，不能停在冷却里无限重试", a.State)
		}
		return
	}
	t.Fatalf("account %s missing from %+v", id, records)
}
