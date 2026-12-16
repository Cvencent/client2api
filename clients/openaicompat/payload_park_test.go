package openaicompat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"client2api/internal/core"
)

// 2026-12-16 现场：wylon 单账号，一个 ~304K token 的会话每轮被厂商以
// HTTP 413「Request body is too large」拒绝；模块把它当 FailureUpstream 并把
// 唯一账号 park 10 秒，另一个健康的 135K 会话在同一窗口里全读成「平台暂无
// 可用账号 / 冷却中」，看起来像「只有一两个并发能打上去」。
// 413 是这次请求（体积/附件）的属性，不是账号的：不得 park 账号，且同平台
// 重发同一超大体没有意义——一次就该把错误交回网关，由网关切下一个平台。
func TestA413DoesNotParkTheAccount(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = w.Write([]byte(`{"error":{"message":"Request body is too large"}}`))
	}))
	defer srv.Close()

	s, err := newSource("wylon", core.SourceConfig{BaseURL: srv.URL}, core.Deps{
		DataDir:    t.TempDir(),
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddAccount(context.Background(), core.AccountSpec{
		Fields: map[string]string{"api_key": "key-a", "models": "big-model"},
	}); err != nil {
		t.Fatal(err)
	}

	req := &core.ChatRequest{
		Model:    "big-model",
		Messages: []core.Message{{Role: "user", Content: strings.Repeat("x", 64<<10)}},
	}
	_, err = s.Chat(context.Background(), req)
	f, ok := core.AsFailure(err)
	if !ok || f.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("err = %v, want the vendor's 413 preserved so the gateway can fail over", err)
	}
	// 同平台不重发同一超大体：一次即返回，由网关切平台。
	if got := atomic.LoadInt64(&hits); got != 1 {
		t.Fatalf("upstream hits = %d, want 1: an oversized body must not be re-sent to the same relay", got)
	}
	// 账号必须仍 ready，不能因为一次超大请求被 park。
	recs, _ := s.Accounts(context.Background())
	if len(recs) != 1 || recs[0].State != "ready" {
		t.Fatalf("account state = %+v, want ready: a 413 is request-scoped, not a credential verdict", recs)
	}
}
