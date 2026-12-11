// Package trayico 在内存里生成 Windows 托盘/菜单图标（FR-11.11 零图标资产、D-18）。
//
// 手工 ICO 的唯一硬教训（真机踩过）：**ICONDIRENTRY 前四字段各占 1 字节**
// （bWidth/bHeight/bColorCount/bReserved），之后才是 wPlanes/wBitCount（WORD）与
// dwBytesInRes/dwImageOffset（DWORD），条目合计恰好 16 字节。用 uint16 写前四字段会让
// 条目变 18 字节、偏移指到头部中段，`LoadImage` 返回 NULL 且 **GetLastError 未复位**，
// 库只报 `unable to set icon: The operation completed successfully.`（极易误读成成功）。
// 256px 的宽高写成 0（ICO 规范：0 表示 256）。
package trayico

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"

	"golang.org/x/image/draw"
)

// MaxSize 是 ICO 单条目支持的最大边长。
const MaxSize = 256

// PNG 把单个 RGBA 编成 PNG 载荷（ICO 允许 PNG 压缩条目，Win Vista+ 支持，实测可加载）。
func PNG(px *image.RGBA) ([]byte, error) {
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&buf, px); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

type entry struct {
	width, height byte
	payload       []byte
}

// ICO 把若干 RGBA 打成一个多尺寸 .ico 字节流（尺寸顺序由调用方给）。
func ICO(imgs ...*image.RGBA) ([]byte, error) {
	if len(imgs) == 0 {
		return nil, fmt.Errorf("trayico: 至少需要一个尺寸")
	}
	entries := make([]entry, 0, len(imgs))
	for _, px := range imgs {
		b, err := PNG(px)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry{width: sizeByte(px.Bounds().Dx()), height: sizeByte(px.Bounds().Dy()), payload: b})
	}
	var out bytes.Buffer
	le := binary.LittleEndian
	// ICONDIR：reserved(2)=0, type(2)=1, count(2)
	binary.Write(&out, le, uint16(0))
	binary.Write(&out, le, uint16(1))
	binary.Write(&out, le, uint16(len(entries)))
	offset := 6 + 16*len(entries)
	for _, e := range entries {
		out.WriteByte(e.width)                         // bWidth（256 记 0）
		out.WriteByte(e.height)                        // bHeight
		out.WriteByte(0)                               // bColorCount
		out.WriteByte(0)                               // bReserved
		binary.Write(&out, le, uint16(1))              // wPlanes
		binary.Write(&out, le, uint16(32))             // wBitCount
		binary.Write(&out, le, uint32(len(e.payload))) // dwBytesInRes
		binary.Write(&out, le, uint32(offset))         // dwImageOffset
		offset += len(e.payload)
	}
	for _, e := range entries {
		out.Write(e.payload)
	}
	return out.Bytes(), nil
}

// sizeByte 按 ICO 规范把 256 记成 0。
func sizeByte(n int) byte {
	if n <= 0 || n >= MaxSize {
		return 0
	}
	return byte(n)
}

// Resize 最近邻之外的平滑缩放（CatmullRom），用于生成 16/32/48/…/256 多档。
func Resize(px *image.RGBA, n int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, n, n))
	draw.CatmullRom.Scale(dst, dst.Bounds(), px, px.Bounds(), draw.Src, nil)
	return dst
}

// Solid 生成纯色底 + 中心字形占位的图标（无资产时的兜底，FR-11.11）。
func Solid(n int, bg, fg color.RGBA) *image.RGBA {
	px := image.NewRGBA(image.Rect(0, 0, n, n))
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			px.SetRGBA(x, y, bg)
		}
	}
	// 中心画一个菱形标记，保证任何尺寸下都不是「全空白」
	c := n / 2
	r := n / 4
	for y := -r; y <= r; y++ {
		w := r - abs(y)
		for x := -w; x <= w; x++ {
			if inBounds(n, c+x, c+y) {
				px.SetRGBA(c+x, c+y, fg)
			}
		}
	}
	return px
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func inBounds(n, x, y int) bool { return x >= 0 && y >= 0 && x < n && y < n }
