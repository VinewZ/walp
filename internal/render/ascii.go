package render

import (
	"image"
	"image/color"
	"math"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

// Colored ASCII rendering: the source is reduced to a grid of
// cells, each holding a density character plus two colors — a
// darkened cell-average background and a luminance-boosted
// cell-average foreground glyph. PaintASCII rasterizes the glyphs
// (basicfont 7x13 masks, cached once) tinted per cell into the
// same BGRA buffers Fill writes.

// asciiRamp maps luminance (0=black … 255=white) to glyph ink
// density, sparsest first.
const asciiRamp = " .:-=+*#%@"

// Font cell size in pixels (basicfont Face7x13).
const (
	asciiCellW = 7
	asciiCellH = 13
)

// asciiBGScale darkens the cell-average background color.
const asciiBGScale = 0.3

// asciiFGLumFloor is the minimum relative luminance (0..1) of a
// cell's foreground glyph color; darker cell averages are scaled
// up hue-preservingly to reach it, so saturated dark colors stay
// visible against their darkened backgrounds.
const asciiFGLumFloor = 0.35

// ASCIICell is one character cell: the glyph to draw and its
// foreground/background colors.
type ASCIICell struct {
	Rune   rune
	FG, BG color.RGBA
}

// ASCII grid is a Cols×Rows set of cells converted from one source
// image or video frame.
type ASCIIGrid struct {
	Cols, Rows int
	Cells      []ASCIICell
}

// ASCIIDims returns the row count for cols columns on a dstW×dstH
// output, accounting for the tall character cell aspect so the
// picture is not distorted.
func ASCIIDims(cols, dstW, dstH int) (int, int) {
	if cols < 1 {
		cols = 1
	}
	rows := int(math.Round(float64(cols) * float64(dstH) / float64(dstW) *
		float64(asciiCellW) / float64(asciiCellH)))
	return cols, max(rows, 1)
}

// ConvertRGBA reduces src to a colored ASCII grid covering a
// dstW×dstH output (same centre-crop as Fill), with cols columns.
func ConvertRGBA(src *image.RGBA, dstW, dstH, cols int) *ASCIIGrid {
	b := src.Bounds()
	return convertGrid(b.Dx(), b.Dy(), dstW, dstH, cols,
		func(x, y int) (uint8, uint8, uint8) {
			i := src.PixOffset(b.Min.X+x, b.Min.Y+y)
			return src.Pix[i+0], src.Pix[i+1], src.Pix[i+2]
		})
}

// ConvertPixels is ConvertRGBA over a raw 4-bytes-per-pixel source
// (offsets as in FillPixels), e.g. an ffmpeg decoder frame.
func ConvertPixels(src []byte, srcW, srcH, rOff, gOff, bOff, dstW, dstH, cols int) *ASCIIGrid {
	return convertGrid(srcW, srcH, dstW, dstH, cols,
		func(x, y int) (uint8, uint8, uint8) {
			i := (y*srcW + x) * 4
			return src[i+rOff], src[i+gOff], src[i+bOff]
		})
}

func convertGrid(srcW, srcH, dstW, dstH, cols int,
	at func(x, y int) (r, g, b uint8)) *ASCIIGrid {
	cols, rows := ASCIIDims(cols, dstW, dstH)
	crop := fillCropRect(srcW, srcH, dstW, dstH)
	cells := make([]ASCIICell, cols*rows)
	for cy := 0; cy < rows; cy++ {
		y0 := crop.Min.Y + cy*crop.Dy()/rows
		y1 := crop.Min.Y + (cy+1)*crop.Dy()/rows
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for cx := 0; cx < cols; cx++ {
			x0 := crop.Min.X + cx*crop.Dx()/cols
			x1 := crop.Min.X + (cx+1)*crop.Dx()/cols
			if x1 <= x0 {
				x1 = x0 + 1
			}
			// Sample at most ~4×4 points per cell instead of
			// averaging every source pixel: at 1080p24 a full box
			// average is ~50M accessor calls/sec. Uniform samples
			// keep cell colors faithful for photographic sources.
			stepX := max(1, (x1-x0)/4)
			stepY := max(1, (y1-y0)/4)
			var sumR, sumG, sumB, n uint64
			for y := y0 + stepY/2; y < y1 && y < crop.Max.Y; y += stepY {
				for x := x0 + stepX/2; x < x1 && x < crop.Max.X; x += stepX {
					r, g, b := at(x, y)
					sumR += uint64(r)
					sumG += uint64(g)
					sumB += uint64(b)
					n++
				}
			}
			if n == 0 {
				n = 1
			}
			avgR := uint8(math.Round(float64(sumR) / float64(n)))
			avgG := uint8(math.Round(float64(sumG) / float64(n)))
			avgB := uint8(math.Round(float64(sumB) / float64(n)))
			cells[cy*cols+cx] = asciiCell(avgR, avgG, avgB)
		}
	}
	return &ASCIIGrid{Cols: cols, Rows: rows, Cells: cells}
}

// asciiCell picks the glyph and dual-tone colors for one cell
// average.
func asciiCell(r, g, b uint8) ASCIICell {
	lum := 0.2126*float64(r) + 0.7152*float64(g) + 0.0722*float64(b)
	idx := int(math.Round(lum / 255 * float64(len(asciiRamp)-1)))
	idx = min(max(idx, 0), len(asciiRamp)-1)

	fgR, fgG, fgB := float64(r), float64(g), float64(b)
	if lum > 0 && lum < asciiFGLumFloor*255 {
		scale := asciiFGLumFloor * 255 / lum
		fgR = min(fgR*scale, 255)
		fgG = min(fgG*scale, 255)
		fgB = min(fgB*scale, 255)
	}
	return ASCIICell{
		Rune: rune(asciiRamp[idx]),
		FG:   color.RGBA{uint8(math.Round(fgR)), uint8(math.Round(fgG)), uint8(math.Round(fgB)), 0xff},
		BG: color.RGBA{
			uint8(math.Round(float64(r) * asciiBGScale)),
			uint8(math.Round(float64(g) * asciiBGScale)),
			uint8(math.Round(float64(b) * asciiBGScale)),
			0xff,
		},
	}
}

// glyphMasks caches one asciiCellW×asciiCellH alpha mask per ramp
// character, rendered once from basicfont.
var glyphMasks = buildGlyphMasks()

func buildGlyphMasks() map[rune][]uint8 {
	masks := make(map[rune][]uint8, len(asciiRamp))
	for _, ch := range asciiRamp {
		img := image.NewAlpha(image.Rect(0, 0, asciiCellW, asciiCellH))
		d := font.Drawer{
			Dst:  img,
			Src:  image.NewUniform(color.Alpha{A: 0xff}),
			Face: basicfont.Face7x13,
			Dot:  fixed.P(0, basicfont.Face7x13.Ascent),
		}
		d.DrawString(string(ch))
		masks[ch] = img.Pix
	}
	return masks
}

// asciiColorTolerance is the per-channel color difference at or
// below which a cell counts as unchanged for diffing. Source noise
// and compression jitter then do not trigger repaints; comparison
// is against the last *painted* grid, so slow drift still crosses
// the threshold eventually and repaints rather than accumulating
// staleness.
const asciiColorTolerance = 8

// cellsEqual reports whether two cells paint (nearly) identically:
// same glyph and FG/BG within asciiColorTolerance per channel.
func cellsEqual(a, b ASCIICell) bool {
	if a.Rune != b.Rune {
		return false
	}
	near := func(x, y uint8) bool {
		d := int(x) - int(y)
		return d >= -asciiColorTolerance && d <= asciiColorTolerance
	}
	return near(a.FG.R, b.FG.R) && near(a.FG.G, b.FG.G) && near(a.FG.B, b.FG.B) &&
		near(a.BG.R, b.BG.R) && near(a.BG.G, b.BG.G) && near(a.BG.B, b.BG.B)
}

// PaintASCII draws grid into dst (BGRA, given stride) covering the
// whole dstW×dstH area. Cell backgrounds fill their rect exactly;
// glyphs are nearest-neighbor scaled from their 7×13 masks into
// the cell rect, preserving relative glyph position/size.
func PaintASCII(dst []byte, stride, dstW, dstH int, grid *ASCIIGrid) {
	for cy := 0; cy < grid.Rows; cy++ {
		y0 := cy * dstH / grid.Rows
		y1 := (cy + 1) * dstH / grid.Rows
		for cx := 0; cx < grid.Cols; cx++ {
			x0 := cx * dstW / grid.Cols
			x1 := (cx + 1) * dstW / grid.Cols
			paintASCIICell(dst, stride, x0, x1, y0, y1, grid.Cells[cy*grid.Cols+cx])
		}
	}
}

// PaintASCIIChanged paints grid into dst (which must already hold
// prev — the grid last painted into this buffer) repainting only
// cells that differ from prev beyond asciiColorTolerance. It
// returns the damaged pixel rectangles (horizontally merged cell
// runs) for wl_surface.damage_buffer; an empty result means the
// buffer content is already correct. A nil or dimension-mismatched
// prev falls back to a full paint and a single full-surface rect.
func PaintASCIIChanged(dst []byte, stride, dstW, dstH int, grid, prev *ASCIIGrid) []image.Rectangle {
	if prev == nil || prev.Cols != grid.Cols || prev.Rows != grid.Rows {
		PaintASCII(dst, stride, dstW, dstH, grid)
		return []image.Rectangle{image.Rect(0, 0, dstW, dstH)}
	}
	var rects []image.Rectangle
	for cy := 0; cy < grid.Rows; cy++ {
		y0 := cy * dstH / grid.Rows
		y1 := (cy + 1) * dstH / grid.Rows
		runStart := -1
		for cx := 0; cx <= grid.Cols; cx++ {
			changed := cx < grid.Cols &&
				!cellsEqual(grid.Cells[cy*grid.Cols+cx], prev.Cells[cy*grid.Cols+cx])
			switch {
			case changed && runStart < 0:
				runStart = cx
			case !changed && runStart >= 0:
				x0 := runStart * dstW / grid.Cols
				x1 := cx * dstW / grid.Cols
				for c := runStart; c < cx; c++ {
					paintASCIICell(dst, stride,
						c*dstW/grid.Cols, (c+1)*dstW/grid.Cols, y0, y1,
						grid.Cells[cy*grid.Cols+c])
				}
				rects = append(rects, image.Rect(x0, y0, x1, y1))
				runStart = -1
			}
		}
	}
	return rects
}

// paintASCIICell paints one cell into its pixel rect.
func paintASCIICell(dst []byte, stride, x0, x1, y0, y1 int, cell ASCIICell) {
	mask := glyphMasks[cell.Rune]
	fgB, fgG, fgR := uint32(cell.FG.B), uint32(cell.FG.G), uint32(cell.FG.R)
	bgB, bgG, bgR := cell.BG.B, cell.BG.G, cell.BG.R
	// Pre-map destination x offsets to glyph x slots once
	// per cell; dividing per pixel dominated paint cost.
	var xmap [512]uint8
	cellW := x1 - x0
	if cellW <= len(xmap) {
		for dx := 0; dx < cellW; dx++ {
			xmap[dx] = uint8(dx * asciiCellW / cellW)
		}
	}
	for y := y0; y < y1; y++ {
		row := dst[y*stride:]
		var maskRow []uint8
		if mask != nil && cell.Rune != ' ' {
			gy := (y - y0) * asciiCellH / max(y1-y0, 1)
			maskRow = mask[gy*asciiCellW : (gy+1)*asciiCellW]
		}
		for x := x0; x < x1; x++ {
			d := row[x*4 : x*4+4]
			if maskRow == nil {
				d[0], d[1], d[2], d[3] = bgB, bgG, bgR, 0xff
				continue
			}
			var gx int
			if cellW <= len(xmap) {
				gx = int(xmap[x-x0])
			} else {
				gx = (x - x0) * asciiCellW / cellW
			}
			a := uint32(maskRow[gx])
			if a == 0 {
				d[0], d[1], d[2], d[3] = bgB, bgG, bgR, 0xff
				continue
			}
			if a == 0xff { // basicfont masks are 0/0xff almost everywhere
				d[0], d[1], d[2], d[3] = cell.FG.B, cell.FG.G, cell.FG.R, 0xff
				continue
			}
			inv := 255 - a
			d[0] = uint8((fgB*a + uint32(bgB)*inv) / 255)
			d[1] = uint8((fgG*a + uint32(bgG)*inv) / 255)
			d[2] = uint8((fgR*a + uint32(bgR)*inv) / 255)
			d[3] = 0xff
		}
	}
}

// FillFileASCII decodes the image at path and paints it into dst
// as colored ASCII with cols columns. The decoded image is
// released on return, like FillFile.
func FillFileASCII(dst []byte, stride, dstW, dstH int, path string, cols int) error {
	img, err := DecodeImage(path)
	if err != nil {
		return err
	}
	grid := ConvertRGBA(img, dstW, dstH, cols)
	PaintASCII(dst, stride, dstW, dstH, grid)
	return nil
}
