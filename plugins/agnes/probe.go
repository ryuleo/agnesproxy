//go:build agnes

// 标死 key 的后台探活自愈（FR-6.6 转正，方案 C，用户 2026-11-13）。
//
// 背景：上游一次抖动的 401（实测：14:03 建单 200，14:05 同通道 401「无效的令牌」，
// 90 秒后恢复）就会把号标死，而 FR-6.6 的探活机制（ProbeDue/MarkProbe）此前
// 只有定义没有循环接线——标死后必须人工点「立即复活」。本循环把它补上：
//
//	标死 → base 5min 起指数退避（封顶 60min）→ 到点拿它打一次 GET /v1/models
//	（免费账户级端点，不计费）→ 200 即 ClearPenalty 自愈；非 200/失败 → MarkProbe
//	推后下次窗口。真过期的 key 会保持 dead 且退避到 60min 一次，探活成本可忽略。
//
// 纪律：
//   - 探活必须走 HealthyBypassFilter（豁免三，FR-3.16）——过滤掉的号也要能自愈；
//   - 单飞 goroutine 串行扫表（与代轮询同款），每轮间隔 30s，迭代 recover；
//   - 请求超时 15s，走 transport.Chat 客户端（与模型清单同路）。
package agnes

import (
	"context"
	"log"
	"net/http"
	"time"
)

const (
	// probeBase 首次探活等待：标死后先给上游 5 分钟「抖动恢复」的余量——
	// 太短的话，上游风控没解除，白打一次 401 还多一条退避记录。
	probeBase = 5 * time.Minute
	// probeMax 封顶：真过期的 key 一小时碰一次上游，成本可忽略。
	probeMax = 60 * time.Minute
	// probeEvery 扫描节拍：每 30s 醒来看一眼有没有到窗口的 dead 号。
	probeEvery = 30 * time.Second
	// probeTimeout 单次探活请求预算。
	probeTimeout = 15 * time.Second
)

// StartProbeLoop 启动探活循环（PersistLoop 同款生命周期：壳停机即退）。
func (rt *runtime) StartProbeLoop() {
	go func() {
		tick := time.NewTicker(probeEvery)
		defer tick.Stop()
		for {
			select {
			case <-rt.stopped:
				return
			case <-tick.C:
				rt.probeSweep()
			}
		}
	}()
}

// probeSweep 扫一遍池里到窗口的 dead 号，逐个探活。单飞串行：探活是分钟级
// 低频动作，串行足够；并发打上游反而像攻击。
func (rt *runtime) probeSweep() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[探活] sweep 迭代 panic（已隔离）: %v", r)
		}
	}()
	for _, k := range rt.kp.Keys() {
		if !rt.pl.ProbeDue(k.ID, probeBase, probeMax) {
			continue
		}
		ok := rt.probeOnce(k.ID)
		rt.pl.MarkProbe(k.ID) // 成败都推后窗口（成功走 ClearPenalty 归零，见下）
		if ok {
			// ClearPenalty 归零 ProbeCount/DeadAt 并回 StateOK（探活成功的
			// 唯一出口；手动禁用不受影响——它不是 dead）。
			rt.pl.ClearPenalty(k.ID)
			log.Printf("[探活] %s 自愈成功（上游已恢复认这把号），重新入池", shortID(k.ID))
		} else {
			log.Printf("[探活] %s 仍未恢复，下次窗口已按退避推后", shortID(k.ID))
		}
	}
}

// probeOnce 拿这把 key 打一次 GET /v1/models（免费、账户级；也是黑名单数据源
// 同款通道）。200 = 上游认它。网络错误/非 200 = 仍未恢复。
func (rt *runtime) probeOnce(id string) bool {
	secret, ok := rt.kp.Secret(id)
	if !ok || secret == "" {
		return false
	}
	host := rt.hostOf(id)
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"/v1/models", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := rt.doUpstream(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// shortID 日志里 id 缩到 8 位（与面板 shortId 同口径）。
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8] + "…"
	}
	return id
}
