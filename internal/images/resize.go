package images

import (
	"image"
	"math"

	"golang.org/x/image/draw"
)

// weights says which source columns or rows make up one destination column or row.
type weights struct {
	first int
	w     []float64 // one per source column or row from first on
	inv   float64   // 1 / the sum of w
}

// The float64 conversions here and in scaleOver keep the compiler from fusing a multiply into an
// add, which would round differently from draw.CatmullRom.
func distribute(dst, src int) []weights {
	k := draw.CatmullRom
	scale := float64(src) / float64(dst)
	half, step := k.Support, 1.0
	if scale > 1 {
		half *= scale
		step = 1 / scale
	}
	longest := int(math.Ceil(2*half)) + 2
	all := make([]float64, 0, dst*longest)
	out := make([]weights, dst)
	for x := range out {
		centre := float64((float64(x)+0.5)*scale) - 0.5
		i := max(int(math.Floor(centre-half)), 0)
		j := min(int(math.Ceil(centre+half)), src)
		start, total := len(all), 0.0
		for c := i; c < j; c++ {
			w := 0.0
			if t := math.Abs((centre - float64(c)) * step); t < k.Support {
				w = k.At(t)
			}
			total += w
			all = append(all, w)
		}
		out[x] = weights{first: i, w: all[start:], inv: 1 / total}
	}
	return out
}

func toUint16(f float64) uint32 {
	return uint32(min(max(int32(float64(0xffff*f)+0.5), 0), 0xffff))
}

// scaleOver does what draw.CatmullRom.Scale does with draw.Over over the whole of dst and src, to the
// byte, but keeps only the few horizontally scaled rows the vertical filter is reading, not one for
// every source row. dst must start at (0,0).
func scaleOver(dst *image.RGBA, src image.RGBA64Image) {
	sr := src.Bounds()
	dw, dh := dst.Rect.Dx(), dst.Rect.Dy()
	columns, rows := distribute(dw, sr.Dx()), distribute(dh, sr.Dy())
	held := 0
	for _, v := range rows {
		held = max(held, len(v.w))
	}
	ring := make([][4]float64, held*dw) // source row n is at n%held
	line := make([][4]float64, sr.Dx())
	next := 0
	for y, v := range rows {
		for ; next < v.first+len(v.w); next++ {
			for x := range line {
				p := src.RGBA64At(sr.Min.X+x, sr.Min.Y+next)
				line[x] = [4]float64{float64(p.R), float64(p.G), float64(p.B), float64(p.A)}
			}
			row := ring[next%held*dw:][:dw]
			for x, h := range columns {
				var r, g, b, a float64
				for i, w := range h.w {
					p := &line[h.first+i]
					r += float64(p[0] * w)
					g += float64(p[1] * w)
					b += float64(p[2] * w)
					a += float64(p[3] * w)
				}
				inv := h.inv / 0xffff
				row[x] = [4]float64{r * inv, g * inv, b * inv, a * inv}
			}
		}
		out := dst.Pix[y*dst.Stride:][:dw*4]
		for x := range dw {
			var r, g, b, a float64
			for i, w := range v.w {
				p := &ring[(v.first+i)%held*dw+x]
				r += float64(p[0] * w)
				g += float64(p[1] * w)
				b += float64(p[2] * w)
				a += float64(p[3] * w)
			}
			// The kernel overshoots; a premultiplied colour may not exceed its alpha.
			r, g, b = min(r, a), min(g, a), min(b, a)
			pa := toUint16(a * v.inv)
			keep := (0xffff - pa) * 0x101
			for i, c := range [4]uint32{toUint16(r * v.inv), toUint16(g * v.inv), toUint16(b * v.inv), pa} {
				out[x*4+i] = uint8((uint32(out[x*4+i])*keep/0xffff + c) >> 8)
			}
		}
	}
}
