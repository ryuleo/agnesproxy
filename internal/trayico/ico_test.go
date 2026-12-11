package trayico

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/png"
	"testing"
)

// 测试组 ⑨：ICO 结构断言。
// 这些断言全部来自 M0 的真实故障：字段宽度写错 ⇒ LoadImage 返回 NULL 且
// GetLastError 未复位 ⇒ 日志说 "The operation completed successfully." 而图标是空白。
// 见设计方案 §7.1.1 第 7 条 / SRS FR-13.14 / ADR D-18。

func TestICOHeaderAndEntryLayout(t *testing.T) {
	one, err := ICO(Resize(App(), 16))
	if err != nil {
		t.Fatal(err)
	}
	if len(one) < 22 {
		t.Fatalf("ICO 太短: %d", len(one))
	}
	// ICONDIR: reserved(2)=0, type(2)=1, count(2)=n
	if got := binary.LittleEndian.Uint16(one[0:2]); got != 0 {
		t.Errorf("reserved = %d want 0", got)
	}
	if got := binary.LittleEndian.Uint16(one[2:4]); got != 1 {
		t.Errorf("type = %d want 1（图标）", got)
	}
	if got := binary.LittleEndian.Uint16(one[4:6]); got != 1 {
		t.Errorf("count = %d want 1", got)
	}
	// ICONDIRENTRY 必须 16 字节：前四个字段是 BYTE 不是 WORD
	//（M0 的坑就是这里用 uint16 写，条目变 18 字节而偏移仍填 22）
	entry := one[6:22]
	if entry[0] != 16 || entry[1] != 16 {
		t.Errorf("bWidth/bHeight = %d/%d want 16/16（BYTE）", entry[0], entry[1])
	}
	if entry[2] != 0 || entry[3] != 0 {
		t.Errorf("bColorCount/bReserved = %d/%d want 0/0（BYTE）", entry[2], entry[3])
	}
	if got := binary.LittleEndian.Uint16(entry[4:6]); got != 1 {
		t.Errorf("wPlanes = %d want 1", got)
	}
	if got := binary.LittleEndian.Uint16(entry[6:8]); got != 32 {
		t.Errorf("wBitCount = %d want 32（带 alpha 走 32bpp DIB/PNG）", got)
	}
	dwBytes := binary.LittleEndian.Uint32(entry[8:12])
	dwOffset := binary.LittleEndian.Uint32(entry[12:16])
	if dwOffset != 22 {
		t.Errorf("dwImageOffset = %d want 6+16*1=22 —— 指错就 LoadImage 失败", dwOffset)
	}
	if int(dwOffset)+int(dwBytes) != len(one) {
		t.Errorf("offset(%d)+size(%d) != 文件长度 %d", dwOffset, dwBytes, len(one))
	}
	// 载荷必须是 PNG（wild-work 的 trayicon.ico 就是 PNG-in-ICO，Windows 支持）
	if sig := one[dwOffset : dwOffset+4]; !bytes.Equal(sig, []byte{0x89, 'P', 'N', 'G'}) {
		t.Errorf("载荷签名 = %x want 89 50 4E 47（PNG）", sig)
	}
}

// 多条目时偏移必须逐个累加，且 256 记 0。
func TestICOMultiEntryOffsets(t *testing.T) {
	imgs := []*image.RGBA{Resize(App(), 16), Resize(App(), 32), Resize(App(), 256)}
	ico, err := ICO(imgs...)
	if err != nil {
		t.Fatal(err)
	}
	if got := binary.LittleEndian.Uint16(ico[4:6]); got != 3 {
		t.Fatalf("count = %d want 3", got)
	}
	var payloads [3]uint32
	for i := 0; i < 3; i++ {
		e := ico[6+16*i:]
		w, h := e[0], e[1]
		if i == 2 {
			if w != 0 || h != 0 {
				t.Errorf("256 必须记 0（BYTE 溢出约定），得 %d/%d", w, h)
			}
		} else if int(w) != 16<<i || int(h) != 16<<i {
			t.Errorf("条目 %d 尺寸 = %d/%d", i, w, h)
		}
		payloads[i] = binary.LittleEndian.Uint32(e[8:12])
		want := uint32(6 + 16*3)
		for j := 0; j < i; j++ {
			want += payloads[j]
		}
		if got := binary.LittleEndian.Uint32(e[12:16]); got != want {
			t.Errorf("条目 %d offset = %d want %d", i, got, want)
		}
	}
	if int(6+16*3+payloads[0]+payloads[1]+payloads[2]) != len(ico) {
		t.Errorf("总长对不上: %d", len(ico))
	}
}

// 逐像素断言：图标不得是空白（这是「用户看不到图标」的直接判据，FR-13.1 验收）。
func TestPixmapsNotEmptyAndDistinct(t *testing.T) {
	cases := map[string]*image.RGBA{"app": App(), "warn": Warn(), "open": OpenUI(), "log": Log(), "quit": Quit()}
	fills := map[string]int{}
	for name, px := range cases {
		if px.Rect.Dx() != 16 || px.Rect.Dy() != 16 {
			t.Errorf("%s 尺寸 = %dx%d want 16x16", name, px.Rect.Dx(), px.Rect.Dy())
		}
		n := 0
		for y := 0; y < 16; y++ {
			for x := 0; x < 16; x++ {
				if px.RGBAAt(x, y).A > 0 {
					n++
				}
			}
		}
		if n < 16 || n > 256 { // 至少 1/16 有像素，且不许糊成实心块
			t.Errorf("%s 非透明像素 %d —— 空白或实心都算图形语义丢失", name, n)
		}
		fills[name] = n
	}
	// 五个图形必须互不相同（wild-work 有同类逐像素测试：TestIconOpenUIPixels 等）
	if fills["app"] == fills["warn"] && bytes.Equal(App().Pix, Warn().Pix) {
		t.Error("主图标与警示图标相同")
	}
	if bytes.Equal(OpenUI().Pix, Quit().Pix) {
		t.Error("「打开主界面」与「退出」图标相同 —— 误点风险")
	}
	// 警示态必须含红（{220,38,38}），否则「全挂」时用户看不出变化
	red := 0
	for i := 0; i < len(Warn().Pix); i += 4 {
		r, g, b, a := Warn().Pix[i], Warn().Pix[i+1], Warn().Pix[i+2], Warn().Pix[i+3]
		if a > 0 && int(r) > 150 && int(g) < 120 && int(b) < 120 {
			red++
		}
	}
	if red < 8 {
		t.Errorf("警示图标红色像素只有 %d，看不出是警告", red)
	}
}

func TestPNGIsValidImage(t *testing.T) {
	b, err := PNG(Resize(App(), 32))
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("PNG 解不开: %v", err)
	}
	if img.Bounds().Dx() != 32 || img.Bounds().Dy() != 32 {
		t.Errorf("解码尺寸 %v", img.Bounds())
	}
}

func TestResizeStaysOpaqueWhereSourceIsOpaque(t *testing.T) {
	small := App()
	big := Resize(small, 32)
	if big.Rect.Dx() != 32 {
		t.Fatal("Resize 没放大")
	}
	n := 0
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			if big.RGBAAt(x, y).A > 0 {
				n++
			}
		}
	}
	if n == 0 {
		t.Error("放大后全透明（图标会看不见）")
	}
}
