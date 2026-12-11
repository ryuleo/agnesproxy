// 每 key 时段禁用（FR-3.17）。
//
// 与 filter.go（FR-3.16 调用过滤）是姊妹维度，语义差在**时间性**：
// 过滤是「这把号永远不干这个活」，时段禁用是「这把号这个时段不干这个活」。
// 所以判据是**现算**的时间窗——healthyLocked 拿到 now 即判，不写状态、
// 不起定时器、不落任何盘：电脑睡眠唤醒、改系统时间、进程半夜重启，都
// 不会「错过边界」，每次选号都是当下的真实答案，天然自愈。
//
// 与过滤同款纪律（FR-3.16 先例）：配置意图不是故障——不进 Penalize、
// 不写 Reason、不进失败日志；窗口内被挡的号也不冷却，出窗即满血。
package pool

import (
	"errors"
	"strings"
	"time"
)

// Schedule 是一把 key 的时段禁用窗口（FR-3.17）。
// 两个零值时刻 = 未启用（等价无配置，选号零开销路径）。
// Start/End 为本地时间；Start 在 End 之后（含相等）= 跨零点窗口。
type Schedule struct {
	// Start 窗口开始的本地时刻（当天内的分/秒；日期位无意义）。
	Start time.Time
	// End 窗口结束的本地时刻（不含：now == End 时已出窗）。
	End time.Time
	// ClassesDisabled 窗口内被禁的调用类别（chat/images/video）。
	ClassesDisabled map[Class]bool
}

// empty 报告这份时段配置是否什么都不禁（等价无配置）。
func (s Schedule) empty() bool {
	return len(s.ClassesDisabled) == 0
}

// inWindow 报告 now 是否落在 [Start, End) 内（本地时区）。
// 只比较当天内的分/秒（日期位归零），Start <= End = 当天内窗口；
// Start > End = 跨零点（如 00:00–08:00 语义上实为「End 之前或 Start 之后」）。
// Start == End 视为未启用（零长度窗口挡不住任何时刻）。
func (s Schedule) inWindow(now time.Time) bool {
	if s.Start.IsZero() || s.End.IsZero() {
		return false
	}
	cur := minutesOfDay(now)
	start, end := minutesOfDay(s.Start), minutesOfDay(s.End)
	if start == end {
		return false
	}
	if start < end {
		return cur >= start && cur < end
	}
	// 跨零点：窗口 = [start, 24h) ∪ [0, end)
	return cur >= start || cur < end
}

// blocks 报告这份时段配置在 now 时刻挡不挡（类别) 调用。
// 窗口外一律放行——「配置了但还没到点」不是「禁用中」。
func (s Schedule) blocks(now time.Time, c Class) bool {
	if !s.inWindow(now) {
		return false
	}
	return s.ClassesDisabled[c]
}

// minutesOfDay 归零日期位，只留当天内的分钟数（本地时区）。
func minutesOfDay(t time.Time) int {
	t = t.Local()
	return t.Hour()*60 + t.Minute()
}

// NewSchedule 从稀疏形式（"HH:MM" 起止 + 类别名列表）构造，供 runtime 从
// config 装配用。未知名直接忽略（面板只发合法值；手改配置写错类别名不拦启动）。
// 时刻解析失败返回错误（runtime 留痕跳过整条）；空起止 = 未启用（零值 Schedule）。
// v0.2.69 兜底：0.2.67 撤面板类开关后「配时段 = 禁视频」是全部语义——
// 起止齐全但 classes 为空的配置（0.2.68 实测有真实存档：面板草稿漏带
// classes 导致 PATCH 落盘了 {start,end} 无类别）按 video 兜底，让已存的
// 死配置原地复活；classes 显式给了就尊重（API 可配任意类别组合）。
func NewSchedule(start, end string, classes []string) (Schedule, error) {
	var s Schedule
	st := strings.TrimSpace(start)
	en := strings.TrimSpace(end)
	if st == "" && en == "" {
		return s, nil // 未启用：无条目语义（config 只存偏差）
	}
	if st == "" || en == "" {
		return s, errors.New("时段禁用需要 start 与 end 成对给出")
	}
	var err error
	if s.Start, err = parseHM(st); err != nil {
		return s, errors.New("start 无效: " + err.Error())
	}
	if s.End, err = parseHM(en); err != nil {
		return s, errors.New("end 无效: " + err.Error())
	}
	if len(classes) == 0 {
		classes = []string{string(ClassVideo)}
	}
	if len(classes) > 0 {
		s.ClassesDisabled = make(map[Class]bool, len(classes))
		for _, c := range classes {
			if cc, ok := ValidClass(c); ok {
				s.ClassesDisabled[cc] = true
			}
		}
	}
	return s, nil
}

// parseHM 解析 "HH:MM" 为本地时刻（日期位归零，只留当天内的分/秒）。
func parseHM(s string) (time.Time, error) {
	t, err := time.ParseInLocation("15:04", strings.TrimSpace(s), time.Local)
	if err != nil {
		return time.Time{}, errors.New("需要 HH:MM 格式")
	}
	return t, nil
}

// SetSchedule 设置一把 key 的时段禁用（FR-3.17）。空配置 = 清除条目，
// 恢复「无配置」态（不留下僵尸条目，与 SetFilter 同款）。
func (p *Pool) SetSchedule(id string, s Schedule) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.keys[id]
	if k == nil {
		return
	}
	if s.empty() {
		k.clearSchedule()
		return
	}
	k.setSchedule(s)
}

// ScheduleOf 回一把 key 的时段禁用（面板回显）。ok=false = 没配置。
func (p *Pool) ScheduleOf(id string) (Schedule, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	k := p.keys[id]
	if k == nil || k.Schedule == nil {
		return Schedule{}, false
	}
	s, ok := k.Schedule[k.ID]
	return s, ok
}

// SetSchedules 整体替换时段表（reload 后从 config 装配用；nil/空 = 清空）。
func (p *Pool) SetSchedules(ss map[string]Schedule) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, k := range p.keys {
		k.Schedule = nil
	}
	for id, s := range ss {
		k := p.keys[id]
		if k == nil || s.empty() {
			continue
		}
		k.setSchedule(s)
	}
}

// scheduleOfLocked 取一把 key 已存的时段配置（调用方持锁）。
// 键 = k.ID，与 Filter 同款（见 filter.go）。
func scheduleOfLocked(k *Key) (Schedule, bool) {
	if k.Schedule == nil {
		return Schedule{}, false
	}
	s, ok := k.Schedule[k.ID]
	return s, ok
}

// setSchedule / clearSchedule（调用方持锁）：条目只挂在 Schedule[k.ID] 一处。
func (k *Key) setSchedule(s Schedule) {
	if k.Schedule == nil {
		k.Schedule = map[string]Schedule{}
	}
	k.Schedule[k.ID] = s
}

func (k *Key) clearSchedule() {
	k.Schedule = nil
}
