package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"image"
	"testing"
	"time"

	"github.com/klippa-app/go-pdfium/requests"
)

func openRequest(pdf []byte) *requests.OpenDocument { return &requests.OpenDocument{File: &pdf} }

// pdfPages builds a PDF whose pages are exactly the size of each image.
func pdfPages(t *testing.T, rotate int, pages ...*image.Gray) []byte {
	t.Helper()
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	kids := ""
	for i := range pages {
		kids += fmt.Sprintf("%d 0 R ", 3+3*i)
	}
	fmt.Fprintf(&b, "2 0 obj\n<< /Type /Pages /Count %d /Kids [%s] >>\nendobj\n", len(pages), kids)
	for i, p := range pages {
		n := 3 + 3*i
		w, h := float64(p.Rect.Dx())*72/testDPI, float64(p.Rect.Dy())*72/testDPI
		var pix bytes.Buffer
		z := zlib.NewWriter(&pix)
		_, _ = z.Write(p.Pix)
		_ = z.Close()
		c := fmt.Sprintf("%f 0 0 %f 0 0 cm /I Do", w, h)
		fmt.Fprintf(&b, "%d 0 obj\n<< /Type /Page /Parent 2 0 R /Rotate %d /MediaBox [0 0 %f %f] /Resources << /XObject << /I %d 0 R >> >> /Contents %d 0 R >>\nendobj\n", n, rotate, w, h, n+2, n+1)
		fmt.Fprintf(&b, "%d 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", n+1, len(c), c)
		fmt.Fprintf(&b, "%d 0 obj\n<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceGray /BitsPerComponent 8 /Filter /FlateDecode /Length %d >>\nstream\n%s\nendstream\nendobj\n", n+2, p.Rect.Dx(), p.Rect.Dy(), pix.Len(), pix.Bytes())
	}
	b.WriteString("trailer\n<< /Root 1 0 R >>\n%%EOF\n")
	return b.Bytes()
}

func pdfPage(t *testing.T, p *image.Gray) []byte { return pdfPages(t, 0, p) }

func TestPagesAndErrors(t *testing.T) {
	conv, err := NewConverter()
	if err != nil {
		t.Fatal(err)
	}
	defer conv.Close()
	ctx := context.Background()

	page, _ := cases()[0].build(t)
	receipt := newSheet(t, 8.5, 11)
	receipt.paragraph(1, 1, 30)
	blank := newSheet(t, 8.5, 11)

	// Receipts and blank pages must not use up a label.
	out, n, err := conv.Convert(ctx, pdfPages(t, 0, receipt.Gray, page, blank.Gray))
	if err != nil || n != 1 {
		t.Fatalf("receipt+label: pages=%d err=%v", n, err)
	}
	checkSheet(t, conv, out)

	if _, n, err = conv.Convert(ctx, pdfPages(t, 0, page, page)); err != nil || n != 2 {
		t.Fatalf("two labels: pages=%d err=%v", n, err)
	}

	out, n, err = conv.Convert(ctx, pdfPages(t, 90, page))
	if err != nil || n != 1 {
		t.Fatalf("rotated page: pages=%d err=%v", n, err)
	}
	checkSheet(t, conv, out)

	for name, in := range map[string][]byte{
		"blank": pdfPage(t, blank.Gray), "empty": nil, "text": []byte("hello"), "broken pdf": []byte("%PDF-1.4 nope"),
	} {
		var ue userError
		if _, _, err := conv.Convert(ctx, in); !errors.As(err, &ue) {
			t.Errorf("%s: got %v, want a user-facing error", name, err)
		}
	}
}

// A conversion that is cut off must not leave the PDF engine unusable.
func TestInterruptedConversionRecovers(t *testing.T) {
	conv, err := NewConverter()
	if err != nil {
		t.Fatal(err)
	}
	defer conv.Close()
	page, _ := cases()[0].build(t)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, _, err := conv.Convert(ctx, pdfPages(t, 0, page, page, page, page)); err == nil {
		t.Fatal("a conversion outlived its context")
	}
	if _, n, err := conv.Convert(context.Background(), pdfPage(t, page)); err != nil || n != 1 {
		t.Fatalf("after an interrupted conversion: pages=%d err=%v", n, err)
	}
}
