package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OpenPrinting/goipp"
)

// encodeRaster writes pages as Apple or PWG raster, using runs and row repeats.
func encodeRaster(urf bool, bpp int, pages ...*image.Gray) []byte {
	var b bytes.Buffer
	if urf {
		b.WriteString(urfMagic)
		_ = binary.Write(&b, binary.BigEndian, uint32(len(pages)))
	} else {
		b.WriteString(pwgMagic)
	}
	for _, p := range pages {
		w, h := p.Rect.Dx(), p.Rect.Dy()
		var hdr []byte
		put := func(off, v int) { binary.BigEndian.PutUint32(hdr[off:], uint32(v)) }
		if urf {
			hdr = make([]byte, 32)
			hdr[0] = byte(bpp)
			put(12, w)
			put(16, h)
			put(20, testDPI)
		} else {
			hdr = make([]byte, 1796)
			put(276, testDPI)
			put(280, testDPI)
			put(372, w)
			put(376, h)
			put(384, 8)
			put(388, bpp)
			put(400, 18)
		}
		b.Write(hdr)
		for y := 0; y < h; {
			row := p.Pix[y*p.Stride:][:w]
			n := 1
			for n < 256 && y+n < h && bytes.Equal(row, p.Pix[(y+n)*p.Stride:][:w]) {
				n++
			}
			b.WriteByte(byte(n - 1))
			for x := 0; x < w; {
				run := 1
				for run < 128 && x+run < w && row[x+run] == row[x] {
					run++
				}
				b.WriteByte(byte(run - 1))
				b.Write(bytes.Repeat(row[x:x+1], bpp/8))
				x += run
			}
			y += n
		}
	}
	return b.Bytes()
}

func TestRaster(t *testing.T) {
	conv, err := NewConverter()
	if err != nil {
		t.Fatal(err)
	}
	defer conv.Close()
	page, _ := cases()[0].build(t)
	receipt := newSheet(t, 8.5, 11)
	receipt.paragraph(1, 1, 30)
	for name, in := range map[string][]byte{
		"urf gray":  encodeRaster(true, 8, page, receipt.Gray),
		"urf color": encodeRaster(true, 24, page),
		"pwg gray":  encodeRaster(false, 8, receipt.Gray, page),
	} {
		out, n, err := conv.Convert(context.Background(), in)
		if err != nil || n != 1 {
			t.Fatalf("%s: pages=%d err=%v", name, n, err)
		}
		checkSheet(t, conv, out)
		if _, _, err := conv.Convert(context.Background(), in[:len(in)/2]); err == nil {
			t.Errorf("%s: a truncated job was accepted", name)
		}
	}
}

type received struct {
	msg goipp.Message
	pdf []byte
}

const testWait = 3 * time.Minute // for anything that includes a conversion

func ippCall(t *testing.T, url string, op goipp.Op, doc []byte, extra ...goipp.Attribute) *goipp.Message {
	t.Helper()
	req := goipp.NewRequest(goipp.DefaultVersion, op, 7)
	req.Operation.Add(charsetAttr)
	req.Operation.Add(languageAttr)
	req.Operation.Add(attr("printer-uri", goipp.TagURI, "ipp://test/ipp/print"))
	for _, a := range extra {
		if a.Name == "copies" {
			req.Job.Add(a)
		} else {
			req.Operation.Add(a)
		}
	}
	head, _ := req.EncodeBytes()
	res, err := http.Post(url+ippPath, goipp.ContentType, io.MultiReader(bytes.NewReader(head), bytes.NewReader(doc)))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var msg goipp.Message
	if err := msg.Decode(res.Body); err != nil {
		t.Fatal(err)
	}
	return &msg
}

func TestPrinter(t *testing.T) {
	conv, err := NewConverter()
	if err != nil {
		t.Fatal(err)
	}
	defer conv.Close()

	got := make(chan received, 5)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rec received
		if err := rec.msg.Decode(r.Body); err != nil {
			t.Error(err)
		}
		rec.pdf, _ = io.ReadAll(r.Body)
		got <- rec
		_ = goipp.NewResponse(goipp.DefaultVersion, goipp.StatusOk, 1).Encode(w)
	}))
	defer upstream.Close()

	fwd, err := NewForwarder(strings.Replace(upstream.URL, "http", "ipp", 1)+"/ipp/print", "by-pass-tray", "labels")
	if err != nil {
		t.Fatal(err)
	}
	p := NewPrinter("Test", conv, fwd)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	front := httptest.NewServer(p)
	defer front.Close()

	wait := func(id, want int) *goipp.Message {
		t.Helper()
		// Generous, because the race detector slows a conversion many times over.
		for deadline := time.Now().Add(testWait); time.Now().Before(deadline); {
			m := ippCall(t, front.URL, goipp.OpGetJobAttributes, nil, ints("job-id", goipp.TagInteger, id))
			if s, _ := integer(m.Job, "job-state"); s >= jobCanceled {
				if s != want {
					t.Fatalf("job %d ended in state %d, want %d", id, s, want)
				}
				return m
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("job %d never finished", id)
		return nil
	}

	page, _ := cases()[0].build(t)
	doc := pdfPage(t, page)

	m := ippCall(t, front.URL, goipp.OpPrintJob, doc, attr("job-name", goipp.TagName, "ups.pdf"), ints("copies", goipp.TagInteger, 2))
	id, _ := integer(m.Job, "job-id")
	wait(id, jobCompleted)
	rec := <-got
	checkSheet(t, conv, rec.pdf)
	if n, _ := integer(rec.msg.Job, "copies"); n != 2 || str(rec.msg.Job, "sides") != "one-sided" {
		t.Errorf("job attributes not passed on: %v", rec.msg.Job)
	}
	media := goipp.Attributes{}
	for _, a := range rec.msg.Job {
		if a.Name == "media-col" {
			media = goipp.Attributes(a.Values[0].V.(goipp.Collection))
		}
	}
	if str(media, "media-type") != "labels" || str(media, "media-source") != "by-pass-tray" {
		t.Errorf("wrong media: %v", media)
	}

	// Create-Job then Send-Document is how most clients print.
	m = ippCall(t, front.URL, goipp.OpCreateJob, nil)
	id, _ = integer(m.Job, "job-id")
	ippCall(t, front.URL, goipp.OpSendDocument, doc, ints("job-id", goipp.TagInteger, id),
		goipp.MakeAttribute("last-document", goipp.TagBoolean, goipp.Boolean(true)))
	wait(id, jobCompleted)
	<-got

	// A blank page must never reach the printer.
	m = ippCall(t, front.URL, goipp.OpPrintJob, pdfPage(t, newSheet(t, 8.5, 11).Gray))
	id, _ = integer(m.Job, "job-id")
	if m = wait(id, jobAborted); str(m.Job, "job-state-message") == "" {
		t.Error("no reason given for the aborted job")
	}

	// With the printer offline the job waits, and can be cancelled.
	upstream.Close()
	m = ippCall(t, front.URL, goipp.OpPrintJob, doc)
	id, _ = integer(m.Job, "job-id")
	for deadline := time.Now().Add(testWait); time.Now().Before(deadline); {
		m = ippCall(t, front.URL, goipp.OpGetJobAttributes, nil, ints("job-id", goipp.TagInteger, id))
		if s, _ := integer(m.Job, "job-state"); s == jobStopped {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if s, _ := integer(m.Job, "job-state"); s != jobStopped {
		t.Errorf("offline job is in state %d, want %d", s, jobStopped)
	}
	ippCall(t, front.URL, goipp.OpCancelJob, nil, ints("job-id", goipp.TagInteger, id))
	wait(id, jobCanceled)
	if len(got) != 0 {
		t.Error("the printer received an unexpected job")
	}
}
