package render

import (
	"image"
	"image/color"
	"testing"
)

func solidRGBA(w, h int, c color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i+0], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, 0xff
	}
	return img
}

func TestConvertSolidColors(t *testing.T) {
	// Black: blank glyph, no color anywhere.
	g := ConvertRGBA(solidRGBA(8, 8, color.RGBA{0, 0, 0, 0xff}), 8, 8, 2)
	for _, c := range g.Cells {
		if c.Rune != ' ' || c.FG != (color.RGBA{0, 0, 0, 0xff}) || c.BG != (color.RGBA{0, 0, 0, 0xff}) {
			t.Errorf("black cell = %+v, want space/zero", c)
		}
	}

	// White: densest glyph; FG white, BG darkened average.
	g = ConvertRGBA(solidRGBA(8, 8, color.RGBA{255, 255, 255, 0xff}), 8, 8, 2)
	for _, c := range g.Cells {
		if c.Rune != '@' {
			t.Errorf("white cell rune = %q, want '@'", c.Rune)
		}
		if c.FG != (color.RGBA{255, 255, 255, 0xff}) {
			t.Errorf("white cell FG = %v, want white", c.FG)
		}
		if c.BG != (color.RGBA{77, 77, 77, 0xff}) { // round(255*0.3)
			t.Errorf("white cell BG = %v, want (77,77,77)", c.BG)
		}
	}

	// Pure red: luminance ~54 → ramp index 2 (':'); FG hue-preserved
	// boost clamps R at 255 and leaves G,B at 0.
	g = ConvertRGBA(solidRGBA(8, 8, color.RGBA{255, 0, 0, 0xff}), 8, 8, 2)
	for _, c := range g.Cells {
		if c.Rune != ':' {
			t.Errorf("red cell rune = %q, want ':'", c.Rune)
		}
		if c.FG != (color.RGBA{255, 0, 0, 0xff}) {
			t.Errorf("red cell FG = %v, want (255,0,0)", c.FG)
		}
		if c.BG != (color.RGBA{77, 0, 0, 0xff}) {
			t.Errorf("red cell BG = %v, want (77,0,0)", c.BG)
		}
	}
}

func TestConvertPixelsOffsets(t *testing.T) {
	// BGRA source of solid blue via raw offsets (r=2,g=1,b=0).
	src := make([]byte, 4*4*4)
	for i := 0; i < len(src); i += 4 {
		src[i+0], src[i+1], src[i+2], src[i+3] = 200, 0, 0, 0xff // B,G,R,X
	}
	g := ConvertPixels(src, 4, 4, 2, 1, 0, 4, 4, 1)
	c := g.Cells[0]
	if c.BG.B != 60 || c.BG.R != 0 { // round(200*0.3)=60
		t.Errorf("blue cell BG = %v, want B=60,R=0", c.BG)
	}
	if c.FG.B < 200 { // boosted toward the luminance floor
		t.Errorf("blue cell FG.B = %d, want >= 200 (boosted)", c.FG.B)
	}
}

func TestASCIIDims(t *testing.T) {
	cols, rows := ASCIIDims(160, 1920, 1080)
	if cols != 160 {
		t.Errorf("cols = %d, want 160", cols)
	}
	// round(160 * 1080/1920 * 7/13) = round(48.46) = 48
	if rows != 48 {
		t.Errorf("rows = %d, want 48", rows)
	}
	if _, rows := ASCIIDims(10, 100, 10000); rows < 1 {
		t.Errorf("rows = %d, want >= 1", rows)
	}
}

func TestPaintASCIIBGRAAndTint(t *testing.T) {
	dst := make([]byte, 7*13*4)
	grid := &ASCIIGrid{Cols: 1, Rows: 1, Cells: []ASCIICell{{
		Rune: '@',
		FG:   color.RGBA{255, 0, 0, 0xff},
		BG:   color.RGBA{0, 0, 255, 0xff},
	}}}
	PaintASCII(dst, 7*4, 7, 13, grid)

	sawFG, sawBG := false, false
	for i := 0; i < len(dst); i += 4 {
		b, g, r, a := dst[i+0], dst[i+1], dst[i+2], dst[i+3]
		if a != 0xff {
			t.Fatalf("alpha = %#x, want 0xff", a)
		}
		if r == 255 && g == 0 && b == 0 { // BGRA order: red channel at +2
			sawFG = true
		}
		if r == 0 && g == 0 && b == 255 {
			sawBG = true
		}
	}
	if !sawFG {
		t.Error("no pure-FG (red) glyph pixels painted")
	}
	if !sawBG {
		t.Error("no pure-BG (blue) background pixels painted")
	}
}

func TestCellsEqual(t *testing.T) {
	base := ASCIICell{Rune: '#', FG: color.RGBA{100, 100, 100, 0xff}, BG: color.RGBA{10, 10, 10, 0xff}}
	within := base
	within.FG.R += asciiColorTolerance
	within.BG.B -= asciiColorTolerance
	if !cellsEqual(base, within) {
		t.Error("diff at tolerance boundary: cellsEqual = false, want true")
	}
	beyond := base
	beyond.FG.R += asciiColorTolerance + 1
	if cellsEqual(base, beyond) {
		t.Error("diff beyond tolerance: cellsEqual = true, want false")
	}
	other := base
	other.Rune = '+'
	if cellsEqual(base, other) {
		t.Error("different rune: cellsEqual = true, want false")
	}
}

func TestPaintASCIIChanged(t *testing.T) {
	// 2×1 grid over a 14×13 buffer (cell = 7×13 px).
	bgCell := func(r uint8) ASCIICell {
		return ASCIICell{Rune: ' ', FG: color.RGBA{255, 255, 255, 0xff}, BG: color.RGBA{r, 0, 0, 0xff}}
	}
	prev := &ASCIIGrid{Cols: 2, Rows: 1, Cells: []ASCIICell{bgCell(10), bgCell(20)}}
	curr := &ASCIIGrid{Cols: 2, Rows: 1, Cells: []ASCIICell{bgCell(10), bgCell(200)}}

	dst := make([]byte, 14*13*4)
	PaintASCII(dst, 14*4, 14, 13, prev)
	for i := range dst {
		dst[i] = 0xEE // poison marker differentiates untouched bytes
	}
	// Restore prev contents, then paint only the change.
	PaintASCII(dst, 14*4, 14, 13, prev)
	rects := PaintASCIIChanged(dst, 14*4, 14, 13, curr, prev)

	if len(rects) != 1 || rects[0] != image.Rect(7, 0, 14, 13) {
		t.Fatalf("rects = %v, want [(7,0)-(14,13)]", rects)
	}
	// Left cell untouched: still BG red=10 (byte +2 in BGRA).
	if got := dst[2]; got != 10 {
		t.Errorf("unchanged cell R byte = %d, want 10", got)
	}
	// Right cell repainted: BG red=200.
	if got := dst[7*4+2]; got != 200 {
		t.Errorf("changed cell R byte = %d, want 200", got)
	}

	// Identical grid: no rects, buffer untouched.
	rects = PaintASCIIChanged(dst, 14*4, 14, 13, curr, curr)
	if len(rects) != 0 {
		t.Errorf("identical grid rects = %v, want none", rects)
	}

	// Nil prev: full paint + one full rect.
	rects = PaintASCIIChanged(dst, 14*4, 14, 13, curr, nil)
	if len(rects) != 1 || rects[0] != image.Rect(0, 0, 14, 13) {
		t.Errorf("nil prev rects = %v, want full-surface rect", rects)
	}
}

func TestPaintASCIIChangedRunMerging(t *testing.T) {
	cell := ASCIICell{Rune: ' ', FG: color.RGBA{0, 0, 0, 0xff}, BG: color.RGBA{0, 0, 0, 0xff}}
	changed := ASCIICell{Rune: ' ', FG: color.RGBA{0, 0, 0, 0xff}, BG: color.RGBA{255, 0, 0, 0xff}}
	prev := &ASCIIGrid{Cols: 4, Rows: 1, Cells: []ASCIICell{cell, cell, cell, cell}}
	curr := &ASCIIGrid{Cols: 4, Rows: 1, Cells: []ASCIICell{changed, changed, cell, changed}}
	dst := make([]byte, 28*13*4)
	rects := PaintASCIIChanged(dst, 28*4, 28, 13, curr, prev)
	want := []image.Rectangle{image.Rect(0, 0, 14, 13), image.Rect(21, 0, 28, 13)}
	if len(rects) != len(want) {
		t.Fatalf("rects = %v, want %v", rects, want)
	}
	for i := range want {
		if rects[i] != want[i] {
			t.Errorf("rects[%d] = %v, want %v", i, rects[i], want[i])
		}
	}
}

func BenchmarkPaintASCIIDiff(b *testing.B) {
	const w, h = 1920, 1080
	dst := make([]byte, w*h*4)
	prev := ConvertRGBA(solidRGBA(64, 64, color.RGBA{30, 40, 90, 0xff}), w, h, 160)
	curr := ConvertRGBA(solidRGBA(64, 64, color.RGBA{32, 41, 95, 0xff}), w, h, 160)
	PaintASCII(dst, w*4, w, h, prev)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		PaintASCIIChanged(dst, w*4, w, h, curr, prev)
	}
}

func BenchmarkPaintASCIIFull(b *testing.B) {
	const w, h = 1920, 1080
	dst := make([]byte, w*h*4)
	grid := ConvertRGBA(solidRGBA(64, 64, color.RGBA{30, 40, 90, 0xff}), w, h, 160)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		PaintASCII(dst, w*4, w, h, grid)
	}
}

func TestPaintASCIISpaceIsBackground(t *testing.T) {
	dst := make([]byte, 14*13*4)
	grid := &ASCIIGrid{Cols: 1, Rows: 1, Cells: []ASCIICell{{
		Rune: ' ',
		FG:   color.RGBA{255, 255, 255, 0xff},
		BG:   color.RGBA{10, 20, 30, 0xff},
	}}}
	PaintASCII(dst, 14*4, 14, 13, grid)
	for i := 0; i < len(dst); i += 4 {
		if dst[i+0] != 30 || dst[i+1] != 20 || dst[i+2] != 10 || dst[i+3] != 0xff {
			t.Fatalf("space cell pixel = %v, want BGRA (30,20,10,255)", dst[i:i+4])
		}
	}
}
