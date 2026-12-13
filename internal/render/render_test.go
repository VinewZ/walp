package render

import (
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestFillCropRect(t *testing.T) {
	tests := []struct {
		name                   string
		srcW, srcH, dstW, dstH int
		want                   image.Rectangle
	}{
		{"exact aspect", 1920, 1080, 1920, 1080, image.Rect(0, 0, 1920, 1080)},
		{"wide source cropped vertically", 2000, 1000, 1600, 900, image.Rect(111, 0, 1889, 1000)},
		{"tall source cropped horizontally", 1000, 2000, 1600, 900, image.Rect(0, 718, 1000, 1281)},
		{"small source upscaled, exact aspect", 320, 180, 1920, 1080, image.Rect(0, 0, 320, 180)},
		{"square into wide", 100, 100, 1920, 1080, image.Rect(0, 22, 100, 78)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fillCropRect(tt.srcW, tt.srcH, tt.dstW, tt.dstH)
			if got != tt.want {
				t.Errorf("fillCropRect(%d,%d,%d,%d) = %v, want %v", tt.srcW, tt.srcH, tt.dstW, tt.dstH, got, tt.want)
			}
			// The crop must match the destination aspect ratio.
			gotAspect := float64(got.Dx()) / float64(got.Dy())
			wantAspect := float64(tt.dstW) / float64(tt.dstH)
			if diff := gotAspect - wantAspect; diff > 0.01 || diff < -0.01 {
				t.Errorf("crop aspect %v, want %v", gotAspect, wantAspect)
			}
		})
	}
}

func TestFillIdentity(t *testing.T) {
	// 2x2 source with four distinct colours, rendered at exactly 2x2.
	src := image.NewRGBA(image.Rect(0, 0, 2, 2))
	src.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	src.Set(1, 0, color.RGBA{R: 40, G: 50, B: 60, A: 255})
	src.Set(0, 1, color.RGBA{R: 70, G: 80, B: 90, A: 255})
	src.Set(1, 1, color.RGBA{R: 100, G: 110, B: 120, A: 255})

	dst := make([]byte, 2*2*4)
	Fill(dst, 8, 2, 2, src)

	// XRGB8888 in little-endian memory order is B,G,R,X.
	want := []byte{
		30, 20, 10, 0xff, 60, 50, 40, 0xff,
		90, 80, 70, 0xff, 120, 110, 100, 0xff,
	}
	for i := range want {
		if dst[i] != want[i] {
			t.Errorf("dst[%d] = %d, want %d (dst=%v)", i, dst[i], want[i], dst)
			break
		}
	}
}

func TestFillCropsAndCovers(t *testing.T) {
	// Wide 4x1 gradient into a square destination: the middle column
	// must survive the centre crop, and every output pixel must be
	// written (alpha 0xff).
	src := image.NewRGBA(image.Rect(0, 0, 4, 1))
	for x := range 4 {
		src.Set(x, 0, color.RGBA{R: uint8(x * 50), A: 255})
	}

	const size = 4
	dst := make([]byte, size*size*4)
	Fill(dst, size*4, size, size, src)

	for i := 0; i < size*size; i++ {
		if dst[i*4+3] != 0xff {
			t.Fatalf("pixel %d alpha = %d, want 0xff", i, dst[i*4+3])
		}
	}
	// Centre-cropping 4x1 into a square leaves a 1x1 region at
	// column 1 (R=50); bilinear sampling bleeds its neighbours in,
	// so the left edge lands between columns 0/1 and the right edge
	// between columns 1/2.
	if got := dst[2]; got != 31 {
		t.Errorf("left pixel R = %d, want 31", got)
	}
	if got := dst[(size-1)*4+2]; got != 69 {
		t.Errorf("right pixel R = %d, want 69", got)
	}
}

func TestDecodeImage(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 3, 2))
	src.Set(1, 1, color.RGBA{R: 200, G: 100, B: 50, A: 255})
	// JPEG needs a larger, flatter image to survive encoding intact.
	solid := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for y := range 32 {
		for x := range 32 {
			solid.Set(x, y, color.RGBA{R: 200, G: 100, B: 50, A: 255})
		}
	}

	for name, encode := range map[string]func(io.Writer, image.Image) error{
		"png": png.Encode,
		"jpeg": func(w io.Writer, m image.Image) error {
			return jpeg.Encode(w, m, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "img."+name)
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			want, img := image.Rect(0, 0, 3, 2), image.Image(src)
			if name == "jpeg" {
				want, img = image.Rect(0, 0, 32, 32), solid
			}
			if err := encode(f, img); err != nil {
				t.Fatal(err)
			}
			f.Close()

			got, err := DecodeImage(path)
			if err != nil {
				t.Fatal(err)
			}
			if got.Bounds() != want {
				t.Errorf("bounds = %v, want %v", got.Bounds(), want)
			}
			r, g, b, _ := got.At(16, 16).RGBA()
			if name == "png" {
				r, g, b, _ = got.At(1, 1).RGBA()
				if r>>8 != 200 || g>>8 != 100 || b>>8 != 50 {
					t.Errorf("centre pixel = (%d,%d,%d), want (200,100,50)", r>>8, g>>8, b>>8)
				}
			}
			if name == "jpeg" && (r>>8 < 180 || g>>8 > 130) {
				t.Errorf("solid pixel = (%d,%d,%d), want approx (200,100,50)", r>>8, g>>8, b>>8)
			}
		})
	}
}

func TestFillPixelsIdentityBGRA(t *testing.T) {
	// BGRA source at destination size: plain copy, alpha preserved.
	src := []byte{10, 20, 30, 0xff, 40, 50, 60, 0x80}
	dst := make([]byte, len(src))
	FillPixels(dst, 8, 2, 1, src, 2, 1, 2, 1, 0)
	for i := range src {
		if dst[i] != src[i] {
			t.Errorf("dst[%d] = %d, want %d (dst=%v)", i, dst[i], src[i], dst)
		}
	}
}

func TestFillPixelsShuffleAndSample(t *testing.T) {
	// RGBA-order source at destination size: channels shuffle to BGR.
	src := []byte{30, 20, 10, 0xff, 60, 50, 40, 0xff}
	dst := make([]byte, 8)
	FillPixels(dst, 8, 2, 1, src, 2, 1, 0, 1, 2)
	want := []byte{10, 20, 30, 0xff, 40, 50, 60, 0xff}
	for i := range want {
		if dst[i] != want[i] {
			t.Errorf("shuffle dst[%d] = %d, want %d (dst=%v)", i, dst[i], want[i], dst)
		}
	}

	// 2x2 BGRA downscaled to 1x1 (same aspect, no crop): bilinear
	// average of all four pixels. R values 0/40/80/120 average to 60;
	// G and B are constant.
	bgra := []byte{
		200, 10, 0, 0xff, 200, 10, 40, 0xff,
		200, 10, 80, 0xff, 200, 10, 120, 0xff,
	}
	dst2 := make([]byte, 4)
	FillPixels(dst2, 4, 1, 1, bgra, 2, 2, 2, 1, 0)
	want2 := []byte{200, 10, 60, 0xff}
	for i := range want2 {
		if dst2[i] != want2[i] {
			t.Errorf("sample dst[%d] = %d, want %d (dst=%v)", i, dst2[i], want2[i], dst2)
		}
	}
}

func TestFillFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "img.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	src := image.NewRGBA(image.Rect(0, 0, 2, 2))
	src.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	src.Set(1, 1, color.RGBA{R: 100, G: 110, B: 120, A: 255})
	if err := png.Encode(f, src); err != nil {
		t.Fatal(err)
	}
	f.Close()

	dst := make([]byte, 2*2*4)
	if err := FillFile(dst, 8, 2, 2, path); err != nil {
		t.Fatal(err)
	}
	if want := []byte{30, 20, 10, 0xff}; !slices.Equal(dst[:4], want) {
		t.Errorf("first pixel = %v, want %v", dst[:4], want)
	}
	if want := []byte{120, 110, 100, 0xff}; !slices.Equal(dst[12:], want) {
		t.Errorf("last pixel = %v, want %v", dst[12:], want)
	}

	if err := FillFile(dst, 8, 2, 2, filepath.Join(t.TempDir(), "missing.png")); err == nil {
		t.Error("missing file: want error, got nil")
	}
}

func TestDecodeImageErrors(t *testing.T) {
	if _, err := DecodeImage(filepath.Join(t.TempDir(), "missing.png")); err == nil {
		t.Error("missing file: want error, got nil")
	}

	path := filepath.Join(t.TempDir(), "notanimage.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeImage(path); err == nil {
		t.Error("non-image file: want error, got nil")
	}
}
