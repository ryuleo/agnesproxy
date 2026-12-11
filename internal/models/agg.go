// 本文件是 models 的「短 TTL 缓存」层（FR-15）。
//
// 为什么要有缓存这一层：面板每 3s 轮一次 /status。若「模型列表」也跟着打上游，
// 等于凭空加一路 RPM —— 官方视频类 RPM 只有 2~5/min，白送的流量不该冒这个险。
// 手动刷新点一下带 fresh=true 绕开缓存即可。
//
// 缓存键是「站标签 + 用的是哪把号」的指纹：用户加了一把新站的 key、或者
// 首选号进了冷却，指纹变了，那一站自动重取；另一站不陪绑。
package models

import (
	"context"
	"sync"
	"time"
)

// CacheTTL 是自动刷新窗口。
const CacheTTL = 60 * time.Second

type entry struct {
	st  Station
	at  time.Time
	sig string // 站 + 选中的 key id
}

// preloadSig 标记「这条缓存来自落盘历史」：真实取数的 sig 是 "label|keyID"，
// 永远含 "|"，所以这个哨兵值不会和真取数混流——历史只在首屏兜底，
// 一旦真取数成功就被正常 sig 覆盖（包括 fresh 重取失败后回退，见下）。
const preloadSig = "@preloaded"

// entryList 把模型名列表变回 Entry 形态（历史只存名字，OwnedBy 不留）。
func entryList(names []string) []Entry {
	out := make([]Entry, 0, len(names))
	for _, n := range names {
		out = append(out, Entry{ID: n})
	}
	return out
}

// Aggregator 按站缓存上游模型清单。
type Aggregator struct {
	mu sync.Mutex
	by map[string]entry
	// OnPersist 在某站**成功**取到清单后回调（FR-15.7）：调用方落盘 state.json
	// 的 models_catalog。nil = 不落盘（旧装配/单测）。失败不回调——失败没有
	// 「历史」可写，面板那列显示的是上一次成功的历史 + 本次失败原文。
	OnPersist func(label string, models []string, at time.Time)
	// Preload 把落盘的历史灌回内存缓存（FR-15.7 启动预载）：label → (models, at)。
	// 返回 true 的站下次 Get(fresh=false) 直接复用，不再问上游。nil = 无历史。
	Preload func() map[string]struct {
		Models    []string
		FetchedAt time.Time
	}
	preloaded bool
}

// NewAggregator 建缓存。
func NewAggregator() *Aggregator { return &Aggregator{by: map[string]entry{}} }

// Get 取全部站清单。targets 由调用方按站构造（每站一把优先号）。
//
// fresh=true ⇒ 全部重取；否则命中未过期且指纹没变的站直接复用。
// 并发：各站并行问，互不阻塞（一个站挂了不拖慢另一个站的清单）。
func (a *Aggregator) Get(ctx context.Context, targets []Target, do DoFunc, fresh bool) []Station {
	out := make([]Station, len(targets))
	need := make([]int, 0, len(targets))
	now := time.Now()

	a.mu.Lock()
	// 启动预载（FR-15.7）：第一次 Get 时把落盘历史灌进来，断网首屏也能出历史。
	if !a.preloaded && a.Preload != nil {
		if hist := a.Preload(); hist != nil {
			for label, e := range hist {
				if _, alive := a.by[label]; alive {
					continue
				}
				a.by[label] = entry{st: Station{Label: label, Entries: entryList(e.Models)},
					at: e.FetchedAt, sig: preloadSig}
			}
		}
		a.preloaded = true
	}
	for i, t := range targets {
		sig := t.Label + "|" + t.KeyID
		if e, ok := a.by[t.Label]; ok && !fresh && e.sig == sig && now.Sub(e.at) < CacheTTL {
			out[i] = e.st
			continue
		}
		need = append(need, i)
	}
	a.mu.Unlock()

	var wg sync.WaitGroup
	for _, i := range need {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			t := targets[i]
			var st Station
			if t.Host == "" || t.Secret == "" {
				st = Station{Label: t.Label, Error: "该站没有可用的 key（全停用，或没配这站的号）"}
			} else {
				st = Fetch(ctx, t, do)
			}
			out[i] = st
			a.mu.Lock()
			a.by[t.Label] = entry{st: st, at: now, sig: t.Label + "|" + t.KeyID}
			a.mu.Unlock()
			// FR-15.7：成功即回调落盘（失败不回调，历史只记成功）。
			if st.Error == "" && len(st.Entries) > 0 && a.OnPersist != nil {
				names := make([]string, 0, len(st.Entries))
				for _, e := range st.Entries {
					names = append(names, e.ID)
				}
				a.OnPersist(t.Label, names, now)
			}
		}(i)
	}
	wg.Wait()
	return out
}

// Drop 清空缓存（reload / key 增删改之后调用，免得面板看到 60s 前的旧清单）。
func (a *Aggregator) Drop() {
	a.mu.Lock()
	a.by = map[string]entry{}
	a.mu.Unlock()
}
