package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/OpenPrinting/goipp"
	"github.com/libp2p/zeroconf/v2"
)

// errRetry marks failures where the printer certainly did not take the job, so
// sending it again can't print it twice.
var errRetry = errors.New("printer unavailable")

// Forwarder sends finished sheets to the real printer over IPP.
type Forwarder struct {
	uri             *url.URL
	tray, mediaType string
	client          *http.Client

	mu       sync.Mutex
	resolved string // last known address of a .local printer
}

func NewForwarder(uri, tray, mediaType string) (*Forwarder, error) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "ipp" || u.Hostname() == "" {
		return nil, fmt.Errorf("PRINTER_URI must look like ipp://printer-address:631/ipp/print, got %q", uri)
	}
	f := &Forwarder{uri: u, tray: tray, mediaType: mediaType}
	f.client = &http.Client{
		Timeout:   3 * time.Minute,
		Transport: &http.Transport{DialContext: f.dial, DisableKeepAlives: true},
	}
	return f, nil
}

func (f *Forwarder) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: 10 * time.Second}
	if !strings.HasSuffix(strings.ToLower(host), ".local") {
		conn, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errRetry, err)
		}
		return conn, nil
	}

	f.mu.Lock()
	ip := f.resolved
	f.mu.Unlock()
	if ip != "" {
		if conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip, port)); err == nil {
			return conn, nil
		}
	}
	if ip, err = resolveLocal(ctx, host); err != nil {
		return nil, err
	}
	conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip, port))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errRetry, err)
	}
	f.mu.Lock()
	f.resolved = ip
	f.mu.Unlock()
	return conn, nil
}

// resolveLocal finds a printer's address by its .local name. The container has
// no mDNS resolver of its own.
func resolveLocal(ctx context.Context, host string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	entries := make(chan *zeroconf.ServiceEntry, 16)
	browseErr := make(chan error, 1)
	go func() { browseErr <- zeroconf.Browse(ctx, "_ipp._tcp", "local.", entries) }()
	for {
		select {
		case e, ok := <-entries:
			if !ok {
				return "", fmt.Errorf("%w: %s not found on the network", errRetry, host)
			}
			if strings.EqualFold(strings.TrimSuffix(e.HostName, "."), host) && len(e.AddrIPv4) > 0 {
				cancel()
				go func() { // let the browser finish
					for range entries {
					}
				}()
				return e.AddrIPv4[0].String(), nil
			}
		case err := <-browseErr:
			if err != nil {
				return "", fmt.Errorf("%w: looking up %s: %w", errRetry, host, err)
			}
			browseErr = nil
		case <-ctx.Done():
			return "", fmt.Errorf("%w: %s not found on the network", errRetry, host)
		}
	}
}

// Send prints a Letter PDF, single sided and unscaled, on label media.
func (f *Forwarder) Send(ctx context.Context, pdf []byte, title, user string, copies int) error {
	req := goipp.NewRequest(goipp.DefaultVersion, goipp.OpPrintJob, 1)
	op := &req.Operation
	op.Add(charsetAttr)
	op.Add(languageAttr)
	op.Add(attr("printer-uri", goipp.TagURI, f.uri.String()))
	op.Add(attr("requesting-user-name", goipp.TagName, user))
	op.Add(attr("job-name", goipp.TagName, title))
	op.Add(attr("document-format", goipp.TagMimeType, "application/pdf"))

	media := goipp.Collection{mediaSize(21590, 27940)}
	if f.mediaType != "" && f.mediaType != "none" {
		media.Add(attr("media-type", goipp.TagKeyword, f.mediaType))
	}
	if f.tray != "" && f.tray != "auto" {
		media.Add(attr("media-source", goipp.TagKeyword, f.tray))
	}
	req.Job.Add(ints("copies", goipp.TagInteger, copies))
	req.Job.Add(attr("sides", goipp.TagKeyword, "one-sided"))
	req.Job.Add(attr("print-color-mode", goipp.TagKeyword, "monochrome"))
	req.Job.Add(attr("print-scaling", goipp.TagKeyword, "none"))
	req.Job.Add(goipp.MakeAttribute("media-col", goipp.TagBeginCollection, media))

	head, err := req.EncodeBytes()
	if err != nil {
		return err
	}
	target := *f.uri
	target.Scheme = "http"
	if target.Port() == "" {
		target.Host = net.JoinHostPort(target.Hostname(), "631")
	}
	body := io.MultiReader(bytes.NewReader(head), bytes.NewReader(pdf))
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), body)
	if err != nil {
		return err
	}
	hr.ContentLength = int64(len(head) + len(pdf))
	hr.Header.Set("Content-Type", goipp.ContentType)
	res, err := f.client.Do(hr)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("printer answered HTTP %s", res.Status)
	}
	var reply goipp.Message
	if err := reply.Decode(io.LimitReader(res.Body, 1<<20)); err != nil {
		return fmt.Errorf("reading the printer's reply: %w", err)
	}
	switch status := goipp.Status(reply.Code); {
	case status < 0x0100:
		return nil
	case status == goipp.StatusErrorBusy, status == goipp.StatusErrorNotAcceptingJobs, status == goipp.StatusErrorTemporary:
		return fmt.Errorf("%w: %s", errRetry, status)
	default:
		return fmt.Errorf("printer refused the job: %s", status)
	}
}
