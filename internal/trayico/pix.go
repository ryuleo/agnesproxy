// pix.go —— 16×16 像素画（托盘主图标两态 + 菜单三项）。
//
// 为什么手绘像素而不是 emoji / 外部 PNG（wild-work systray.go:37-52 的理由，我们完全沿用）：
//   - Win32 菜单文本走 GDI 渲染，不支持 COLR 彩色字体 ⇒ emoji 只画成黑色轮廓还可能出豆腐块；
//   - 外部 PNG 违背 FR-11.11「零图标资产」；
//   - 像素画零依赖、跨 DPI 一致，且可以逐像素写单测锁语义（测试 ⑨）。
package trayico

import (
	"image"
	"image/color"
)

// 格子画：每行 16 字符，'.' = 透明，其他字符查 palette。
type grid struct {
	rows    []string
	palette map[rune]color.RGBA
}

var (
	blueOpen  = color.RGBA{37, 99, 235, 255}   // colOpen（与 wild-work 同色系）
	redQuit   = color.RGBA{220, 38, 38, 255}   // colQuit
	amberWarn = color.RGBA{217, 119, 6, 255}   // 警示琥珀
	grayDoc   = color.RGBA{107, 114, 128, 255} // 文档灰
	white     = color.RGBA{255, 255, 255, 255}
)

var appGrid = grid{
	rows: []string{
		"................",
		"....bbbbbbbb....",
		"...bbbbbbbbbb...",
		"..bbbbbbbbbbbb..",
		"..bbbwwwwwwbbb..",
		"..bbww.ww.wwbb..",
		"..bbww.ww.wwbb..",
		"..bbwwwwwwwwbb..",
		"..bbww.ww.wwbb..",
		"..bbww.ww.wwbb..",
		"..bbwwwwwwwwbb..",
		"..bbbwwwwwwbbb..",
		"..bbbbbbbbbbbb..",
		"...bbbbbbbbbb...",
		"....bbbbbbbb....",
		"................",
	},
	palette: map[rune]color.RGBA{'b': blueOpen, 'w': white},
}

var warnGrid = grid{
	rows: []string{
		"................",
		"....aaaaaaaa....",
		"...aaaaaaaaaa...",
		"..aaaaaaaaaaaa..",
		"..aaaawwwwaaaa..",
		"..aaawwwwawwaa..",
		"..aawwwaaawwaa..",
		"..aawwaaaawwaa..",
		"..aawwaaaawwaa..",
		"..aawwaaaawwaa..",
		"..aaawwaaawwaa..",
		"..aaawwwwwwaaa..",
		"..aaaaaaaaaaaa..",
		"...aaaaaaaaaa...",
		"....aaaaaaaa....",
		"................",
	},
	palette: map[rune]color.RGBA{'a': amberWarn, 'w': white},
}

var openGrid = grid{
	rows: []string{
		"................",
		"................",
		"..oooooooooo....",
		".oooooooooooo...",
		".oo........oo...",
		".o..wwwwww..oo..",
		".o..wwwwww...o..",
		".o..wwwwww...o..",
		".o..wwwwww...o..",
		".o..wwwwww...o..",
		".o..wwwwww..oo..",
		".oo........oo...",
		".oooooooooooo...",
		"..oooooooooo....",
		"................",
		"................",
	},
	palette: map[rune]color.RGBA{'o': blueOpen, 'w': white},
}

var logGrid = grid{
	rows: []string{
		"................",
		"..dddddddddd....",
		"..dwwwwwwwwd....",
		"..dwllllllwd....",
		"..dwwwwwwwwd....",
		"..dwllllllwd....",
		"..dwwwwwwwwd....",
		"..dwllllllwd....",
		"..dwwwwwwwwd....",
		"..dwllllllwd....",
		"..dwwwwwwwwd....",
		"..dwllllllwd....",
		"..dddddddddd....",
		"................",
		"................",
		"................",
	},
	palette: map[rune]color.RGBA{'d': grayDoc, 'w': white, 'l': grayDoc},
}

var quitGrid = grid{
	rows: []string{
		"................",
		"................",
		".....rr..rr.....",
		"....rrr..rrr....",
		"....rrr..rrr....",
		".....rrrrrr.....",
		"......rrrr......",
		".......rr.......",
		".......rr.......",
		"......rrrr......",
		".....rrrrrr.....",
		"....rrrrrrrr....",
		"...rrrrrrrrrr...",
		"................",
		"................",
		"................",
	},
	palette: map[rune]color.RGBA{'r': redQuit},
}

// fromGrid 把格子画转成 RGBA（16×16）。
func fromGrid(g grid) *image.RGBA {
	n := 16
	px := image.NewRGBA(image.Rect(0, 0, n, n))
	for y, row := range g.rows {
		for x, r := range row {
			if r == '.' { /* 透明 */
				continue
			}
			c, ok := g.palette[r]
			if !ok {
				continue
			}
			px.SetRGBA(x, y, c)
		}
	}
	return px
}

// App / Warn / OpenUI / Log / Quit 返回 16×16 像素画。
func App() *image.RGBA    { return fromGrid(appGrid) }
func Warn() *image.RGBA   { return fromGrid(warnGrid) }
func OpenUI() *image.RGBA { return fromGrid(openGrid) }
func Log() *image.RGBA    { return fromGrid(logGrid) }
func Quit() *image.RGBA   { return fromGrid(quitGrid) }
