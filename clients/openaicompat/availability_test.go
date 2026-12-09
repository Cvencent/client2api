package openaicompat

import (
	"context"
	"errors"
	"testing"
	"time"

	"client2api/internal/core"
)

// availability.go 钉住：模型级全冷却必须在预检里答出来，让网关直接跳平台，
// 而不是打进来、0.2 秒后收到 429。
//
// 现场（2026-12-09 19:19:48）：workbuddy 被预检跳过，网关进入 officeace，
// officeace 回「has a key for model "deepseek-v4.1-flash" but it is cooling down
// until …」，整条请求以 429 结束，尽管链上还有别的平台。模块自己明明在内存里
// 就知道这个模型没有可用的 key —— 预检必须问它。

func availabilitySource(t *testing.T, rows ...storedProvider) *source {
	t.Helper()
	s, err := newSource("officeace", core.SourceConfig{BaseURL: "https://modelgw-0006.officeace.example/v2"}, core.Deps{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("new source: %v", err)
	}
	s.mu.Lock()
	s.active = true
	s.rows = rows
	s.mu.Unlock()
	return s
}

func TestAvailableSkipsAPlatformWhoseOnlyKeyCoolsDown(t *testing.T) {
	s := availabilitySource(t, storedProvider{ID: "a", APIKey: "k", Models: []string{"m"}})
	s.mu.Lock()
	s.cooling["a"] = time.Now().Add(40 * time.Second)
	s.mu.Unlock()

	err := s.Available("m", false)
	if err == nil {
		t.Fatal("全冷却时预检说「可以试」：网关会打进来，0.2 秒后收到 429（2026-12-09 现场）")
	}
	if !errors.Is(err, core.ErrBusy) {
		t.Fatalf("冷却拒绝必须是 ErrBusy（网关的「跳过本平台、不花重试」判定），got %v", err)
	}
	if core.CoolingUntilOf(err).IsZero() {
		t.Fatal("冷却拒绝没有携带解除时刻：使用记录会退化成通用的并发已满文案")
	}
}

func TestAvailablePassesWhenOneKeyCanServe(t *testing.T) {
	s := availabilitySource(t,
		storedProvider{ID: "cool", APIKey: "k1", Models: []string{"m"}},
		storedProvider{ID: "ready", APIKey: "k2", Models: []string{"m"}},
	)
	s.mu.Lock()
	s.cooling["cool"] = time.Now().Add(time.Minute)
	s.mu.Unlock()

	if err := s.Available("m", false); err != nil {
		t.Fatalf("还有一个 key 可用时预检拒绝了：%v", err)
	}
}

func TestAvailableSkipsAPlatformWhoseKeysAreRejected(t *testing.T) {
	s := availabilitySource(t, storedProvider{ID: "dead", APIKey: "k", Models: []string{"m"}})
	s.mu.Lock()
	s.invalid["dead"] = true
	s.mu.Unlock()

	if err := s.Available("m", false); err == nil {
		t.Fatal("全部被拒的 key 被当成可用")
	}
}

func TestAvailableReportsAPairParkAsModelRefusal(t *testing.T) {
	s := availabilitySource(t, storedProvider{ID: "a", APIKey: "k", Models: []string{"m"}})
	s.mu.Lock()
	s.modelCool[modelParkKey{id: "a", model: "m"}] = modelParkRecord{until: time.Now().Add(time.Minute), reason: modelParkReason}
	s.mu.Unlock()

	err := s.Available("m", false)
	if err == nil {
		t.Fatal("配对停放时预检说「可以试」")
	}
	f, ok := core.AsFailure(err)
	if !ok || f.Kind != core.FailureModelRefused {
		t.Fatalf("配对停放必须是 FailureModelRefused（网关按它切平台），got %v", err)
	}
}

func TestAvailableRejectsAnUnknownModel(t *testing.T) {
	s := availabilitySource(t, storedProvider{ID: "a", APIKey: "k", Models: []string{"m"}})
	if err := s.Available("nope", false); err == nil {
		t.Fatal("不在池里的模型被当成可用")
	}
}

var _ = context.Background
