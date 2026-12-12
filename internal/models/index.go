// 站点模型索引（FR-15.8）：把「站 → 该站清单里的模型名」缓存成可 O(1) 查询的集合。
//
// 用途只有一个：选号时回答「这个模型在那个 key 所在的站存在吗」。两站清单互不相通
// （model清单实测各 9 / 5 个，见 CHANGELOG v1.27），把国际站独有的模型路由到国内站的
// key 上，上游只会回 get_channel_failed 之类的原文，用户看不懂也白花一次请求。
//
// 三条纪律：
//  1. **清单未知就放行**：没取过、取失败、刚装好还没点刷新，都不能把全池判死——
//     宁可让上游自己报错，也不能让代理在「没有数据」时假装知道答案。
//  2. **按站不按 key**：清单是账户级只读接口，同一站的号看到的是同一个集合；
//     按 key 存会让「新加的号还没问过」变成路由空洞。
//  3. **只增改不删**：某站被删光 key 也保留最后一次清单（历史仍然正确），
//     面板能显示、旧配置也不会因为一次 key 增删而临时失去约束。
package models

import (
	"strings"
	"sync"

	"agnesproxy/internal/keys"
)

// Index 是「站标签 → 模型名集合」的并发安全索引。
// nil 指针安全：没装配时 Has 一律返回「放行且未知」。
type Index struct {
	mu      sync.RWMutex
	byLabel map[string]map[string]bool
}

// NewIndex 建空索引。
func NewIndex() *Index {
	return &Index{byLabel: map[string]map[string]bool{}}
}

// Set 整站替换清单（成功取到或从落盘历史灌入时调用）。
func (x *Index) Set(label string, names []string) {
	if x == nil || label == "" {
		return
	}
	set := make(map[string]bool, len(names))
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			set[n] = true
		}
	}
	x.mu.Lock()
	x.byLabel[label] = set
	x.mu.Unlock()
}

// Has 回答「这个站的清单里有没有这个模型」。
// known=false 表示该站还没有任何清单（从未成功取过、也没落盘历史），
// 调用方必须放行；known=true 且 allowed=false 才是「确实没有」。
func (x *Index) Has(label, model string) (allowed, known bool) {
	if x == nil || model == "" {
		return true, false
	}
	x.mu.RLock()
	defer x.mu.RUnlock()
	set, ok := x.byLabel[label]
	if !ok || len(set) == 0 {
		return true, false
	}
	return set[model], true
}

// AllowsHost 是 pool 回调形态：按 key 的网关归站后再判。
// pool 只认识 host，站标签的归口在 keys 包（国内站 / 国际站），这里做一次转换。
func (x *Index) AllowsHost(host, model string) (allowed, known bool) {
	return x.Has(keys.StationOf(host), model)
}

// Labels 回已有清单的站标签（面板/排障用；顺序不保证）。
func (x *Index) Labels() []string {
	if x == nil {
		return nil
	}
	x.mu.RLock()
	defer x.mu.RUnlock()
	out := make([]string, 0, len(x.byLabel))
	for label := range x.byLabel {
		out = append(out, label)
	}
	return out
}
