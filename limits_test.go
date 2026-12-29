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
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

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

func TestLongNamesAreCut(t *testing.T) {
	p := NewPrinter("Test", nil, nil)
	front := httptest.NewServer(p)
	defer front.Close()
	long := strings.Repeat("é", 5000)
	m := ippCall(t, front.URL, goipp.OpCreateJob, nil,
		attr("job-name", goipp.TagName, long), attr("requesting-user-name", goipp.TagName, long))
	for _, name := range []string{"job-name", "job-originating-user-name"} {
		got := str(m.Job, name)
		if len(got) > maxName || len(got) < maxName-utf8.UTFMax || !utf8.ValidString(got) {
			t.Errorf("%s is %d bytes (valid UTF-8: %v), want at most %d", name, len(got), utf8.ValidString(got), maxName)
		}
	}
	for in, want := range map[string]string{
		strings.Repeat("\x80", 300):       "\uFFFD", // a run of bad bytes becomes one mark
		"a\xffb":                          "a\uFFFDb",
		"a\x1b[2J\x00b\r\nc\x7f\u0085":    "a [2J b  c  ",
		strings.Repeat("a", 254) + "é":    strings.Repeat("a", 254),
		strings.Repeat("a", 253) + "é":    strings.Repeat("a", 253) + "é",
		strings.Repeat("a", maxName+1000): strings.Repeat("a", maxName),
	} {
		if got := clip(in); got != want {
			t.Errorf("clip(%.20q...) = %d bytes %.20q..., want %d bytes", in, len(got), got, len(want))
		}
	}
	// A refusal that quotes the client stays small enough to encode.
	m = ippCall(t, front.URL, goipp.OpValidateJob, nil, attr("document-format", goipp.TagMimeType, strings.Repeat("x", 32000)))
	if status(m) != goipp.StatusErrorDocumentFormatNotSupported || len(str(m.Operation, "status-message")) > maxName {
		t.Errorf("long document-format: %s with a %d-byte message", status(m), len(str(m.Operation, "status-message")))
	}

	// The owner can still find the job by the name they gave.
	m = ippCall(t, front.URL, goipp.OpGetJobs, nil,
		attr("requesting-user-name", goipp.TagName, long), goipp.MakeAttribute("my-jobs", goipp.TagBoolean, goipp.Boolean(true)))
	if len(m.Groups) != 2 {
		t.Errorf("my-jobs found %d groups, want the operation group and one job", len(m.Groups))
	}

	// Jobs sent without a user name belong to "anonymous", for listing and
	// cancelling alike.
	ippCall(t, front.URL, goipp.OpCreateJob, nil)
	mine := goipp.MakeAttribute("my-jobs", goipp.TagBoolean, goipp.Boolean(true))
	if m := ippCall(t, front.URL, goipp.OpGetJobs, nil, mine); len(m.Groups) != 2 {
		t.Errorf("my-jobs without a name found %d groups, want the operation group and one job", len(m.Groups))
	}
	ippCall(t, front.URL, goipp.OpCancelMyJobs, nil)
	if m := ippCall(t, front.URL, goipp.OpGetJobs, nil, mine); len(m.Groups) != 1 {
		t.Errorf("Cancel-My-Jobs without a name left %d job(s)", len(m.Groups)-1)
	}
}

// A document for a job that was cancelled, or that gave up waiting, is
// refused as not possible. Expired jobs stop being listed as waiting.
func TestLateDocument(t *testing.T) {
	p := NewPrinter("Test", nil, nil)
	front := httptest.NewServer(p)
	defer front.Close()
	last := goipp.MakeAttribute("last-document", goipp.TagBoolean, goipp.Boolean(true))
	create := func() goipp.Attribute {
		id, _ := integer(ippCall(t, front.URL, goipp.OpCreateJob, nil).Job, "job-id")
		return ints("job-id", goipp.TagInteger, id)
	}
	doc := []byte("%PDF-1.4 stand-in")

	// The refusal comes before the document is read, so it doesn't wait for
	// a turn to upload: with every turn taken it would be "busy" instead.
	cancelled := create()
	ippCall(t, front.URL, goipp.OpCancelJob, nil, cancelled)
	for range maxIntake {
		p.intake <- struct{}{}
	}
	if m := ippCall(t, front.URL, goipp.OpSendDocument, doc, cancelled, last); status(m) != goipp.StatusErrorNotPossible {
		t.Errorf("document for a cancelled job, uploads busy: %s, want not-possible", status(m))
	}
	for range maxIntake {
		<-p.intake
	}
	if m := ippCall(t, front.URL, goipp.OpSendDocument, doc, cancelled, last); status(m) != goipp.StatusErrorNotPossible {
		t.Errorf("document for a cancelled job: %s, want not-possible", status(m))
	}

	expired := create()
	p.mu.Lock()
	for _, j := range p.jobs {
		j.created = time.Now().Add(-heldFor - time.Minute)
	}
	p.mu.Unlock()
	m := ippCall(t, front.URL, goipp.OpGetJobAttributes, nil, expired)
	if s, _ := integer(m.Job, "job-state"); s != jobAborted {
		t.Errorf("expired job is in state %d, want %d", s, jobAborted)
	}
	m = ippCall(t, front.URL, goipp.OpGetPrinterAttributes, nil)
	if n, _ := integer(m.Printer, "queued-job-count"); n != 0 {
		t.Errorf("queued-job-count is %d, want 0", n)
	}
	if m := ippCall(t, front.URL, goipp.OpSendDocument, doc, expired, last); status(m) != goipp.StatusErrorNotPossible {
		t.Errorf("document for an expired job: %s, want not-possible", status(m))
	}

	// A job doesn't expire while its document is arriving.
	slow := create()
	p.mu.Lock()
	slowJob := p.jobs[len(p.jobs)-1]
	p.mu.Unlock()
	finished, err := p.receive(slowJob)
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	slowJob.created = time.Now().Add(-heldFor - time.Minute)
	p.mu.Unlock()
	m = ippCall(t, front.URL, goipp.OpGetJobAttributes, nil, slow)
	if s, _ := integer(m.Job, "job-state"); s != jobHeld {
		t.Errorf("job expired while receiving: state %d, want %d", s, jobHeld)
	}
	finished()

	// The same through a real upload that stalls part way.
	stalled := create()
	req := goipp.NewRequest(goipp.DefaultVersion, goipp.OpSendDocument, 7)
	req.Operation.Add(charsetAttr)
	req.Operation.Add(languageAttr)
	req.Operation.Add(attr("printer-uri", goipp.TagURI, "ipp://test/ipp/print"))
	req.Operation.Add(stalled)
	req.Operation.Add(last)
	head, _ := req.EncodeBytes()
	pr, pw := io.Pipe()
	replied := make(chan struct{})
	go func() {
		defer close(replied)
		if res, err := http.Post(front.URL+ippPath, goipp.ContentType, pr); err == nil {
			res.Body.Close()
		}
	}()
	go pw.Write(append(head, doc...))
	p.mu.Lock()
	stalledJob := p.jobs[len(p.jobs)-1]
	p.mu.Unlock()
	uploading := func() int {
		p.mu.Lock()
		defer p.mu.Unlock()
		return stalledJob.receiving
	}
	for deadline := time.Now().Add(testWait); uploading() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the stalled upload never started")
		}
	}
	p.mu.Lock()
	stalledJob.created = time.Now().Add(-heldFor - time.Minute)
	p.mu.Unlock()
	m = ippCall(t, front.URL, goipp.OpGetJobAttributes, nil, stalled)
	if s, _ := integer(m.Job, "job-state"); s != jobHeld {
		t.Errorf("job expired during its upload: state %d, want %d", s, jobHeld)
	}
	pw.CloseWithError(io.ErrUnexpectedEOF)
	<-replied
	for deadline := time.Now().Add(testWait); uploading() != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the upload was never counted as over")
		}
	}

	// A job that has its document still accepts the empty one that closes it.
	sent := create()
	if m := ippCall(t, front.URL, goipp.OpSendDocument, doc, sent, goipp.MakeAttribute("last-document", goipp.TagBoolean, goipp.Boolean(false))); status(m) != goipp.StatusOk {
		t.Fatalf("send: %s", status(m))
	}
	ippCall(t, front.URL, goipp.OpCancelJob, nil, sent)
	if m := ippCall(t, front.URL, goipp.OpSendDocument, nil, sent, last); status(m) != goipp.StatusOk {
		t.Errorf("closing a job that had its document: %s", status(m))
	}
}

// When the interface's address changes, the service moves to the new one.
func TestServeFollowsAddress(t *testing.T) {
	var host atomic.Value
	host.Store("127.0.0.1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second}
	var port string
	reachable := func(h string) bool {
		res, err := client.Get("http://" + net.JoinHostPort(h, port) + "/")
		if err != nil {
			return false
		}
		res.Body.Close()
		return true
	}

	// The port is free when chosen, but something else may take it before
	// it is used, so a start that fails is tried again on another.
	for try := 0; ; try++ {
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_, port, _ = net.SplitHostPort(probe.Addr().String())
		probe.Close()
		failed := make(chan error, 1)
		go func() {
			failed <- serveOn(ctx, "test", ok, func() []string { return []string{host.Load().(string)} }, port, 20*time.Millisecond)
		}()
		var startErr error
		for deadline := time.Now().Add(20 * time.Second); startErr == nil && !reachable("127.0.0.1"); {
			select {
			case startErr = <-failed:
			case <-time.After(10 * time.Millisecond):
				if time.Now().After(deadline) {
					t.Fatal("never served on the first address")
				}
			}
		}
		if startErr == nil {
			break
		}
		if try == 4 {
			t.Fatal(startErr)
		}
	}
	await := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
		}
	}
	host.Store("127.0.0.2")
	await("never moved to the new address", func() bool { return reachable("127.0.0.2") })
	await("still serving on the old address", func() bool { return !reachable("127.0.0.1") })
	host.Store("127.0.0.1")
	await("never moved back", func() bool { return reachable("127.0.0.1") })
}

// A port already in use stops the service at startup; an address that can't
// be bound yet doesn't, as long as another one works.
func TestServeStartup(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	_, port, _ := net.SplitHostPort(taken.Addr().String())
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Each of these should return at once. The time limit is for when one
	// doesn't: it then fails here and not by hanging the whole run.
	start := func(hosts []string, port string) error {
		limited, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		return serveOn(limited, "test", ok, func() []string { return hosts }, port, time.Hour)
	}
	if err := start([]string{"127.0.0.1"}, port); err == nil {
		t.Error("a port in use was not reported")
	}
	// The port being in use on any address is reported, even when another
	// address could be bound.
	if err := start([]string{"127.0.0.2", "127.0.0.1"}, port); !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("a port in use on one of two addresses: got %v", err)
	}
	// 192.0.2.1 is a documentation address that no interface here has.
	if err := start([]string{"192.0.2.1"}, "0"); err == nil {
		t.Error("having no usable address was not reported")
	}
	result := make(chan error, 1)
	go func() {
		result <- serveOn(ctx, "test", ok, func() []string { return []string{"192.0.2.1", "127.0.0.2"} }, port, time.Hour)
	}()
	select {
	case err := <-result:
		t.Fatalf("stopped with one address still usable: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	if err := <-result; err != nil {
		t.Errorf("after shutdown: %v", err)
	}
}

// An upload doesn't wait for ever for its turn.
func TestUploadWaitEnds(t *testing.T) {
	defer func(d time.Duration) { intakeWait = d }(intakeWait)
	intakeWait = 50 * time.Millisecond
	slots := make(chan struct{}, maxUploads)
	for range maxUploads {
		slots <- struct{}{}
	}
	rec := postForm(t, newHandlerWithSlots(nil, slots), "label", []byte("x"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", rec.Code)
	}
	if len(slots) != maxUploads {
		t.Error("a slot was released that was never taken")
	}
}
