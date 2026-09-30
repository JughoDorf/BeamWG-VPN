// Command genicon renders the BeamWG application icon (PNG and multi-size
// ICO). Run it from the repository root:
//
//	go run ./tools/genicon
package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"os"
	"path/filepath"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

const size = 1024

func lerp(a, b uint8, t float64) uint8 { return uint8(float64(a) + (float64(b)-float64(a))*t + 0.5) }

// roundedRect adds a rounded rectangle path to r.
func roundedRect(r *vector.Rasterizer, x0, y0, x1, y1, rad float32) {
	const k = 0.5523 // cubic approximation of a quarter circle
	r.MoveTo(x0+rad, y0)
	r.LineTo(x1-rad, y0)
	r.CubeTo(x1-rad+rad*k, y0, x1, y0+rad-rad*k, x1, y0+rad)
	r.LineTo(x1, y1-rad)
	r.CubeTo(x1, y1-rad+rad*k, x1-rad+rad*k, y1, x1-rad, y1)
	r.LineTo(x0+rad, y1)
	r.CubeTo(x0+rad-rad*k, y1, x0, y1-rad+rad*k, x0, y1-rad)
	r.LineTo(x0, y0+rad)
	r.CubeTo(x0, y0+rad-rad*k, x0+rad-rad*k, y0, x0+rad, y0)
	r.ClosePath()
}

func circle(r *vector.Rasterizer, cx, cy, rad float32) {
	const k = 0.5523
	r.MoveTo(cx+rad, cy)
	r.CubeTo(cx+rad, cy+rad*k, cx+rad*k, cy+rad, cx, cy+rad)
	r.CubeTo(cx-rad*k, cy+rad, cx-rad, cy+rad*k, cx-rad, cy)
	r.CubeTo(cx-rad, cy-rad*k, cx-rad*k, cy-rad, cx, cy-rad)
	r.CubeTo(cx+rad*k, cy-rad, cx+rad, cy-rad*k, cx+rad, cy)
	r.ClosePath()
}

// fill paints src through the mask produced by build.
func fill(dst *image.RGBA, build func(r *vector.Rasterizer), src image.Image) {
	r := vector.NewRasterizer(size, size)
	build(r)
	r.Draw(dst, dst.Bounds(), src, image.Point{})
}

type gradient struct{}

func (gradient) ColorModel() color.Model { return color.RGBAModel }
func (gradient) Bounds() image.Rectangle { return image.Rect(0, 0, size, size) }
func (gradient) At(x, y int) color.Color {
	// Diagonal blue -> cyan.
	t := (float64(x) + float64(size-y)) / (2 * size)
	t = math.Max(0, math.Min(1, t))
	a := color.RGBA{0x1d, 0x4e, 0xd8, 0xff}
	b := color.RGBA{0x06, 0xb6, 0xd4, 0xff}
	return color.RGBA{lerp(a.R, b.R, t), lerp(a.G, b.G, t), lerp(a.B, b.B, t), 0xff}
}

func render() *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	m := float32(size) * 0.04
	fill(img, func(r *vector.Rasterizer) { roundedRect(r, m, m, size-m, size-m, size*0.22) }, gradient{})

	white := image.NewUniform(color.RGBA{0xff, 0xff, 0xff, 0xff})
	// The "beam": a link from the letter to a node in the corner.
	fill(img, func(r *vector.Rasterizer) {
		w := float32(size) * 0.045
		x0, y0 := float32(size)*0.60, float32(size)*0.40
		x1, y1 := float32(size)*0.78, float32(size)*0.22
		dx, dy := (y0-y1)/float32(math.Hypot(float64(x1-x0), float64(y0-y1)))*w, (x1-x0)/float32(math.Hypot(float64(x1-x0), float64(y0-y1)))*w
		r.MoveTo(x0-dx, y0-dy)
		r.LineTo(x1-dx, y1-dy)
		r.LineTo(x1+dx, y1+dy)
		r.LineTo(x0+dx, y0+dy)
		r.ClosePath()
	}, white)
	fill(img, func(r *vector.Rasterizer) { circle(r, size*0.78, size*0.22, size*0.095) }, white)
	fill(img, func(r *vector.Rasterizer) { circle(r, size*0.78, size*0.22, size*0.05) },
		image.NewUniform(color.RGBA{0x06, 0xb6, 0xd4, 0xff}))

	// The letter B.
	f, err := opentype.Parse(gobold.TTF)
	if err != nil {
		log.Fatal(err)
	}
	face, err := opentype.NewFace(f, &opentype.FaceOptions{Size: size * 0.66, DPI: 72, Hinting: font.HintingNone})
	if err != nil {
		log.Fatal(err)
	}
	d := &font.Drawer{Dst: img, Src: white, Face: face}
	adv := d.MeasureString("B")
	x := (fixed.I(size)-adv)/2 - fixed.I(size/14)
	d.Dot = fixed.Point26_6{X: x, Y: fixed.I(size * 79 / 100)}
	d.DrawString("B")
	return img
}

func scale(src image.Image, n int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, n, n))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Over, nil)
	return dst
}

func pngBytes(img image.Image) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		log.Fatal(err)
	}
	return b.Bytes()
}

// ico packs PNG images into an ICO container (supported since Windows Vista).
func ico(imgs []*image.RGBA) []byte {
	var out bytes.Buffer
	binary.Write(&out, binary.LittleEndian, [3]uint16{0, 1, uint16(len(imgs))})
	var blobs [][]byte
	offset := 6 + 16*len(imgs)
	for _, im := range imgs {
		data := pngBytes(im)
		blobs = append(blobs, data)
		w := im.Bounds().Dx()
		b := byte(w)
		if w >= 256 {
			b = 0
		}
		out.Write([]byte{b, b, 0, 0})
		binary.Write(&out, binary.LittleEndian, uint16(1))
		binary.Write(&out, binary.LittleEndian, uint16(32))
		binary.Write(&out, binary.LittleEndian, uint32(len(data)))
		binary.Write(&out, binary.LittleEndian, uint32(offset))
		offset += len(data)
	}
	for _, b := range blobs {
		out.Write(b)
	}
	return out.Bytes()
}

func write(path string, data []byte) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		log.Fatal(err)
	}
	log.Println("wrote", path)
}

func main() {
	big := render()
	var imgs []*image.RGBA
	for _, n := range []int{16, 20, 24, 32, 40, 48, 64, 128, 256} {
		imgs = append(imgs, scale(big, n))
	}
	icoData := ico(imgs)
	write("internal/ui/assets/beamwg.ico", icoData)
	write("packaging/windows/beamwg.ico", icoData)
	write("packaging/windows/beamwg-256.png", pngBytes(imgs[len(imgs)-1]))
	write("internal/ui/web/icon-192.png", pngBytes(scale(big, 192)))
	write("internal/ui/web/favicon.png", pngBytes(scale(big, 64)))
}
