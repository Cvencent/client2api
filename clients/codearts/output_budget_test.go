package codearts

import (
	"errors"
	"net/http"
	"testing"

	"client2api/internal/core"
)

// 2026-12-15 现场：MiniMax Code 的请求带着超过 131072 的输出预算打到 codearts，
// 厂商回 400 `InferHub.001001005.400: The request param is invalid`。模块把它归
// 为 kindClient（终态），整条链就此结束——而 workbuddy/loomy 等平台能接受更大的
// max_tokens。修法：这个拒绝对本平台是终态，但对整条链是「平台级拒绝」
// （FailureModelRefused → nextPlatform），网关换下一个平台。

const outputBudgetBody = `{"error_code":"InferHub.001001005.400","error_msg":"The request param is invalid, Please check it"}`

func TestOutputBudgetOverflowIsPlatformScoped(t *testing.T) {
	base := newUpstreamError(http.StatusBadRequest, outputBudgetBody, nil)
	wrapped := outputBudgetRefusal(base, maxTokensCeiling+1)
	var budget *errOutputBudget
	if !errors.As(wrapped, &budget) {
		t.Fatalf("超过上限的输出预算没有被标记：%v", wrapped)
	}
	if got := failureKindForErr(wrapped); got != core.FailureModelRefused {
		t.Fatalf("failureKindForErr = %q, want model_refused（nextPlatform=true，网关才会换平台）", got)
	}
	// 同一平台内的轮换是徒劳的：上限是平台级的，不该再换 codearts 的其它账号。
	if k, _ := classifyErr(wrapped); retryable(k) {
		t.Fatalf("输出预算拒绝被当成可轮换错误（kind=%v）：换账号只会再撞同一个上限", k)
	}
}

func TestOutputBudgetNotWrappedWithinCeiling(t *testing.T) {
	base := newUpstreamError(http.StatusBadRequest, outputBudgetBody, nil)
	wrapped := outputBudgetRefusal(base, maxTokensCeiling)
	var budget *errOutputBudget
	if errors.As(wrapped, &budget) {
		t.Fatal("未超过上限的请求被误标成输出预算拒绝")
	}
	if got := failureKindForErr(wrapped); got != core.FailureOther {
		t.Fatalf("failureKindForErr = %q, want other（真正的请求形状 400 仍应终态）", got)
	}
}

func TestOutputBudgetRequiresTheCeilingWording(t *testing.T) {
	// 同一个状态码但文案不是「request param is invalid」时，不能按预算上限处理：
	// 例如真的请求形状错误必须保持终态。
	other := newUpstreamError(http.StatusBadRequest, `{"error_code":"InferHub.001001005.400","error_msg":"messages is required"}`, nil)
	wrapped := outputBudgetRefusal(other, maxTokensCeiling+1)
	var budget *errOutputBudget
	if errors.As(wrapped, &budget) {
		t.Fatal("非「request param is invalid」的 400 被误判成输出预算拒绝")
	}
}

// TestMaxTokensClampedToTheVendorCeiling pins the availability half: a caller
// budget above the ceiling is lowered to what the vendor will actually serve,
// instead of being sent and refused.  A budget under the ceiling is untouched.
func TestMaxTokensClampedToTheVendorCeiling(t *testing.T) {
	c := &Client{}
	over := maxTokensCeiling + 1000
	if got := c.maxTokensFor(&core.ChatRequest{MaxTokens: &over}); got != maxTokensCeiling {
		t.Fatalf("maxTokensFor(over) = %d, want %d", got, maxTokensCeiling)
	}
	under := 128000
	if got := c.maxTokensFor(&core.ChatRequest{MaxTokens: &under}); got != 128000 {
		t.Fatalf("maxTokensFor(128000) = %d, want 128000 (未被无谓压低)", got)
	}
	if got := explicitMaxTokens(&core.ChatRequest{MaxTokens: &over}); got != over {
		t.Fatalf("explicitMaxTokens = %d, want the caller's original %d", got, over)
	}
}
