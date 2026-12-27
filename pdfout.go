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

// writePDF puts each landscape image on its own page.
func writePDF(images []*image.Gray) ([]byte, error) {
	var buf bytes.Buffer
	var offsets []int
	obj := func(format string, args ...any) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n", len(offsets))
		fmt.Fprintf(&buf, format, args...)
		buf.WriteString("\nendobj\n")
	}

	buf.WriteString("%PDF-1.6\n%\xe2\xe3\xcf\xd3\n")
	// PrintScaling None asks print dialogs not to shrink the page.
	obj("<< /Type /Catalog /Pages 2 0 R /ViewerPreferences << /PrintScaling /None >> >>")
	var kids bytes.Buffer
	for i := range images {
		fmt.Fprintf(&kids, "%d 0 R ", 3+3*i)
	}
	obj("<< /Type /Pages /Count %d /Kids [ %s] >>", len(images), kids.String())

	for i, img := range images {
		w, h := img.Rect.Dx(), img.Rect.Dy()
		scale := fitScale(float64(w), float64(h))
		dw, dh := float64(w)*scale, float64(h)*scale
		content := fmt.Sprintf("q %.4f 0 0 %.4f %.4f %.4f cm /Label Do Q", dw, dh, (pageW-dw)/2, (halfH-dh)/2)

		var pix bytes.Buffer
		zw := zlib.NewWriter(&pix)
		for y := range h {
			if _, err := zw.Write(img.Pix[y*img.Stride:][:w]); err != nil {
				return nil, err
			}
		}
		if err := zw.Close(); err != nil {
			return nil, err
		}

		n := 3 + 3*i
		obj("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /XObject << /Label %d 0 R >> >> /Contents %d 0 R >>", n+2, n+1)
		obj("<< /Length %d >>\nstream\n%s\nendstream", len(content), content)
		obj("<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceGray /BitsPerComponent 8 /Filter /FlateDecode /Length %d >>\nstream\n%s\nendstream", w, h, pix.Len(), pix.Bytes())
	}

	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xref)
	return buf.Bytes(), nil
}
