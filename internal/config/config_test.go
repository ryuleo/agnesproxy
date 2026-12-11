package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 测试组 ⑥ 的配置部分：超时矩阵与「只放大不压低」（FR-4.4）。

func TestDefaultsMatchDesignDoc(t *testing.T) {
	c := Default()
	if c.Port != 8787 {
		t.Errorf("Port = %d want 8787", c.Port)
	}
	h := c.Timeouts.Header
	if h["chat"] != 60 || h["images"] != 180 || h["video_create"] != 60 || h["video_poll"] != 30 {
		t.Errorf("header 超时矩阵不符: %+v", h)
	}
	if h["global"] != 120 {
		t.Errorf("未归类端点必须有 global 兜底，得 %v", h["global"])
	}
	if c.ConnectTimeout() != 10*time.Second || c.StreamIdle() != 90*time.Second {
		t.Errorf("connect/stream_idle = %v/%v want 10s/90s", c.ConnectTimeout(), c.StreamIdle())
	}
	soft, hard, model, thr := c.CooldownCfg()
	if soft != 60*time.Second || hard != 5*time.Hour || model != 60*time.Second || thr != 3 {
		t.Errorf("冷却默认不符: %v/%v/%v/%d", soft, hard, model, thr)
	}
	if c.MaxBody() != 32*1024*1024 {
		t.Errorf("body 上限 = %d want 32MB", c.MaxBody())
	}
	if c.GlobalConcurrency != 64 {
		t.Errorf("全局并发 = %d want 64", c.GlobalConcurrency)
	}
	if !c.Affinity.Enabled || !c.Affinity.Persist {
		t.Errorf("亲和默认应开启且落盘（FR-5.3 v1.35 改判：OQ-1 实测跨 key 不可查）: %+v", c.Affinity)
	}
	if c.Poll.IntervalMS < 1000 || c.Poll.IntervalMS > 2000 {
		t.Errorf("轮询间隔 %dms 违反官方 1–2s 建议", c.Poll.IntervalMS)
	}
	// FR-13.13 v1.8：本机自用默认不要登录（写操作仍受 Host/Origin 守卫）。
	// 这条是「默认值」而不是「能力」：有人把它改回 true 也只是多一道登录。
	if c.Auth.RequireLogin {
		t.Errorf("auth.require_login 默认应为 false（本机自用免登录）: %+v", c.Auth)
	}
}

// FR-4.4 硬约束：配置只能把超时放大，不得压到下限以下。
func TestTimeoutOnlyGrows(t *testing.T) {
	c := Default()
	c.Timeouts.Header["images"] = 5 // 有人手贱改小
	if got := c.Timeout("images", 30); got < 30*time.Second {
		t.Errorf("images 超时被压到 %v，取值方法必须兜住", got)
	}
	c.Timeouts.Header["chat"] = 300 // 放大应生效
	if got := c.Timeout("chat", 0); got != 300*time.Second {
		t.Errorf("放大未生效: %v", got)
	}
	// 未知端点走 global，不得悄悄套用 chat 的 60s
	if got := c.Timeout("nonsense", 0); got < 120*time.Second {
		t.Errorf("未知端点 = %v，应 ≥ global 120s（否则长任务被本地掐断）", got)
	}
	// global 被删空也不能变 0
	c.Timeouts.Header = map[string]int{}
	if got := c.Timeout("anything", 0); got <= 0 {
		t.Errorf("空表下超时 = %v", got)
	}
}

func TestFloors(t *testing.T) {
	c := Default()
	c.Timeouts.StreamIdleS = 1
	if got := c.StreamIdle(); got < 60*time.Second {
		t.Errorf("stream idle 压到 %v（下限 60s）", got)
	}
	c.Timeouts.ConnectS = 0
	if got := c.ConnectTimeout(); got < 5*time.Second {
		t.Errorf("连接超时 %v 低于下限", got)
	}
	c.MaxBodyMB = 1
	if got := c.MaxBody(); got < 8*1024*1024 {
		t.Errorf("body 上限 %d 低于 8MB", got)
	}
	c.Cooldown.SoftS, c.Cooldown.HardS, c.Cooldown.ModelS, c.Cooldown.ErrThreshold = 0, 0, 0, 0
	soft, hard, model, thr := c.CooldownCfg()
	if soft < 15*time.Second || hard < 60*time.Second || model < 15*time.Second || thr < 1 {
		t.Errorf("冷却被压坏: %v/%v/%v/%d", soft, hard, model, thr)
	}
}

// 配置文件缺失 ⇒ 全默认、不报错；坏了 ⇒ 默认 + error 但不中断启动（FR-11.3）。
func TestLoadMissingAndBroken(t *testing.T) {
	dir := t.TempDir()
	c, err := Load(dir)
	if err != nil {
		t.Errorf("无 config.json 不该报错: %v", err)
	}
	if c.Port != 8787 {
		t.Error("应回落默认值")
	}
	if c.StateFile != filepath.Join(dir, "state.json") {
		t.Errorf("路径未随数据目录定位: %s", c.StateFile)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{ nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	c2, err2 := Load(dir)
	if err2 == nil {
		t.Error("坏配置应报 error（面板显示警告）")
	}
	if c2.Port != 8787 || c2.Timeout("images", 0) < 30*time.Second {
		t.Error("坏配置仍须给可用默认值，不得起不来")
	}
}

// 部分覆盖：只写 port 时其余字段必须仍是默认值（json.Unmarshal 进已填充的结构）。
func TestPartialOverrideKeepsRestDefault(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"port":9100}`), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != 9100 {
		t.Errorf("Port = %d", c.Port)
	}
	if c.Timeouts.Header["images"] != 180 {
		t.Errorf("未写的超时表被清空了: %+v", c.Timeouts.Header)
	}
	if c.Pricing.VideoPerSecondCNY["2K"] != 0.35 {
		t.Errorf("单价表丢了: %+v", c.Pricing.VideoPerSecondCNY)
	}
}

// v1.72：端口只认 config.json（面板是唯一入口）。环境变量覆盖已删除，
// 留一条回归锁防止以后又把隐藏 override 加回来。
func TestEnvPortIsIgnored(t *testing.T) {
	t.Setenv("AGNES_PROXY_PORT", "9999")
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != 8787 {
		t.Errorf("端口不应再被环境变量覆盖，期望默认 8787，实际 %d", c.Port)
	}
}

func TestPricingAndRPMTablesMatchOfficial(t *testing.T) {
	c := Default()
	for _, tier := range []string{"720P", "1080P", "1K", "2K"} {
		if _, ok := c.Pricing.VideoPerSecondCNY[tier]; !ok {
			t.Errorf("缺视频档位单价 %s（FR-8.6 估算依赖它）", tier)
		}
	}
	if c.Pricing.VideoPerSecondCNY["720P"] != 0.15 || c.Pricing.VideoPerSecondCNY["2K"] != 0.35 {
		t.Errorf("单价与官方不符: %+v", c.Pricing.VideoPerSecondCNY)
	}
	if c.Pricing.VideoFlash720pCNY != 0 {
		t.Error("Flash 现价 0（限时免费），不得写原价")
	}
	if c.Pricing.Source == "" {
		t.Error("单价必须带来源标注（判据分层）")
	}
	for _, tier := range []string{"1K", "2K", "3K", "4K"} {
		if _, ok := c.Pricing.ImagePer1kCNY[tier]; !ok {
			t.Errorf("缺图片档位单价 %s", tier)
		}
	}
	ap := c.RPMKnown.AgentPlan
	// 表驱动静态锁死：档位集合与四个套餐列必须齐（wild-work「注册表漏项」教训的扩展）
	for _, k := range []string{"text", "img_1k", "img_2k", "img_3k_4k", "video"} {
		got, ok := ap[k]
		if !ok {
			t.Fatalf("RPM 表缺 %s —— 面板会显示空白或假数", k)
		}
		if len(got) != 4 {
			t.Errorf("%s 应有 4 个套餐档，得 %v", k, got)
		}
	}
	if v := ap["video"]; v[0] != 2 || v[3] != 5 {
		t.Errorf("视频 RPM 必须 [2,2,3,5]，得 %v", v)
	}
	if v := ap["img_3k_4k"]; v[0] != 1 || v[3] != 2 {
		t.Errorf("3K/4K RPM 必须 [1,1,1,2]，得 %v", v)
	}
	if c.RPMKnown.Free != nil {
		t.Error("免费档 RPM 必须为 null（官方「动态调整」，不许内置假数 FR-8.8）")
	}
	b, _ := json.Marshal(c.RPMKnown)
	var back RPMKnown
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.AgentPlan["video"]) != 4 {
		t.Errorf("序列化后 RPM 丢了: %s", b)
	}
}

// FR-8.11（m05053）：官方现价 ¥0 时面板要说「已白嫖」，默认即免费，能被 config.json 显式关掉。
func TestPricingFreeDefault(t *testing.T) {
	c := Default()
	if !c.PricingFree() {
		t.Error("默认应为限时免费（官方 2026-10-30 现价 ¥0）")
	}
	off := false
	c.Pricing.FreeNow = &off
	if c.PricingFree() {
		t.Error("显式写 false 后不该再算免费")
	}
	c.Pricing.FreeNow = nil
	if !c.PricingFree() {
		t.Error("nil 应视为免费（缺少字段按默认口径）")
	}
}
