package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/oned"
	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

const testDPI = 200

// sheet is a page under construction, measured in inches.
type sheet struct {
	*image.Gray
	t *testing.T
}

func newSheet(t *testing.T, w, h float64) sheet {
	s := sheet{image.NewGray(image.Rect(0, 0, px(w), px(h))), t}
	draw.Draw(s, s.Rect, image.White, image.Point{}, draw.Src)
	return s
}

func px(in float64) int { return int(math.Round(in * testDPI)) }

func inches(x, y, w, h float64) image.Rectangle {
	return image.Rect(px(x), px(y), px(x+w), px(y+h))
}

func (s sheet) fill(x, y, w, h float64) {
	draw.Draw(s, inches(x, y, w, h), image.Black, image.Point{}, draw.Src)
}

func (s sheet) box(x, y, w, h float64) {
	const t = 0.02
	s.fill(x, y, w, t)
	s.fill(x, y+h-t, w, t)
	s.fill(x, y, t, h)
	s.fill(x+w-t, y, t, h)
}

func (s sheet) text(x, y, size float64, str string) {
	f, err := opentype.Parse(goregular.TTF)
	if err != nil {
		s.t.Fatal(err)
	}
	face, err := opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: testDPI})
	if err != nil {
		s.t.Fatal(err)
	}
	d := font.Drawer{Dst: s, Src: image.Black, Face: face, Dot: fixed.P(px(x), px(y))}
	d.DrawString(str)
}

func (s sheet) barcode(x, y, w, h float64, value string) {
	m, err := oned.NewCode128Writer().Encode(value, gozxing.BarcodeFormat_CODE_128, px(w), px(h), nil)
	if err != nil {
		s.t.Fatal(err)
	}
	for j := range m.GetHeight() {
		for i := range m.GetWidth() {
			if m.Get(i, j) {
				s.SetGray(px(x)+i, px(y)+j, color.Gray{})
			}
		}
	}
}

func (s sheet) paragraph(x, y float64, lines int) {
	for i := range lines {
		s.text(x, y+float64(i)*0.17, 9, "Fold this page along the line and place it in a pouch on the package, step "+fmt.Sprint(i+1))
	}
}

// An invented number with a valid check digit.
const tracking = "9400123456789012345674"

// label draws a 4x6 portrait label and returns its true extent.
func (s sheet) label(x, y float64, framed bool) image.Rectangle {
	if framed {
		s.box(x, y, 4, 6)
	} else {
		s.fill(x, y, 4, 0.03)
		s.fill(x, y+5.95, 4, 0.05)
	}
	s.text(x+0.15, y+0.9, 48, "P")
	s.text(x+1.6, y+0.4, 9, "US POSTAGE PAID")
	s.fill(x, y+1.2, 4, 0.02)
	s.text(x+0.5, y+1.45, 14, "PRIORITY MAIL")
	s.fill(x, y+1.6, 4, 0.02)
	s.text(x+0.15, y+1.85, 8, "RETURNS DEPT, 100 MAIN ST")
	s.text(x+0.6, y+2.9, 11, "SHIP TO: WAREHOUSE 7")
	s.text(x+0.6, y+3.1, 11, "200 INDUSTRIAL WAY")
	s.text(x+0.6, y+3.3, 11, "COLUMBUS OH 43004")
	s.fill(x, y+3.8, 4, 0.04)
	s.text(x+1.1, y+4.05, 10, "TRACKING #")
	s.barcode(x+0.2, y+4.2, 3.6, 0.9, tracking)
	s.text(x+0.8, y+5.3, 10, tracking)
	s.fill(x, y+5.45, 4, 0.04)
	s.text(x+0.15, y+5.75, 8, "REF 12345")
	return inches(x, y, 4, 6)
}

// place draws src onto s with its corner at x, y.
func (s sheet) place(src *image.Gray, x, y float64) image.Rectangle {
	r := src.Rect.Add(image.Pt(px(x), px(y)))
	draw.Draw(s, r, src, image.Point{}, draw.Src)
	return r
}

type testCase struct {
	name  string
	ppi   float64
	build func(t *testing.T) (*image.Gray, image.Rectangle)
}

func cases() []testCase {
	sideways := func(t *testing.T, framed bool) *image.Gray {
		l := newSheet(t, 4, 6)
		l.label(0, 0, framed)
		return landscape(l.Gray)
	}
	list := []testCase{
		{"instructions below, sideways label", testDPI, func(t *testing.T) (*image.Gray, image.Rectangle) {
			s := newSheet(t, 8.5, 11)
			r := s.place(sideways(t, false), 1.2, 0.6)
			for x := 0.3; x < 8.2; x += 0.2 {
				s.fill(x, 5.5, 0.1, 0.015)
			}
			s.text(3.7, 5.7, 9, "FOLD HERE")
			s.paragraph(0.7, 6.2, 12)
			return s.Gray, r
		}},
		{"framed label over receipt", testDPI, func(t *testing.T) (*image.Gray, image.Rectangle) {
			s := newSheet(t, 8.5, 11)
			s.text(1.2, 0.4, 12, "Click-N-Ship Label Record")
			r := s.place(sideways(t, true), 1.2, 0.5)
			s.text(1.2, 5.0, 12, "Instructions")
			s.paragraph(1.2, 5.3, 9)
			s.box(1, 7.4, 6.5, 2.6)
			s.paragraph(1.2, 7.7, 10)
			return s.Gray, r
		}},
		{"portrait label in corner, text beside and below", testDPI, func(t *testing.T) (*image.Gray, image.Rectangle) {
			s := newSheet(t, 8.5, 11)
			r := s.label(0.4, 0.4, false)
			s.text(4.8, 1, 10, "After printing this label:")
			for i := range 8 {
				s.text(4.8, 1.3+float64(i)*0.2, 9, "Use the print button on this page")
			}
			s.paragraph(0.4, 6.9, 14)
			return s.Gray, r
		}},
		{"return slip with its own barcode", testDPI, func(t *testing.T) (*image.Gray, image.Rectangle) {
			s := newSheet(t, 8.5, 11)
			s.text(0.5, 0.6, 14, "Return authorization slip: put this inside the box")
			s.barcode(0.5, 0.8, 3, 0.6, "RMA00112233")
			s.paragraph(0.5, 1.7, 5)
			for x := 0.3; x < 8.2; x += 0.2 {
				s.fill(x, 3, 0.1, 0.015)
			}
			return s.Gray, s.label(2.2, 3.6, true)
		}},
		{"text tight above and below", testDPI, func(t *testing.T) (*image.Gray, image.Rectangle) {
			s := newSheet(t, 8.5, 11)
			s.paragraph(1.5, 0.6, 3)
			r := s.label(2, 1.15, false)
			s.paragraph(1.5, 7.38, 4)
			return s.Gray, r
		}},
		{"label sized page", testDPI, func(t *testing.T) (*image.Gray, image.Rectangle) {
			s := newSheet(t, 4.25, 6.25)
			return s.Gray, s.label(0.125, 0.125, false)
		}},
		{"plain label image", 0, func(t *testing.T) (*image.Gray, image.Rectangle) {
			s := newSheet(t, 4.2, 6.2)
			return s.Gray, s.label(0.1, 0.1, false)
		}},
		{"image with caption above and below", 0, func(t *testing.T) (*image.Gray, image.Rectangle) {
			s := newSheet(t, 5, 8)
			s.text(0.5, 0.4, 11, "Your return label is ready to print")
			r := s.label(0.5, 0.7, false)
			s.text(0.5, 7.1, 9, "Questions? Contact customer service.")
			s.text(0.5, 7.3, 9, "Label expires in 30 days.")
			return s.Gray, r
		}},
		{"screenshot on dark background", 0, func(t *testing.T) (*image.Gray, image.Rectangle) {
			s := newSheet(t, 9, 7.5)
			draw.Draw(s, s.Rect, image.NewUniform(color.Gray{Y: 60}), image.Point{}, draw.Src)
			p := newSheet(t, 4.4, 6.4)
			p.label(0.2, 0.2, false)
			s.place(p.Gray, 2.3, 0.5)
			return s.Gray, inches(2.5, 0.7, 4, 6)
		}},
	}
	// The same Letter pages must work as images, with no known resolution.
	for _, c := range list[:5] {
		c.name += " (image)"
		c.ppi = 0
		list = append(list, c)
	}
	return list
}

func TestFindLabel(t *testing.T) {
	for _, c := range cases() {
		t.Run(c.name, func(t *testing.T) {
			page, want := c.build(t)
			for turn := range 2 {
				d, ok := findLabel(page, c.ppi)
				if !ok {
					t.Fatal("nothing found")
				}
				tol := px(0.06)
				g := d.Rect
				if abs(g.Min.X-want.Min.X) > tol || abs(g.Min.Y-want.Min.Y) > tol || abs(g.Max.X-want.Max.X) > tol || abs(g.Max.Y-want.Max.Y) > tol {
					t.Errorf("turn %d: got %v want %v (score %.2f)", turn, g, want, d.Score)
				}
				if !d.Barcode {
					t.Errorf("turn %d: barcode not recognised", turn)
				}
				// Repeat with the page on its side.
				W := page.Rect.Dx()
				if W >= page.Rect.Dy() {
					break
				}
				page = landscape(page)
				want = image.Rect(want.Min.Y, W-want.Max.X, want.Max.Y, W-want.Min.X)
			}
		})
	}
}

func abs(v int) int { return max(v, -v) }

// TestConvert checks finished pages: the label is entirely in the bottom half,
// large, and its barcode still scans.
func TestConvert(t *testing.T) {
	conv, err := NewConverter()
	if err != nil {
		t.Fatal(err)
	}
	defer conv.Close()
	for _, c := range cases() {
		t.Run(c.name, func(t *testing.T) {
			page, _ := c.build(t)
			var in []byte
			if c.ppi > 0 {
				in = pdfPage(t, page)
			} else {
				var buf bytes.Buffer
				if err := png.Encode(&buf, page); err != nil {
					t.Fatal(err)
				}
				in = buf.Bytes()
			}
			out, pages, err := conv.Convert(context.Background(), in)
			if err != nil || pages != 1 {
				t.Fatalf("pages=%d err=%v", pages, err)
			}
			checkSheet(t, conv, out)
		})
	}
}

func checkSheet(t *testing.T, conv *Converter, pdf []byte) {
	t.Helper()
	inst, err := conv.pool.GetInstance(10e9)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	doc, err := inst.OpenDocument(openRequest(pdf))
	if err != nil {
		t.Fatal(err)
	}
	img, err := renderPDF(inst, doc.Document, 0, 300, nil)
	if err != nil {
		t.Fatal(err)
	}
	if dir := os.Getenv("OUT"); dir != "" {
		f, err := os.Create(filepath.Join(dir, filepath.Base(t.Name())+".png"))
		if err == nil {
			_ = png.Encode(f, img)
			f.Close()
		}
	}
	if abs(img.Rect.Dx()-2550) > 1 || abs(img.Rect.Dy()-3300) > 1 {
		t.Fatalf("page is %v, want Letter", img.Rect)
	}
	ink, _ := newInkGrid(img).content()
	step := newInkGrid(img).step
	if top := ink.Min.Y * step; top < 1650+60 {
		t.Errorf("ink starts at y=%d, inside the top label or its margin", top)
	}
	if w, h := ink.Dx()*step, ink.Dy()*step; w < 2100 || h < 1400 {
		t.Errorf("label is only %dx%d px at 300 dpi", w, h)
	}
	// The label is sideways, so turn it upright to scan.
	for range 4 {
		bmp, err := gozxing.NewBinaryBitmapFromImage(img)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := oned.NewCode128Reader().Decode(bmp, map[gozxing.DecodeHintType]any{gozxing.DecodeHintType_TRY_HARDER: true}); err == nil {
			if res.GetText() != tracking {
				t.Errorf("barcode reads %q", res.GetText())
			}
			return
		}
		img = quarterTurn(img)
	}
	t.Error("barcode does not scan")
}

func quarterTurn(src *image.Gray) *image.Gray {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	dst := image.NewGray(image.Rect(0, 0, h, w))
	for y := range h {
		for x := range w {
			dst.Pix[x*dst.Stride+(h-1-y)] = src.Pix[y*src.Stride+x]
		}
	}
	return dst
}
