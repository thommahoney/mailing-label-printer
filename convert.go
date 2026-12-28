package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"time"

	pdfium "github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	pdfiumerrors "github.com/klippa-app/go-pdfium/errors"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

const (
	maxPages    = 20
	maxPixels   = 50_000_000 // per image or raster page
	analysisDPI = 200
	outputDPI   = 600

	// convertTimeout bounds one conversion, so a file that makes the PDF
	// engine spin can't block every later job.
	convertTimeout = 2 * time.Minute
)

// userError is a problem with the upload that is safe and useful to show.
type userError string

func (e userError) Error() string { return string(e) }

const errBlank = userError("No label found: the file looks blank.")

// Converter turns uploads into printable PDFs, one at a time.
type Converter struct {
	pool pdfium.Pool
	sem  chan struct{}
}

func NewConverter() (*Converter, error) {
	pool, err := webassembly.Init(webassembly.Config{
		MinIdle: 0, MaxIdle: 1, MaxTotal: 1,
		// Exception handling is what the bundled engine needs; closing on
		// context done is what lets Kill interrupt a stuck render.
		RuntimeConfig: wazero.NewRuntimeConfig().
			WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling).
			WithCloseOnContextDone(true),
	})
	if err != nil {
		return nil, err
	}
	return &Converter{pool: pool, sem: make(chan struct{}, 1)}, nil
}

func (c *Converter) Close() { _ = c.pool.Close() }

// Convert returns a US Letter PDF and its page count.
func (c *Converter) Convert(ctx context.Context, data []byte) ([]byte, int, error) {
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, convertTimeout)
	defer cancel()

	var labels []*image.Gray
	var err error
	if bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-")) {
		labels, err = c.labelsFromPDF(ctx, data)
	} else if isRaster(data) {
		labels, err = labelsFromRaster(ctx, data)
	} else {
		labels, err = labelsFromImage(data)
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && parent.Err() == nil {
			return nil, 0, userError("That file took too long to process.")
		}
		return nil, 0, err
	}
	for i := range labels {
		labels[i] = landscape(labels[i])
	}
	out, err := writePDF(labels)
	return out, len(labels), err
}

func labelsFromImage(data []byte) ([]*image.Gray, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, userError("That file type isn't supported. Use a PDF, PNG, JPG, GIF, WebP, TIFF or BMP.")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxPixels/cfg.Height {
		return nil, userError("That image has too many pixels to process.")
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, userError("That image is damaged and couldn't be read.")
	}
	gray := toGray(src)
	found, ok := findLabel(gray, 0)
	if !ok {
		return nil, errBlank
	}
	return []*image.Gray{upscale(cropGray(gray, found.Rect))}, nil
}

func (c *Converter) labelsFromPDF(ctx context.Context, data []byte) ([]*image.Gray, error) {
	inst, err := c.pool.GetInstance(30 * time.Second)
	if err != nil {
		return nil, fmt.Errorf("pdf engine: %w", err)
	}
	// The engine's calls can't be interrupted, so when ctx ends the instance
	// is killed and the pool makes a new one for the next job.
	stop := context.AfterFunc(ctx, func() { _ = inst.Kill() })
	defer func() {
		if stop() {
			_ = inst.Close()
		}
	}()

	doc, err := inst.OpenDocument(&requests.OpenDocument{File: &data})
	if err != nil {
		if errors.Is(err, pdfiumerrors.ErrPassword) {
			return nil, userError("That PDF is password protected. Save an unlocked copy and try again.")
		}
		return nil, userError("That PDF is damaged and couldn't be read.")
	}
	count, err := inst.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
	if err != nil {
		return nil, err
	}
	if count.PageCount > maxPages {
		return nil, userError(fmt.Sprintf("That PDF has %d pages; the limit is %d.", count.PageCount, maxPages))
	}

	var hits []detection
	for i := range count.PageCount {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		size, err := inst.FPDF_GetPageSizeByIndex(&requests.FPDF_GetPageSizeByIndex{Document: doc.Document, Index: i})
		if err != nil {
			return nil, err
		}
		if size.Width <= 0 || size.Height <= 0 {
			continue
		}
		// Oversized pages are analysed at a lower resolution, not refused.
		dpi := min(analysisDPI, int(4400*72/math.Max(size.Width, size.Height)))
		if dpi < 10 {
			return nil, userError("That PDF's page is too large to process.")
		}
		page, err := renderPDF(inst, doc.Document, i, dpi, nil)
		if err != nil {
			return nil, err
		}
		if d, ok := findLabel(page, float64(dpi)); ok {
			// Pixels to points, for the full-resolution render below.
			d.points = [4]float64{
				float64(d.Rect.Min.X) * 72 / float64(dpi), float64(d.Rect.Min.Y) * 72 / float64(dpi),
				float64(d.Rect.Dx()) * 72 / float64(dpi), float64(d.Rect.Dy()) * 72 / float64(dpi),
			}
			d.page = i
			hits = append(hits, d)
		}
	}
	if len(hits) == 0 {
		return nil, errBlank
	}

	var out []*image.Gray
	for _, h := range chooseLabels(hits) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p := h.points
		dpi := int(math.Ceil(outputDPI * fitScale(p[2], p[3])))
		img, err := renderPDF(inst, doc.Document, h.page, max(dpi, 10), &requests.RenderPageCrop{X: p[0], Y: p[1], Width: p[2], Height: p[3]})
		if err != nil {
			return nil, err
		}
		out = append(out, img)
	}
	return out, nil
}

// chooseLabels keeps the pages that clearly hold a label, so receipts and
// instructions don't use up label stock. If none is clear, it takes the best.
func chooseLabels(hits []detection) []detection {
	var keep []detection
	best := hits[0]
	for _, h := range hits {
		if h.Barcode && h.Score >= 0.5 {
			keep = append(keep, h)
		}
		if h.Score > best.Score {
			best = h
		}
	}
	if len(keep) == 0 {
		keep = append(keep, best)
	}
	return keep
}

func renderPDF(inst pdfium.Pdfium, doc references.FPDF_DOCUMENT, page, dpi int, crop *requests.RenderPageCrop) (*image.Gray, error) {
	res, err := inst.RenderPageInDPI(&requests.RenderPageInDPI{
		Page:        requests.Page{ByIndex: &requests.PageByIndex{Document: doc, Index: page}},
		DPI:         dpi,
		RenderFlags: enums.FPDF_RENDER_FLAG_ANNOT,
		Crop:        crop,
		ImageFormat: requests.RenderImageFormatGrayscale,
	})
	if err != nil {
		return nil, fmt.Errorf("rendering page %d: %w", page+1, err)
	}
	defer res.Cleanup()
	// The engine owns the returned pixels until Cleanup, so copy them.
	return toGray(res.Result.RenderedImage), nil
}

// toGray flattens onto white and returns a zero-origin copy.
func toGray(src image.Image) *image.Gray {
	b := src.Bounds()
	dst := image.NewGray(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Rect, image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(dst, dst.Rect, src, b.Min, draw.Over)
	return dst
}

func cropGray(src *image.Gray, r image.Rectangle) *image.Gray {
	r = r.Intersect(src.Rect)
	dst := image.NewGray(image.Rect(0, 0, r.Dx(), r.Dy()))
	draw.Draw(dst, dst.Rect, src, r.Min, draw.Src)
	return dst
}

// upscale repeats pixels of low-resolution images by a whole number, so PDF
// viewers don't blur barcode edges when they enlarge them.
func upscale(src *image.Gray) *image.Gray {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	dpi := 72 / fitScale(float64(w), float64(h))
	k := int(math.Ceil(outputDPI / dpi))
	if k <= 1 {
		return src
	}
	dst := image.NewGray(image.Rect(0, 0, w*k, h*k))
	for y := range h {
		row := dst.Pix[y*k*dst.Stride:][:w*k]
		for x := range w {
			v := src.Pix[y*src.Stride+x]
			for i := range k {
				row[x*k+i] = v
			}
		}
		for i := 1; i < k; i++ {
			copy(dst.Pix[(y*k+i)*dst.Stride:][:w*k], row)
		}
	}
	return dst
}

// landscape turns portrait labels a quarter turn, to match the half sheet.
func landscape(src *image.Gray) *image.Gray {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	if w >= h {
		return src
	}
	dst := image.NewGray(image.Rect(0, 0, h, w))
	for y := range h {
		for x := range w {
			dst.Pix[(w-1-x)*dst.Stride+y] = src.Pix[y*src.Stride+x]
		}
	}
	return dst
}
