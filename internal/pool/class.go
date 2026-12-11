package pool

// Class 是「排序列表」的维度（FR-3.13）。
//
// 用户要的是三套独立顺序：文本一套、图像一套、视频一套。
// 动机很实际：不同类型撞的是不同的限额（文本 60~500 RPM，图片 1K 档 60，
// 视频只有 2~5），把视频也压在「文本最优先的那把」上，一提交就 429；
// 分开排之后，可以让视频优先走另一把，各类型天然错开。
type Class string

const (
	ClassChat  Class = "chat"   // 文本（含 /v1/models 等兜底端点）
	ClassImage Class = "images" // 图像
	ClassVideo Class = "video"  // 视频（含创建与轮询）
)

// Classes 是三套列表的固定顺序，也是面板上的标签顺序。
func Classes() []Class { return []Class{ClassChat, ClassImage, ClassVideo} }

// ClassOf 把端点类映射到排序维度。
// 兜底端点（/v1/models、catch-all 的杂项）归到 chat：它们绝大多数是文本侧调用。
// Output 报告这个端点类是不是「产出型」：会建任务或出图、失败重打有重复扣费风险。
// 只有产出型端点的 5xx 才允许在同一请求内换号重打（FR-3.15）。
func (e Endpoint) Output() bool { return e == EPImages || e == EPVideoCreate }

func ClassOf(ep Endpoint) Class {
	switch ep {
	case EPImages:
		return ClassImage
	case EPVideoCreate, EPVideoPoll:
		return ClassVideo
	default:
		return ClassChat
	}
}

// ValidClass 校验面板/配置文件里传来的类别名。
func ValidClass(s string) (Class, bool) {
	switch Class(s) {
	case ClassChat, ClassImage, ClassVideo:
		return Class(s), true
	}
	return "", false
}

// ClassLabel 是给日志/错误提示用的中文名。
func ClassLabel(c Class) string {
	switch c {
	case ClassImage:
		return "图像"
	case ClassVideo:
		return "视频"
	default:
		return "文本"
	}
}
