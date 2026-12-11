package proxy

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"agnesproxy/internal/feedback"
)

// FR-16：数据面反馈提交端到端——提交、限频、超长拒绝；自动附 in_flight 上下文。
func TestFeedbackSubmitEndpoint(t *testing.T) {
	dir := t.TempDir()
	fbk := feedback.New(filepath.Join(dir, "feedback.json"))
	srv := httptest.NewServer(newFake(`200:{"ok":true}`))
	defer srv.Close()
	h, _, _, _ := newTestHandler(t, []string{"sk-AAAA1111"}, srv)
	h.d.Feedback = fbk
	h.d.Version = "test"

	w := do(h, "POST", "/feedback/submit", `{"note":"返回内容和 prompt 完全无关"}`, nil)
	if w.Code != 202 {
		t.Fatalf("提交期望 202，实得 %d body=%s", w.Code, w.Body.String())
	}
	list := fbk.List()
	if len(list) != 1 || list[0].Note != "返回内容和 prompt 完全无关" {
		t.Fatalf("反馈未落库：%+v", list)
	}
	if list[0].InFlight != 1 || list[0].Version != "test" {
		t.Fatalf("自动上下文不符：%+v", list[0])
	}
	// 空内容
	w = do(h, "POST", "/feedback/submit", `{"note":"  "}`, nil)
	if w.Code != 400 {
		t.Fatalf("空内容期望 400，实得 %d", w.Code)
	}
	// 超 4KB
	big := `{"note":"` + strings.Repeat("x", 4200) + `"}`
	w = do(h, "POST", "/feedback/submit", big, nil)
	if w.Code != 400 {
		t.Fatalf("超长期望 400，实得 %d", w.Code)
	}
	// 限频：同 IP（httptest 默认同源）第 11 次拒
	for i := 0; i < 9; i++ {
		do(h, "POST", "/feedback/submit", `{"note":"n"}`, nil)
	}
	w = do(h, "POST", "/feedback/submit", `{"note":"n"}`, nil)
	if w.Code != 429 {
		t.Fatalf("限频期望 429，实得 %d", w.Code)
	}
	// 禁用时 501
	h.d.Feedback = nil
	w = do(h, "POST", "/feedback/submit", `{"note":"x"}`, nil)
	if w.Code != 501 {
		t.Fatalf("禁用期望 501，实得 %d", w.Code)
	}
}
