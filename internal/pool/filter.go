// 每 key 调用过滤（FR-3.16）。
//
// 这是 healthyLocked 的第四个判据（前三个：禁用/标死/冷却），语义与它们不同：
// 冷却是「上游说这把号现在不行」，过滤是「用户说这把号不干这个活」。所以它
// 绝不进 Penalize、不写 Reason、不进失败日志——配置意图不是故障，面板上
// 也不该出现一行红字。唯一对外的痕迹是全池被过滤后的 502 文案（proxy 层拼）。
package pool

import "strings"

// Filter 是一把 key 的调用过滤配置（FR-3.16）。
// 两个零值 = 不禁：空 map 等价「全类别放行 / 无黑名单」。
type Filter struct {
	// ClassesDisabled 被禁的调用类别（chat/images/video）。
	ClassesDisabled map[Class]bool
	// BlockedModels 被禁的模型名。**精确匹配**（FR-3.16 验收：
	// agnes-2.0-pro 不得匹配 agnes-2.0-pro-v2）。
	BlockedModels map[string]bool
}

// empty 报告这份过滤是否什么都不禁（等价无配置，选号零开销路径）。
func (f Filter) empty() bool {
	return len(f.ClassesDisabled) == 0 && len(f.BlockedModels) == 0
}

// blocks 回答「这份过滤挡不挡这次（类别, 模型) 调用」。
// 类别禁 → 整类挡；类别开但模型在黑名单 → 该模型挡。
func (f Filter) blocks(c Class, model string) bool {
	if f.ClassesDisabled[c] {
		return true
	}
	return model != "" && f.BlockedModels[model]
}

// NewFilter 从稀疏形式（类别名列表 + 模型名列表）构造，供 config/admin 层
// 转换用。未知名直接忽略（面板只发合法值；手改配置写错类别名不拦启动）。
func NewFilter(classes, models []string) Filter {
	var f Filter
	if len(classes) > 0 {
		f.ClassesDisabled = make(map[Class]bool, len(classes))
		for _, c := range classes {
			if cc, ok := ValidClass(c); ok {
				f.ClassesDisabled[cc] = true
			}
		}
	}
	if len(models) > 0 {
		f.BlockedModels = make(map[string]bool, len(models))
		for _, m := range models {
			if m = strings.TrimSpace(m); m != "" {
				f.BlockedModels[m] = true
			}
		}
	}
	return f
}

// SetFilter 设置一把 key 的过滤（FR-3.16）。空过滤 = 清除条目，
// 恢复「无配置」态（不留下空 map 的僵尸条目）。
func (p *Pool) SetFilter(id string, f Filter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.keys[id]
	if k == nil {
		return
	}
	if f.empty() {
		k.clearFilter()
		return
	}
	k.setFilter(f)
}

// FilterOf 回一把 key 的过滤（面板回显）。ok=false = 没配置。
func (p *Pool) FilterOf(id string) (Filter, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	k := p.keys[id]
	if k == nil || k.Filter == nil {
		return Filter{}, false
	}
	f, ok := k.Filter[id]
	return f, ok
}

// SetFilters 整体替换过滤表（reload 后从 config 装配用；nil/空 = 清空）。
func (p *Pool) SetFilters(fs map[string]Filter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, k := range p.keys {
		k.Filter = nil
	}
	for id, f := range fs {
		k := p.keys[id]
		if k == nil || f.empty() {
			continue
		}
		k.setFilter(f)
	}
}

// filterOfLocked 取一把 key 已存的过滤（调用方持锁）。键就是 k.ID——map 挂在
// Key 上、键再存一次 id 是为了 SetFilters 整表装配时不做二次查找。
func filterOfLocked(k *Key) (Filter, bool) {
	if k.Filter == nil {
		return Filter{}, false
	}
	f, ok := k.Filter[k.ID]
	return f, ok
}
