// Command mailing-label-printer serves a small web page that turns a mailing label (image
// or PDF) into a US Letter PDF with the label filling the bottom half.
package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/netutil"
)

const (
	maxUpload  = 40 << 20
	maxUploads = 2  // uploads being received at once
	maxConns   = 64 // connections open to one listener

	readTimeout  = 2 * time.Minute // for a whole request
	writeTimeout = 3 * time.Minute // from the request's headers to the end of the reply
	rebindEvery  = 5 * time.Second // how often an interface's addresses are checked
)

//go:embed web/index.html
var webFS embed.FS

func main() {
	log.SetFlags(log.LstdFlags)
	conv, err := NewConverter()
	if err != nil {
		log.Fatalf("starting PDF engine: %v", err)
	}
	defer conv.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	webIface := os.Getenv("LISTEN_INTERFACE")
	go serve(ctx, "web page", newHandler(conv), webIface, envOr("PORT", "8090"))

	if uri := os.Getenv("PRINTER_URI"); uri == "" {
		log.Print("PRINTER_URI is not set, so the network printer is off")
	} else {
		fwd, err := NewForwarder(uri, envOr("PRINTER_TRAY", "auto"), envOr("PRINTER_MEDIA_TYPE", "labels"))
		if err != nil {
			log.Fatal(err)
		}
		port := envOr("IPP_PORT", "8631")
		name := envOr("PRINTER_NAME", "Label Printer")
		if len(name) > maxServiceName {
			log.Fatalf("PRINTER_NAME is %d bytes; the network can announce at most %d", len(name), maxServiceName)
		}
		printer := NewPrinter(name, conv, fwd)
		go printer.Run(ctx)
		lan := os.Getenv("LAN_INTERFACE")
		if lan == "" {
			lan = waitDefaultInterface(ctx)
		}
		go serve(ctx, "printer (LAN)", printer, lan, port)
		if webIface != "" && webIface != lan {
			go serve(ctx, "printer (listen interface)", printer, webIface, port)
		}
		go advertise(ctx, printer, lan, port)
	}

	<-ctx.Done()
	time.Sleep(300 * time.Millisecond) // let mDNS say goodbye
}

// serve runs handler on one interface's addresses until ctx ends, waiting for
// the interface to come up: at boot, Docker is often ready before a VPN
// interface has an address. With no interface name it serves on loopback.
func serve(ctx context.Context, what string, handler http.Handler, iface, port string) {
	logged := false
	hosts := func() []string {
		if iface == "" {
			return []string{"127.0.0.1"}
		}
		h := interfaceHosts(iface)
		if len(h) == 0 && !logged {
			log.Printf("%s: waiting for an address on interface %q", what, iface)
			logged = true
		}
		return h
	}
	if err := serveOn(ctx, what, handler, hosts, port, rebindEvery); err != nil {
		log.Fatalf("%s: %v", what, err)
	}
}

// serveOn runs handler on the addresses hosts returns, checking them again
// every so often: when a DHCP lease moves the interface to a new address, the
// service has to move with it. It returns an error only when it can't go on:
// the port is taken at startup, or none of the first addresses can be used.
func serveOn(ctx context.Context, what string, handler http.Handler, hosts func() []string, port string, every time.Duration) error {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       2 * time.Minute,
	}
	bound := map[string]net.Listener{}
	defer func() {
		_ = srv.Close()
		// Close doesn't reach a listener whose Serve hasn't started yet.
		for _, l := range bound {
			_ = l.Close()
		}
	}()
	failed := map[string]bool{} // addresses already reported as unusable
	broken := make(chan error, 1)
	started := false
	for ctx.Err() == nil {
		want := hosts()
		var lastErr error
		for h, l := range bound {
			if !slices.Contains(want, h) {
				log.Printf("%s no longer listening on %s", what, l.Addr())
				_ = l.Close() // connections already open carry on
				delete(bound, h)
			}
		}
		for _, h := range want {
			if bound[h] != nil {
				continue
			}
			l, err := net.Listen("tcp", net.JoinHostPort(h, port))
			if err != nil {
				// A port in use at startup is a setup mistake. Anything
				// else may pass: an IPv6 address can't be bound until the
				// network has finished checking it.
				if !started && errors.Is(err, syscall.EADDRINUSE) {
					return err
				}
				lastErr = err
				if !failed[h] {
					log.Printf("%s: %v", what, err)
					failed[h] = true
				}
				continue
			}
			delete(failed, h)
			bound[h] = l
			log.Printf("%s listening on %s", what, l.Addr())
			go func() {
				err := srv.Serve(netutil.LimitListener(l, maxConns))
				if !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
					select {
					case broken <- err:
					default:
					}
				}
			}()
		}
		if !started && len(want) > 0 {
			if len(bound) == 0 {
				return lastErr
			}
			started = true
		}
		select {
		case <-ctx.Done():
		case err := <-broken:
			return err
		case <-time.After(every):
		}
	}
	return nil
}

// waitDefaultInterface returns the interface that holds the default route.
func waitDefaultInterface(ctx context.Context) string {
	for logged := false; ctx.Err() == nil; {
		routes, _ := os.ReadFile("/proc/net/route")
		for _, line := range strings.Split(string(routes), "\n") {
			if f := strings.Fields(line); len(f) > 7 && f[1] == "00000000" && f[7] == "00000000" {
				return f[0]
			}
		}
		if !logged {
			log.Print("waiting for an IPv4 default route to find the LAN interface; set LAN_INTERFACE to name it instead")
			logged = true
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	return ""
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// interfaceHosts returns the interface's usable addresses, or nil until it has
// an IPv4 one.
func interfaceHosts(name string) []string {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return nil
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return nil
	}
	var hosts []string
	has4 := false
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.IsLinkLocalUnicast() {
			continue
		}
		has4 = has4 || n.IP.To4() != nil
		hosts = append(hosts, n.IP.String())
	}
	if !has4 {
		return nil
	}
	return hosts
}

func newHandler(conv *Converter) http.Handler {
	return newHandlerWithSlots(conv, make(chan struct{}, maxUploads))
}

// newHandlerWithSlots takes the channel that limits uploads in flight, so
// tests can watch it.
func newHandlerWithSlots(conv *Converter, uploads chan struct{}) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, webFS, "web/index.html")
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("POST /convert", func(w http.ResponseWriter, r *http.Request) {
		// Wait for a turn before reading, which bounds the memory held by
		// uploads in flight. Neither this wait nor the one for the converter
		// counts against the time allowed for the upload and the reply. The
		// wait is short, as a waiting request holds memory too, and a client
		// that gives up isn't noticed until the request's body has been read.
		select {
		case uploads <- struct{}{}:
			defer func() { <-uploads }()
		case <-r.Context().Done():
			return
		case <-time.After(intakeWait):
			http.Error(w, "Too many uploads are in progress. Try again in a moment.", http.StatusServiceUnavailable)
			return
		}
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(readTimeout))
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		r.Body = http.MaxBytesReader(w, r.Body, maxUpload)
		data, filename, err := readUpload(r)
		if err != nil {
			var tooBig *http.MaxBytesError
			switch {
			case errors.As(err, &tooBig):
				http.Error(w, "That file is larger than 40 MB.", http.StatusRequestEntityTooLarge)
			case errors.Is(err, errNoUpload):
				http.Error(w, "Choose an image or PDF to convert.", http.StatusBadRequest)
			default:
				http.Error(w, "The upload was interrupted. Try again.", http.StatusBadRequest)
			}
			return
		}

		start := time.Now()
		pdf, pages, err := conv.Convert(r.Context(), data)
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		if err != nil {
			if r.Context().Err() != nil {
				return // the client went away
			}
			var ue userError
			if errors.As(err, &ue) {
				http.Error(w, ue.Error(), http.StatusUnprocessableEntity)
				return
			}
			log.Printf("convert failed: %v", err)
			http.Error(w, "Something went wrong converting that file.", http.StatusInternalServerError)
			return
		}
		log.Printf("converted %d bytes to %d page(s) in %s", len(data), pages, time.Since(start).Round(time.Millisecond))

		h := w.Header()
		h.Set("Content-Type", "application/pdf")
		h.Set("Content-Length", strconv.Itoa(len(pdf)))
		h.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": outputName(filename)}))
		h.Set("Cache-Control", "no-store")
		h.Set("X-Label-Pages", strconv.Itoa(pages))
		_, _ = w.Write(pdf)
	})
	return mux
}

var errNoUpload = errors.New("no label field")

// readUpload returns the "label" file of a multipart form. It streams the
// form, so the file is held once and nothing is written to disk.
func readUpload(r *http.Request) (data []byte, filename string, err error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, "", errNoUpload
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			return nil, "", errNoUpload
		}
		if err != nil {
			return nil, "", err
		}
		if part.FormName() != "label" {
			continue
		}
		data, err := io.ReadAll(part)
		if err != nil {
			return nil, "", err
		}
		if len(data) == 0 {
			return nil, "", errNoUpload
		}
		return data, part.FileName(), nil
	}
}

func outputName(in string) string {
	base := filepath.Base(strings.ReplaceAll(in, `\`, "/"))
	base = strings.TrimSuffix(base, filepath.Ext(base))
	if base == "" || base == "." || base == "/" {
		base = "label"
	}
	return base + "-letter.pdf"
}
