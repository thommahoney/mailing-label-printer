package main

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"image"
	"math"
)

// Output geometry in points: US Letter, label centred in the bottom half with
// a quarter-inch margin, which laser printers can't print into anyway.
const (
	pageW, pageH = 612.0, 792.0
	halfH        = pageH / 2
	margin       = 18.0
)

// fitScale is the factor that makes a w x h label, in either orientation, fill
// the printable part of a half sheet.
func fitScale(w, h float64) float64 {
	long, short := math.Max(w, h), math.Min(w, h)
	return math.Min((pageW-2*margin)/long, (halfH-2*margin)/short)
}

// pdfWriter builds the output one label at a time, so only one full-size
// image is in memory at once.
type pdfWriter struct {
	buf     bytes.Buffer
	offsets []int // of object n+1
	pages   int
}

func newPDFWriter() *pdfWriter {
	w := &pdfWriter{offsets: make([]int, 2)} // the catalog and page tree come last
	w.buf.WriteString("%PDF-1.6\n%\xe2\xe3\xcf\xd3\n")
	return w
}

// begin starts object n. The caller ends it with "endobj".
func (w *pdfWriter) begin(n int) {
	for len(w.offsets) < n {
		w.offsets = append(w.offsets, 0)
	}
	w.offsets[n-1] = w.buf.Len()
	fmt.Fprintf(&w.buf, "%d 0 obj\n", n)
}

func (w *pdfWriter) obj(n int, format string, args ...any) {
	w.begin(n)
	fmt.Fprintf(&w.buf, format, args...)
	w.buf.WriteString("\nendobj\n")
}

// add puts a landscape image on a page of its own.
func (w *pdfWriter) add(img *image.Gray) error {
	width, height := img.Rect.Dx(), img.Rect.Dy()
	scale := fitScale(float64(width), float64(height))
	dw, dh := float64(width)*scale, float64(height)*scale
	content := fmt.Sprintf("q %.4f 0 0 %.4f %.4f %.4f cm /Label Do Q", dw, dh, (pageW-dw)/2, (halfH-dh)/2)

	var pix bytes.Buffer
	zw := zlib.NewWriter(&pix)
	for y := range height {
		if _, err := zw.Write(img.Pix[y*img.Stride:][:width]); err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}

	n := 3 + 3*w.pages
	w.pages++
	w.obj(n, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /XObject << /Label %d 0 R >> >> /Contents %d 0 R >>", n+2, n+1)
	w.obj(n+1, "<< /Length %d >>\nstream\n%s\nendstream", len(content), content)
	w.begin(n + 2)
	fmt.Fprintf(&w.buf, "<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceGray /BitsPerComponent 8 /Filter /FlateDecode /Length %d >>\nstream\n", width, height, pix.Len())
	w.buf.Write(pix.Bytes())
	w.buf.WriteString("\nendstream\nendobj\n")
	return nil
}

func (w *pdfWriter) finish() []byte {
	// PrintScaling None asks print dialogs not to shrink the page.
	w.obj(1, "<< /Type /Catalog /Pages 2 0 R /ViewerPreferences << /PrintScaling /None >> >>")
	var kids bytes.Buffer
	for i := range w.pages {
		fmt.Fprintf(&kids, "%d 0 R ", 3+3*i)
	}
	w.obj(2, "<< /Type /Pages /Count %d /Kids [ %s] >>", w.pages, kids.String())

	xref := w.buf.Len()
	fmt.Fprintf(&w.buf, "xref\n0 %d\n0000000000 65535 f \n", len(w.offsets)+1)
	for _, off := range w.offsets {
		fmt.Fprintf(&w.buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&w.buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(w.offsets)+1, xref)
	return w.buf.Bytes()
}
