// 本文件把「key 池」翻成「每站一把优先号」的取数目标（FR-15）。
//
// 为什么不直接用 pool.Pick：Pick 会刷 LastUsed，等于「看一眼面板」就改动了
// 真实流量的轮换顺序（FR-7.4 里最难还原的一类现场）。这里只读健康态。
package models

import (
	"agnesproxy/internal/keys"
	"agnesproxy/internal/pool"
)

// KeyLister 是 keys.Pool 的最小视角（单测塞假实现用）。
type KeyLister interface {
	Keys() []keys.Key
}

// Health 是 pool.Pool 的最小视角。
type Health interface {
	Healthy(id string, ep pool.Endpoint, model string) bool
}

// HealthBypassFilter 是 FR-3.16 豁免后的最小视角：清单是账户级免费只读调用，
// 不看每 key 过滤——给某把号禁了 chat 类，也不能让面板清单少了它那个站
// （那把号多半正是这个站唯一的 key）。调用方传 pool.Pool 即可（它实现了两接口）。
type HealthBypassFilter interface {
	HealthyBypassFilter(id string, ep pool.Endpoint, model string) bool
}

// Targets 按站分组，每站挑一把优先号。站内挑选次序：
//
//	a) 未停用且健康 —— 直接用；
//	b) 未停用但在冷却 —— 仍拿第一把去问。用户要点刷新看到的是「上游自己怎么说的」
//	   （401/429/额度），不是代理的猜测；清单是免费只读接口，问一次不计费；
//	c) 该站只剩停用的号 —— 不发请求，回空 Secret 让调用方显示「没有可用 key」。
//	   停用的号是用户主动注释掉的，替他偷偷复活去打上游是最容易被骂的行为。
//
// 健康判据走 EPChat：/v1/models 是文本类轻请求，和 chat 同通道最贴近实际；
// images / video_create 的端点级冷却不该挡住「看清单」这件事。
// **不看每 key 过滤**（FR-3.16 豁免）：h 满足 HealthBypassFilter 时走旁路判据
// （真 pool.Pool 都满足），只测假实现（旧单测）时回落到带过滤的 Healthy。
func Targets(kp KeyLister, h Health) []Target {
	var order []string
	byStation := map[string][]keys.Key{}
	if kp == nil {
		return nil
	}
	for _, k := range kp.Keys() {
		st := keys.StationOf(k.Host)
		if _, seen := byStation[st]; !seen {
			order = append(order, st)
		}
		byStation[st] = append(byStation[st], k)
	}
	out := make([]Target, 0, len(order))
	for _, st := range order {
		var live, cooled []keys.Key
		hb, canBypass := h.(HealthBypassFilter)
		for _, k := range byStation[st] {
			if k.Disabled {
				continue
			}
			ok := false
			switch {
			case h == nil:
				ok = true
			case canBypass:
				ok = hb.HealthyBypassFilter(k.ID, pool.EPChat, "")
			default:
				ok = h.Healthy(k.ID, pool.EPChat, "")
			}
			if ok {
				live = append(live, k)
			} else {
				cooled = append(cooled, k)
			}
		}
		pick := append(live, cooled...) // live 空时退到 cooled
		if len(pick) == 0 {
			out = append(out, Target{Label: st})
			continue
		}
		k := pick[0]
		out = append(out, Target{Label: st, Host: k.Host, KeyID: k.ID, Secret: k.Secret})
	}
	return out
}
