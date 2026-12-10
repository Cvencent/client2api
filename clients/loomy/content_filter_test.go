package loomy

import (
	"errors"
	"testing"

	"client2api/internal/core"
)

// loomy 上游 iflytek-spark 的内容安全过滤器 400（data_inspection_failed
// 「内容可能包含敏感信息」）此前零识别 → 落通用 400 → 网关按「400 终态」
// 不切平台 + 会话粘性钉死 = 同一对话无限 502（2026-11-24 / 2026-12-10 现场）。
//
// 修法：识别该形状 → FailureImageRefused 词汇（nextPlatform=true，过滤器
// 口径 per-vendor，同一段文本 A 拒 B 收，#243 先例）→ 网关跳下一个平台，
// 单跳封顶由网关既有边界管。

func TestContentFilterRefusalClassifiedAsPlatformScoped(t *testing.T) {
	// 2026-12-10 实弹原文（含 metadata.provider_name=iflytek-spark-loomy-2）。
	raw := `{"error":{"message":"内容可能包含敏感信息，无法处理，请调整后重试","type":"data_inspection_failed","param":null,"code":400,"metadata":{"provider_name":"iflytek-spark-loomy-2"}}}`
	err := &apiError{Status: 400, Message: truncate(raw, 300)}

	if !err.contentFiltered() {
		t.Fatal("实弹原文没有被识别为内容过滤拒绝")
	}
	if got := failureKind(err); got != core.FailureImageRefused {
		t.Fatalf("failureKind = %q, want image_refused（nextPlatform=true 的词汇）；通用 400 会被网关判终态不切", got)
	}
}

func TestClassifiedFailureCarriesKindAndAccount(t *testing.T) {
	err := &apiError{Status: 400, Message: "内容可能包含敏感信息，无法处理，请调整后重试"}
	f, ok := core.AsFailure(classifyFailure(err, "loomy-26"))
	if !ok {
		t.Fatal("classifyFailure 没有把内容过滤拒绝包装成 *core.Failure：网关拿不到 kind 就按未分类处理")
	}
	if f.Kind != core.FailureImageRefused {
		t.Fatalf("wrapped kind = %q, want image_refused", f.Kind)
	}
	if f.Account != "loomy-26" {
		t.Fatalf("wrapped account = %q, want loomy-26", f.Account)
	}
}

func TestUnicodeEscapedRefusalIsStillRecognised(t *testing.T) {
	// 厂商把中文转义成 \uXXXX 时也要认出来（errors.go 的 unescapeWireEscapes）。
	escaped := `\u5185\u5bb9\u53ef\u80fd\u5305\u542b\u654f\u611f\u4fe1\u606f`
	err := &apiError{Status: 400, Message: escaped}
	if !err.contentFiltered() {
		t.Fatal("转义路径没有被识别：厂商转义中文后过滤器拒绝会漏判回通用 400")
	}
}

func TestOrdinaryBadRequestStaysTerminal(t *testing.T) {
	// 请求形状的 400（不是过滤器）必须保持终态：误切平台只是把坏请求换个地方再拒一次。
	err := &apiError{Status: 400, Message: `{"error":{"message":"Invalid request: messages is required"}}`}
	if err.contentFiltered() {
		t.Fatal("普通 400 被误判成内容过滤")
	}
	if got := failureKind(err); got == core.FailureImageRefused {
		t.Fatalf("普通 400 不该落 image_refused，got %q", got)
	}
}

func TestPromptTooLongStillWinsTheWindowKind(t *testing.T) {
	// 「内容太长」是请求形状问题，必须保持 FailureContextWindow（400 + 保留给
	// 调用方压缩），不能被过滤器词汇劫走。
	err := &apiError{Status: 400, Message: "内容太长了，请精简输入或开启新对话"}
	if err.contentFiltered() {
		t.Fatal("prompt-too-long 文本被误判为内容过滤")
	}
	if got := failureKind(err); got != core.FailureContextWindow {
		t.Fatalf("prompt-too-long kind = %q, want context_window_exceeded", got)
	}
}

var _ = errors.New
