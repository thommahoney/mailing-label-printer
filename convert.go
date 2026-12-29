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
	"log"
	"math"
	"runtime/debug"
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
	pool    pdfium.Pool
	sem     chan struct{}
	timeout time.Duration
}

func NewConverter() (*Converter, error) {
	pool, err := webassembly.Init(webassembly.Config{
		MinIdle: 0, MaxIdle: 1, MaxTotal: 1,
		// Exception handling is what the bundled engine needs; closing on
		// context done is what lets Kill interrupt a stuck render.
		RuntimeConfig: wazero.NewRuntimeConfig().
			WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling).
			WithCloseOnContextDone(true),
		// The engine reads uploads from memory, so it gets no files at all;
		// the default would mount the whole filesystem.
		FSConfig: wazero.NewFSConfig(),
	})
	if err != nil {
		return nil, err
	}
	return &Converter{pool: pool, sem: make(chan struct{}, 1), timeout: convertTimeout}, nil
}

// Close waits briefly for a conversion in progress, which ends once its
// context does, so the engine isn't closed underneath it.
func (c *Converter) Close() {
	select {
	case c.sem <- struct{}{}:
	case <-time.After(5 * time.Second):
	}
	_ = c.pool.Close()
}

// Convert returns a US Letter PDF and its page count.
func (c *Converter) Convert(ctx context.Context, data []byte) (pdf []byte, pages int, err error) {
	// Uploads reach decoders and detection code that may have bugs. One that
	// panics must cost this conversion, not the print queue.
	defer func() {
		if r := recover(); r != nil {
			log.Printf("conversion panicked: %v\n%s", r, debug.Stack())
			pdf, pages, err = nil, 0, fmt.Errorf("conversion panicked: %v", r)
		}
	}()
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	// Each label is written out as it is produced, so full-size images
	// aren't all held at once.
	w := newPDFWriter()
	emit := func(label *image.Gray) error { return w.add(landscape(label)) }
	if bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-")) {
		err = c.labelsFromPDF(ctx, data, emit)
	} else if isRaster(data) {
		err = labelsFromRaster(ctx, data, emit)
	} else {
		err = labelsFromImage(data, emit)
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && parent.Err() == nil {
			return nil, 0, userError("That file took too long to process.")
		}
		return nil, 0, err
	}
	return w.finish(), w.pages, nil
}

func labelsFromImage(data []byte, emit func(*image.Gray) error) error {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return userError("That file type isn't supported. Use a PDF, PNG, JPG, GIF, WebP, TIFF or BMP.")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxPixels/cfg.Height {
		return userError("That image has too many pixels to process.")
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return userError("That image is damaged and couldn't be read.")
	}
	gray := toGray(src)
	found, ok := findLabel(gray, 0)
	if !ok {
		return errBlank
	}
	return emit(upscale(cropGray(gray, found.Rect)))
}

func (c *Converter) labelsFromPDF(ctx context.Context, data []byte, emit func(*image.Gray) error) error {
	inst, err := c.pool.GetInstance(30 * time.Second)
	if err != nil {
		return fmt.Errorf("pdf engine: %w", err)
	}
	// The engine's calls can't be interrupted, so when ctx ends the instance
	// is killed and the pool makes a new one for the next job.
	killed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(killed)
		_ = inst.Kill()
	})
	defer func() {
		if stop() {
			_ = inst.Close()
		} else {
			<-killed
		}
	}()

	doc, err := inst.OpenDocument(&requests.OpenDocument{File: &data})
	if err != nil {
		if errors.Is(err, pdfiumerrors.ErrPassword) {
			return userError("That PDF is password protected. Save an unlocked copy and try again.")
		}
		return userError("That PDF is damaged and couldn't be read.")
	}
	count, err := inst.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
	if err != nil {
		return err
	}
	if count.PageCount > maxPages {
		return userError(fmt.Sprintf("That PDF has %d pages; the limit is %d.", count.PageCount, maxPages))
	}

	var hits []detection
	for i := range count.PageCount {
		if err := ctx.Err(); err != nil {
			return err
		}
		size, err := inst.FPDF_GetPageSizeByIndex(&requests.FPDF_GetPageSizeByIndex{Document: doc.Document, Index: i})
		if err != nil {
			return err
		}
		if size.Width <= 0 || size.Height <= 0 {
			continue
		}
		// Oversized pages are analysed at a lower resolution, not refused.
		dpi := min(analysisDPI, int(4400*72/math.Max(size.Width, size.Height)))
		if dpi < 10 {
			return userError("That PDF's page is too large to process.")
		}
		page, err := renderPDF(inst, doc.Document, i, dpi, nil)
		if err != nil {
			return err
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
		return errBlank
	}

	for _, h := range chooseLabels(hits) {
		if err := ctx.Err(); err != nil {
			return err
		}
		p := h.points
		dpi := int(math.Ceil(outputDPI * fitScale(p[2], p[3])))
		img, err := renderPDF(inst, doc.Document, h.page, max(dpi, 10), &requests.RenderPageCrop{X: p[0], Y: p[1], Width: p[2], Height: p[3]})
		if err != nil {
			return err
		}
		if err := emit(img); err != nil {
			return err
		}
	}
	return nil
}

// chooseLabels keeps the pages that clearly hold a label, so receipts and
// instructions don't use up label stock. If none is clear, it takes the best.
func chooseLabels(hits []detection) []detection {
	var keep []detection
	best := hits[0]
	for _, h := range hits {
		if h.sure() {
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

// sure reports whether a page plainly holds a label.
func (d detection) sure() bool { return d.Barcode && d.Score >= 0.5 }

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
