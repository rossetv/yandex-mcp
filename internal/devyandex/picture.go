package devyandex

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"image"
	"image/color" //nolint:misspell // the package
	"image/png"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// picturePath is a restaurant's picture address as answers carry it: a path whose size the caller fills in.
func picturePath(num int64) string {
	sum := sha256.Sum256([]byte(strconv.FormatInt(num, 10)))
	return fmt.Sprintf("/images/%d/%x-{w}x{h}.jpeg", num, sum[:8])
}

func placePicture(p *place) string {
	sum := sha256.Sum256([]byte(p.slug))
	return picturePath(int64(sum[0])<<8 | int64(sum[1]))
}

// The sizes Yandex serves; it answers others with 404, and an unfilled template with the full picture.
var pictureSizes = []string{"200x200", "400x400", "400x300", "600x600", "800x800", "{w}x{h}"}

// shopPicture is a shop's product, served at the path its host has.
func shopPicture(w http.ResponseWriter, r *http.Request) {
	size := r.PathValue("size")
	if size != "orig" && !slices.Contains(pictureSizes, size) {
		send(w, http.StatusNotFound, nil)
		return
	}
	draw(w, r.PathValue("number"))
}

// picture draws a small square, coloured by the number in the path. Like Yandex it says PNG under a .jpeg name.
func picture(w http.ResponseWriter, r *http.Request) {
	name, ok := strings.CutSuffix(r.PathValue("name"), ".jpeg")
	_, size, sized := strings.Cut(name, "-")
	if !ok || !sized || !slices.Contains(pictureSizes, size) {
		send(w, http.StatusNotFound, nil)
		return
	}
	draw(w, r.PathValue("number"))
}

func draw(w http.ResponseWriter, number string) {
	sum := sha256.Sum256([]byte(number))
	img := image.NewPaletted(image.Rect(0, 0, 64, 64), color.Palette{color.RGBA{sum[0], sum[1], sum[2], 255}}) //nolint:misspell // the package
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		panic(err) // a picture in memory always encodes
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(out.Bytes())
}
