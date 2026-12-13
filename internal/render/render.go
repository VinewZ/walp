// Package render decodes wallpaper images and paints them into
// raw pixel buffers. It has no Wayland dependencies.
package render

import (
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg" // register JPEG decoding with image.Decode
	_ "image/png"  // register PNG decoding with image.Decode
	"math"
	"os"
)

// DecodeImage reads the image at path and converts it to RGBA, the
// pixel layout Fill samples from.
func DecodeImage(path string) (*image.RGBA, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open image: %w", err)
	}
	defer f.Close()

	img, _, err := image.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}

	bounds := img.Bounds()
	if bounds.Empty() {
		return nil, fmt.Errorf("decode image: empty image")
	}

	rgba := image.NewRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	draw.Draw(rgba, rgba.Bounds(), img, bounds.Min, draw.Src)
	return rgba, nil
}

// FillFile decodes the image at path and paints it into dst as Fill
// describes. The decoded image is released on return, so callers that
// render rarely (wallpapers render on resize only) retain no
// full-resolution copy between paints.
func FillFile(dst []byte, stride, dstW, dstH int, path string) error {
	img, err := DecodeImage(path)
	if err != nil {
		return err
	}
	Fill(dst, stride, dstW, dstH, img)
	return nil
}

// Fill draws src into dst covering the whole dstW×dstH area,
// centre-cropping src as needed ("fill" mode: the image is scaled
// to cover the destination without distortion, cropping overflow).
// dst holds one pixel per 4 bytes in B,G,R,X order (little-endian
// ARGB8888/XRGB8888) with the given row stride in bytes.
func Fill(dst []byte, stride, dstW, dstH int, src *image.RGBA) {
	bounds := src.Bounds()
	crop := fillCropRect(bounds.Dx(), bounds.Dy(), dstW, dstH)

	for y := 0; y < dstH; y++ {
		sy := float64(crop.Min.Y) + (float64(y)+0.5)*float64(crop.Dy())/float64(dstH) - 0.5
		row := dst[y*stride:]
		for x := 0; x < dstW; x++ {
			sx := float64(crop.Min.X) + (float64(x)+0.5)*float64(crop.Dx())/float64(dstW) - 0.5
			r, g, b := bilinearSample(src, sx, sy)
			row[x*4+0] = b
			row[x*4+1] = g
			row[x*4+2] = r
			row[x*4+3] = 0xff
		}
	}
}

// fillCropRect returns the centred region of a srcW×srcH source that,
// scaled to dstW×dstH, covers the destination without distortion.
func fillCropRect(srcW, srcH, dstW, dstH int) image.Rectangle {
	scale := math.Max(float64(dstW)/float64(srcW), float64(dstH)/float64(srcH))

	cropW := clampInt(int(math.Round(float64(dstW)/scale)), 1, srcW)
	cropH := clampInt(int(math.Round(float64(dstH)/scale)), 1, srcH)

	x0 := (srcW - cropW) / 2
	y0 := (srcH - cropH) / 2
	return image.Rect(x0, y0, x0+cropW, y0+cropH)
}

// bilinearSample interpolates src at the fractional pixel position
// (sx, sy), clamped to the image bounds.
func bilinearSample(src *image.RGBA, sx, sy float64) (r, g, b uint8) {
	bounds := src.Bounds()
	sx = math.Min(math.Max(sx, float64(bounds.Min.X)), float64(bounds.Max.X-1))
	sy = math.Min(math.Max(sy, float64(bounds.Min.Y)), float64(bounds.Max.Y-1))

	x0 := int(math.Floor(sx))
	y0 := int(math.Floor(sy))
	x1 := min(x0+1, bounds.Max.X-1)
	y1 := min(y0+1, bounds.Max.Y-1)
	fx := sx - float64(x0)
	fy := sy - float64(y0)

	var acc [3]float64
	for _, sample := range []struct {
		x, y   int
		weight float64
	}{
		{x0, y0, (1 - fx) * (1 - fy)},
		{x1, y0, fx * (1 - fy)},
		{x0, y1, (1 - fx) * fy},
		{x1, y1, fx * fy},
	} {
		i := src.PixOffset(sample.x, sample.y)
		acc[0] += float64(src.Pix[i+0]) * sample.weight
		acc[1] += float64(src.Pix[i+1]) * sample.weight
		acc[2] += float64(src.Pix[i+2]) * sample.weight
	}
	return uint8(math.Round(acc[0])), uint8(math.Round(acc[1])), uint8(math.Round(acc[2]))
}

func clampInt(v, lo, hi int) int {
	return min(max(v, lo), hi)
}
