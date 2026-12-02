package main

import "testing"

// TestDerefStr 覆盖 *string 配置读取：nil（老配置没写该字段）按空串处理，
// 而不是当成某个默认字面量——种子字段的「未配置」与「显式留空」语义相同。
func TestDerefStr(t *testing.T) {
	if got := derefStr(nil); got != "" {
		t.Fatalf("derefStr(nil) = %q, want 空串", got)
	}
	if got := derefStr(strPtr("none")); got != "none" {
		t.Fatalf("derefStr(strPtr(none)) = %q, want none", got)
	}
	if got := derefStr(strPtr("")); got != "" {
		t.Fatalf("derefStr(strPtr(\"\")) = %q, want 空串", got)
	}
}
