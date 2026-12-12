package models

import "testing"

// FR-15.8：站点模型索引按站隔离，且「清单未知」必须放行（不能因为没取过就断路）。
func TestIndexPerStation(t *testing.T) {
	x := NewIndex()

	// 未知站：放行 + known=false
	if ok, known := x.Has("国内站", "any"); !ok || known {
		t.Fatalf("清单未知时应放行且 known=false，得 ok=%v known=%v", ok, known)
	}

	x.Set("国内站", []string{"cn-only", "shared"})
	if ok, known := x.Has("国内站", "cn-only"); !ok || !known {
		t.Fatalf("本站清单里的模型应放行，得 ok=%v known=%v", ok, known)
	}
	if ok, known := x.Has("国内站", "intl-only"); ok || !known {
		t.Fatalf("本站清单没有的模型应拒绝，得 ok=%v known=%v", ok, known)
	}
	// 另一站不受影响（还没清单 ⇒ 放行且未知）
	if ok, known := x.Has("国际站", "cn-only"); !ok || known {
		t.Fatalf("未设清单的站应放行且 known=false，得 ok=%v known=%v", ok, known)
	}

	// AllowsHost 按网关归站（apihub = 国际站，api.agnes-ai.cn = 国内站）
	x.Set("国际站", []string{"intl-only"})
	if ok, _ := x.AllowsHost("https://api.agnes-ai.cn", "intl-only"); ok {
		t.Fatal("国内站的 host 不应命中国际站清单")
	}
	if ok, known := x.AllowsHost("https://apihub.agnes-ai.cn", "intl-only"); !ok || !known {
		t.Fatalf("国际站 host 应命中国际站清单，得 ok=%v known=%v", ok, known)
	}

	// 空清单等价「未知」：不能把站判死（取回 200 但没解析出模型时也会 Set 空）
	x.Set("国内站", nil)
	if ok, known := x.Has("国内站", "anything"); !ok || known {
		t.Fatalf("空清单应视作未知并放行，得 ok=%v known=%v", ok, known)
	}

	// 空模型名不参与判断（没有模型语义的端点，如 /v1/models 转发）
	if ok, known := x.Has("国内站", ""); !ok || known {
		t.Fatalf("空模型名应放行且 known=false，得 ok=%v known=%v", ok, known)
	}

	if labels := x.Labels(); len(labels) != 2 {
		t.Fatalf("应有两个站的清单，得 %v", labels)
	}
}

// nil 索引是合法装配（旧调用方/单测）：一律放行，不 panic。
func TestIndexNilSafe(t *testing.T) {
	var x *Index
	x.Set("国内站", []string{"a"})
	if ok, known := x.Has("国内站", "b"); !ok || known {
		t.Fatalf("nil 索引应放行，得 ok=%v known=%v", ok, known)
	}
	if ok, _ := x.AllowsHost("https://api.agnes-ai.cn", "b"); !ok {
		t.Fatal("nil 索引 AllowsHost 应放行")
	}
	if x.Labels() != nil {
		t.Fatal("nil 索引 Labels 应为 nil")
	}
}
