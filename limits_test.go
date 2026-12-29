package main

import (
	"context"
	"errors"
	"image"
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
