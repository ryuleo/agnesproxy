package pool

import (
	"testing"
	"time"
)

// FR-15.8：站点模型清单闸门。
// 国内站 key 只能跑国内站清单里的模型，国际站同理；清单未知放行；
// 已建单任务的轮询走旁路豁免（钱已花，必须能查回结果）。
func TestStationModelsGate(t *testing.T) {
	hosts := map[string]string{
		"cn1":   "https://api.agnes-ai.cn",
		"intl1": "https://apihub.agnes-ai.cn",
	}
	gate := func(host, model string) (allowed, known bool) {
		switch host {
		case "https://api.agnes-ai.cn":
			return model == "cn-model" || model == "shared", true
		case "https://apihub.agnes-ai.cn":
			return model == "intl-model" || model == "shared", true
		}
		return true, false
	}
	p := New(Config{Soft: 30 * time.Second, Hard: time.Hour, Model: time.Minute, Threshold: 3,
		StationModels: gate}, []string{"cn1", "intl1"},
		func(id string) string { return hosts[id] }, func(string) bool { return false })

	// 各站自己的模型：只选中对应站
	if k := p.Pick(EPChat, "cn-model"); k == nil || k.ID != "cn1" {
		t.Fatalf("cn-model 应选中 cn1，得 %+v", k)
	}
	if k := p.Pick(EPChat, "intl-model"); k == nil || k.ID != "intl1" {
		t.Fatalf("intl-model 应选中 intl1，得 %+v", k)
	}
	// 两站都有的模型：按行序取第一把
	if k := p.Pick(EPChat, "shared"); k == nil || k.ID != "cn1" {
		t.Fatalf("shared 应按行序取 cn1，得 %+v", k)
	}
	// 两站都没有的模型：一把都不能选，且计数 = 2（502 文案用它解释）
	if k := p.Pick(EPChat, "nowhere"); k != nil {
		t.Fatalf("清单都没有的模型不该选中任何 key，得 %s", k.ID)
	}
	if n := p.StationRejectedOf(ClassChat, "nowhere"); n != 2 {
		t.Fatalf("应记 2 把站点不匹配，得 %d", n)
	}
	// 同一判据的导出形态必须一致（亲和命中复核走 Healthy）
	if p.Healthy("cn1", EPChat, "intl-model") {
		t.Fatal("cn1 不该被判为可跑 intl-model")
	}
	if !p.Healthy("intl1", EPChat, "intl-model") {
		t.Fatal("intl1 应可跑 intl-model")
	}
	// 没有模型语义的调用（/v1/models 转发等）不受影响
	if k := p.Pick(EPChat, ""); k == nil {
		t.Fatal("空模型名不该被站点闸门挡住")
	}
	// 已建单任务的轮询旁路豁免：同一模型也必须能查到
	if k := p.PickExcludingBypassFilter(EPVideoPoll, "nowhere", nil); k == nil {
		t.Fatal("轮询旁路不应受站点清单约束（已建单任务的查询必须能回结果）")
	}
}

// 清单未知（没取过/取失败）必须放行：不能因为面板没点刷新就把全池判死。
func TestStationModelsUnknownAllows(t *testing.T) {
	p := New(Config{Soft: 30 * time.Second, Hard: time.Hour, Model: time.Minute, Threshold: 3,
		StationModels: func(string, string) (bool, bool) { return true, false }},
		[]string{"k1"}, func(string) string { return "https://api.agnes-ai.cn" }, func(string) bool { return false })

	if k := p.Pick(EPChat, "whatever"); k == nil {
		t.Fatal("清单未知时应放行")
	}
	if n := p.StationRejectedOf(ClassChat, "whatever"); n != 0 {
		t.Fatalf("清单未知不该记站点不匹配，得 %d", n)
	}
}

// 未装配回调（旧装配/单测）：行为与加闸门之前完全一致。
func TestStationModelsNilCallback(t *testing.T) {
	p := New(Config{Soft: 30 * time.Second, Hard: time.Hour, Model: time.Minute, Threshold: 3},
		[]string{"k1"}, func(string) string { return "https://api.agnes-ai.cn" }, func(string) bool { return false })
	if k := p.Pick(EPChat, "whatever"); k == nil {
		t.Fatal("没装站点回调时应保持原行为（放行）")
	}
	if n := p.StationRejectedOf(ClassChat, "whatever"); n != 0 {
		t.Fatalf("没装回调不该记账，得 %d", n)
	}
}
