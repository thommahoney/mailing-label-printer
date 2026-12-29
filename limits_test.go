package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OpenPrinting/goipp"
)

func status(m *goipp.Message) goipp.Status { return goipp.Status(m.Code) }

// A full queue refuses documents, and jobs whose document never came must
// not keep it full.
func TestQueueLimit(t *testing.T) {
	p := NewPrinter("Test", nil, nil)
	front := httptest.NewServer(p)
	defer front.Close()
	doc := []byte("%PDF-1.4 stand-in")

	for i := range maxPendingJobs {
		if m := ippCall(t, front.URL, goipp.OpCreateJob, nil); status(m) != goipp.StatusOk {
			t.Fatalf("create %d: %s", i, status(m))
		}
	}
	if m := ippCall(t, front.URL, goipp.OpPrintJob, doc); status(m) != goipp.StatusErrorBusy {
		t.Errorf("print into a full queue: %s, want busy", status(m))
	}
	if m := ippCall(t, front.URL, goipp.OpCreateJob, nil); status(m) != goipp.StatusErrorBusy {
		t.Errorf("create in a full queue: %s, want busy", status(m))
	}

	p.mu.Lock()
	for _, j := range p.jobs {
		j.created = time.Now().Add(-heldFor - time.Minute)
	}
	p.mu.Unlock()
	if m := ippCall(t, front.URL, goipp.OpPrintJob, doc); status(m) != goipp.StatusOk {
		t.Errorf("print after the held jobs expired: %s", status(m))
	}
}

// Cancelled jobs must not use up room that later jobs need: this sequence
// once left the printer waiting on itself for ever.
func TestPrintCancelPrint(t *testing.T) {
	p := NewPrinter("Test", nil, nil) // nothing takes jobs off the queue
	front := httptest.NewServer(p)
	defer front.Close()
	doc := []byte("%PDF-1.4 stand-in")

	done := make(chan struct{})
	go func() {
		defer close(done)
		for round := range 3 {
			var ids []int
			for i := range maxPendingJobs {
				m := ippCall(t, front.URL, goipp.OpPrintJob, doc)
				if status(m) != goipp.StatusOk {
					t.Errorf("round %d, print %d: %s", round, i, status(m))
					return
				}
				id, _ := integer(m.Job, "job-id")
				ids = append(ids, id)
			}
			for _, id := range ids {
				if m := ippCall(t, front.URL, goipp.OpCancelJob, nil, ints("job-id", goipp.TagInteger, id)); status(m) != goipp.StatusOk {
					t.Errorf("cancel %d: %s", id, status(m))
				}
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the printer stopped answering")
	}
	if p.next() != nil {
		t.Error("a cancelled job is still waiting to print")
	}
}

func TestCopiesAreCapped(t *testing.T) {
	p := NewPrinter("Test", nil, nil)
	front := httptest.NewServer(p)
	defer front.Close()
	m := ippCall(t, front.URL, goipp.OpCreateJob, nil, ints("copies", goipp.TagInteger, 99))
	id, _ := integer(m.Job, "job-id")
	m = ippCall(t, front.URL, goipp.OpGetJobAttributes, nil, ints("job-id", goipp.TagInteger, id))
	if n, _ := integer(m.Job, "copies"); n != maxCopies {
		t.Errorf("copies = %d, want %d", n, maxCopies)
	}
}

func TestAttributeLimit(t *testing.T) {
	p := NewPrinter("Test", nil, nil)
	front := httptest.NewServer(p)
	defer front.Close()

	req := goipp.NewRequest(goipp.DefaultVersion, goipp.OpGetPrinterAttributes, 7)
	req.Operation.Add(charsetAttr)
	req.Operation.Add(languageAttr)
	req.Operation.Add(attr("printer-uri", goipp.TagURI, "ipp://test/ipp/print"))
	for range maxAttributes/1000 + 1 {
		req.Operation.Add(attr("padding", goipp.TagText, strings.Repeat("x", 1000)))
	}
	body, err := req.EncodeBytes()
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.Post(front.URL+ippPath, goipp.ContentType, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("oversized attributes: status %d, want 400", res.StatusCode)
	}
}

// Only maxUploads uploads are read at once; the next waits its turn.
func TestUploadSlots(t *testing.T) {
	conv, err := NewConverter()
	if err != nil {
		t.Fatal(err)
	}
	defer conv.Close()
	slots := make(chan struct{}, maxUploads)
	front := httptest.NewServer(newHandlerWithSlots(conv, slots))
	defer front.Close()

	// Stalled uploads: the headers are sent and the body never finishes.
	var stalled []*io.PipeWriter
	for range maxUploads {
		pr, pw := io.Pipe()
		stalled = append(stalled, pw)
		req, _ := http.NewRequest(http.MethodPost, front.URL+"/convert", pr)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
		go func() {
			if res, err := http.DefaultClient.Do(req); err == nil {
				res.Body.Close()
			}
		}()
	}
	for i := 0; len(slots) < maxUploads; i++ {
		if i == 500 {
			t.Fatal("the stalled uploads never took their slots")
		}
		time.Sleep(10 * time.Millisecond)
	}

	var blank, body bytes.Buffer
	if err := png.Encode(&blank, newSheet(t, 2, 2).Gray); err != nil {
		t.Fatal(err)
	}
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("label", "blank.png")
	part.Write(blank.Bytes())
	mw.Close()
	done := make(chan int, 1)
	go func() {
		res, err := http.Post(front.URL+"/convert", mw.FormDataContentType(), &body)
		if err != nil {
			done <- 0
			return
		}
		res.Body.Close()
		done <- res.StatusCode
	}()

	select {
	case code := <-done:
		t.Fatalf("an upload was served (status %d) while every slot was taken", code)
	case <-time.After(300 * time.Millisecond):
	}
	stalled[0].CloseWithError(io.ErrUnexpectedEOF)
	select {
	case code := <-done:
		if code != http.StatusUnprocessableEntity {
			t.Errorf("waiting upload: status %d, want 422", code)
		}
	case <-time.After(testWait):
		t.Error("the waiting upload was never served")
	}
	stalled[1].CloseWithError(io.ErrUnexpectedEOF)
}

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
