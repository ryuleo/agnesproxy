// Command genicon 生成打包与托盘用的图标产物：
//
//	internal/ui/static/icon.png   浏览器标签页图标（64×64）
//	internal/ui/tray.ico          托盘 + exe 图标（编译期 embed）
//	internal/ui/tray_warn.ico     「全部 key 不可用」警示态（FR-13.2）
//
// 存在意义：SRS FR-11.11 要求图标不得是运行时手拼字节 —— M0 实测字段宽度写错
// ⇒ LoadImage 返回 NULL 且 GetLastError 未复位，日志反而说
// "The operation completed successfully."，图标是空白。故图标一律在构建期生成、
// 编译期 embed，运行时只换整套字节（设计方案 §7.1.1 第 7 条 / ADR D-18）。
//
// 尺寸集合按 SM_CXSMICON（托盘 16）与 SM_CXICON（任务栏/资源管理器 32·48）给出，
// 缺 16 会触发 Windows 整体缩放导致发虚。
//
// 用法：go run ./cmd/genicon [-src icon.png] [-out internal/ui]
// 没有设计稿时用内置像素画兜底 —— 宁可图标丑，不可图标空白。
package main

import (
	"flag"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"

	"agnesproxy/internal/trayico"
)

// sizes 是多档 ICO 的边长集合。256 档在 ICO 条目里记 0（BYTE 溢出约定，
// 已由 internal/trayico 的测试锁死）。
var sizes = []int{16, 24, 32, 48, 256}

func main() {
	src := flag.String("src", "", "设计稿 PNG 路径（留空则用内置像素画兜底）")
	out := flag.String("out", "internal/ui", "输出目录（写 static/icon.png 与 *.ico）")
	flag.Parse()

	if err := run(*src, *out); err != nil {
		fmt.Fprintln(os.Stderr, "genicon:", err)
		os.Exit(1)
	}
}

func run(src, out string) error {
	var normal, warn *image.RGBA
	if src != "" {
		f, err := os.Open(src)
		if err != nil {
			return fmt.Errorf("读设计稿 %s: %w", src, err)
		}
		defer f.Close()
		img, err := png.Decode(f)
		if err != nil {
			return fmt.Errorf("解 %s: %w", src, err)
		}
		normal = toRGBA(img)
		// 警示态不重画设计稿，只把内置警示三角放到同尺寸后叠在最外层档位上：
		// 设计稿里没有「报警」语义，硬编一个比沿用普通图标诚实。
		warn = resizeTo(trayico.Warn(), normal)
	} else {
		fmt.Fprintln(os.Stderr, "genicon: 无设计稿，用内置像素画兜底")
		normal, warn = trayico.App(), trayico.Warn()
	}

	staticDir := filepath.Join(out, "static")
	if err := os.MkdirAll(staticDir, 0o755); err != nil {
		return err
	}
	pngBytes, err := trayico.PNG(trayico.Resize(normal, 64))
	if err != nil {
		return err
	}
	if err := writeFile(filepath.Join(staticDir, "icon.png"), pngBytes); err != nil {
		return err
	}
	for _, pair := range []struct {
		path string
		img  *image.RGBA
	}{
		{filepath.Join(out, "tray.ico"), normal},
		{filepath.Join(out, "tray_warn.ico"), warn},
	} {
		if err := genICO(pair.path, pair.img); err != nil {
			return fmt.Errorf("%s: %w", pair.path, err)
		}
	}
	return nil
}

func genICO(path string, base *image.RGBA) error {
	imgs := make([]*image.RGBA, 0, len(sizes))
	for _, n := range sizes {
		imgs = append(imgs, trayico.Resize(base, n))
	}
	b, err := trayico.ICO(imgs...)
	if err != nil {
		return err
	}
	return writeFile(path, b)
}

// resizeTo 把 src 缩放到 dst 的边长（保持 dst 的画布尺寸，用于叠加语义图元）。
func resizeTo(src *image.RGBA, dst image.Image) *image.RGBA {
	return trayico.Resize(src, dst.Bounds().Dx())
}

func writeFile(path string, b []byte) error {
	if err := os.WriteFile(path, b, 0o644); err != nil {
		return fmt.Errorf("写 %s: %w", path, err)
	}
	fmt.Printf("  %-34s %7d B\n", filepath.ToSlash(path), len(b))
	return nil
}

func toRGBA(img image.Image) *image.RGBA {
	if rgba, ok := img.(*image.RGBA); ok {
		return rgba
	}
	dst := image.NewRGBA(img.Bounds())
	for y := dst.Rect.Min.Y; y < dst.Rect.Max.Y; y++ {
		for x := dst.Rect.Min.X; x < dst.Rect.Max.X; x++ {
			dst.Set(x, y, img.At(x, y))
		}
	}
	return dst
}
