package images

import (
	"bytes"
	"image"
	"math/rand"
	"runtime"
	"testing"

	"golang.org/x/image/draw"
)

// scaleOver is only a cheaper way to compute what the library does, so the library is the oracle.
func TestScaleOverMatchesCatmullRomToTheByte(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	kinds := map[string]func(image.Rectangle) image.RGBA64Image{
		"420": noisyYCbCr(r, image.YCbCrSubsampleRatio420),
		"422": noisyYCbCr(r, image.YCbCrSubsampleRatio422),
		"444": noisyYCbCr(r, image.YCbCrSubsampleRatio444),
		"nrgba": func(b image.Rectangle) image.RGBA64Image {
			m := image.NewNRGBA(b)
			r.Read(m.Pix)
			return m
		},
		"rgba": func(b image.Rectangle) image.RGBA64Image {
			m := image.NewRGBA(b)
			for i := 0; i < len(m.Pix); i += 4 {
				a := r.Intn(256)
				m.Pix[i], m.Pix[i+1], m.Pix[i+2], m.Pix[i+3] = uint8(r.Intn(a+1)), uint8(r.Intn(a+1)), uint8(r.Intn(a+1)), uint8(a)
			}
			return m
		},
		"gray": func(b image.Rectangle) image.RGBA64Image {
			m := image.NewGray(b)
			r.Read(m.Pix)
			return m
		},
	}
	// source width and height, then destination width and height
	sizes := [][4]int{
		{1, 1, 1, 1}, {1, 97, 1, 40}, {97, 1, 40, 1}, {2, 3, 2, 3}, {40, 30, 40, 30},
		{101, 67, 37, 23}, {67, 101, 23, 37}, {200, 40, 51, 10}, {33, 35, 32, 34}, {300, 7, 7, 1}, {5, 4, 13, 11},
	}
	for name, kind := range kinds {
		for _, s := range sizes {
			src := kind(image.Rect(0, 0, s[0], s[1]))
			want, got := image.NewRGBA(image.Rect(0, 0, s[2], s[3])), image.NewRGBA(image.Rect(0, 0, s[2], s[3]))
			for i := range want.Pix {
				want.Pix[i], got.Pix[i] = 0xff, 0xff
			}
			draw.CatmullRom.Scale(want, want.Bounds(), src, src.Bounds(), draw.Over, nil)
			scaleOver(got, src)
			if !bytes.Equal(want.Pix, got.Pix) {
				t.Errorf("%s %v: differs from draw.CatmullRom", name, s)
			}
		}
	}
}

func noisyYCbCr(r *rand.Rand, ratio image.YCbCrSubsampleRatio) func(image.Rectangle) image.RGBA64Image {
	return func(b image.Rectangle) image.RGBA64Image {
		m := image.NewYCbCr(b, ratio)
		r.Read(m.Y)
		r.Read(m.Cb)
		r.Read(m.Cr)
		return m
	}
}

func TestResizingDoesNotHoldTheWholePictureInFloats(t *testing.T) {
	body := encodeJPEG(1000, 1000)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := process(body); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	// Decoding and encoding take a few MB; a row of floats for every source row would add 16 MB.
	if got := after.TotalAlloc - before.TotalAlloc; got > 8<<20 {
		t.Fatalf("one picture allocated %d bytes", got)
	}
}
