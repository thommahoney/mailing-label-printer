package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
	"time"
)

func TestConversionTimeout(t *testing.T) {
	conv, err := NewConverter()
	if err != nil {
		t.Fatal(err)
	}
	defer conv.Close()
	page, _ := cases()[0].build(t)

	conv.timeout = 100 * time.Millisecond
	var ue userError
	_, _, err = conv.Convert(context.Background(), pdfPages(t, 0, page, page, page, page))
	if !errors.As(err, &ue) || !strings.Contains(ue.Error(), "too long") {
		t.Fatalf("slow conversion: got %v, want the too-long message", err)
	}
	conv.timeout = convertTimeout
	if _, n, err := conv.Convert(context.Background(), pdfPage(t, page)); err != nil || n != 1 {
		t.Fatalf("after a timed-out conversion: pages=%d err=%v", n, err)
	}
}

func TestRasterBudget(t *testing.T) {
	page, _ := cases()[0].build(t)
	receipt := newSheet(t, 8.5, 11)
	receipt.paragraph(1, 1, 30)
	count := func(pages ...*image.Gray) (n int, err error) {
		err = labelsFromRaster(context.Background(), encodeRaster(true, 8, pages...), func(*image.Gray) error {
			n++
			return nil
		})
		return n, err
	}
	if n, err := count(page); err != nil || n != 1 {
		t.Fatalf("one label: %d labels, err=%v", n, err)
	}

	// Room for one label's crop, measured before it is enlarged for printing.
	found, _ := findLabel(page, testDPI)
	defer func(old int) { maxKeptPixels = old }(maxKeptPixels)
	maxKeptPixels = found.Rect.Dx() * found.Rect.Dy()

	// Pages that won't be printed don't use up the budget.
	if n, err := count(receipt.Gray, page, receipt.Gray); err != nil || n != 1 {
		t.Errorf("receipts around a label: %d labels, err=%v", n, err)
	}
	var ue userError
	if _, err := count(page, page); !errors.As(err, &ue) || !strings.Contains(ue.Error(), "too large") {
		t.Errorf("two labels over budget: got %v, want the too-large message", err)
	}
}

// engineless converts images, which never touch the PDF engine.
func engineless() *Converter {
	return &Converter{sem: make(chan struct{}, 1), timeout: time.Minute}
}

// Images of a few pixels once made detection index out of range, which took
// the whole printer down.
func TestTinyImages(t *testing.T) {
	conv := engineless()
	for w := 1; w <= 12; w++ {
		for h := 1; h <= 12; h++ {
			img := image.NewGray(image.Rect(0, 0, w, h))
			for i := range img.Pix {
				if i < len(img.Pix)/2 {
					img.Pix[i] = 0xff
				}
			}
			var buf bytes.Buffer
			if err := png.Encode(&buf, img); err != nil {
				t.Fatal(err)
			}
			_, _, err := conv.Convert(context.Background(), buf.Bytes())
			var ue userError
			if err != nil && !errors.As(err, &ue) {
				t.Fatalf("%dx%d image: %v", w, h, err)
			}
		}
	}
	// A very wide page at a low resolution has the same coarse grid.
	wide := image.NewGray(image.Rect(0, 0, 100000, 200))
	for i := range wide.Pix {
		wide.Pix[i] = 0xff
	}
	for y := range 200 {
		for x := 50000; x < 100000; x++ {
			wide.SetGray(x, y, color.Gray{})
		}
	}
	findLabel(wide, 50)
}

// A panic while converting costs that conversion and nothing else.
func TestConversionPanicIsContained(t *testing.T) {
	conv := engineless() // has no PDF engine, so a PDF makes it panic
	for range 2 {        // twice: the first must not leave the converter locked
		_, _, err := conv.Convert(context.Background(), []byte("%PDF-1.4"))
		var ue userError
		if err == nil || errors.As(err, &ue) {
			t.Fatalf("got %v, want an internal error", err)
		}
	}
}
