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
		printer := NewPrinter(envOr("PRINTER_NAME", "Label Printer"), conv, fwd)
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

// serve runs handler on one interface until ctx ends.
func serve(ctx context.Context, what string, handler http.Handler, iface, port string) {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       2 * time.Minute,
	}
	listeners, err := listen(ctx, iface, port)
	if err != nil {
		if ctx.Err() == nil {
			log.Fatalf("%s: %v", what, err)
		}
		return
	}
	for _, l := range listeners {
		log.Printf("%s listening on %s", what, l.Addr())
		go func() {
			if err := srv.Serve(netutil.LimitListener(l, maxConns)); !errors.Is(err, http.ErrServerClosed) {
				log.Fatalf("%s: %v", what, err)
			}
		}()
	}
	<-ctx.Done()
	_ = srv.Close()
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

// listen binds only to the addresses of the named interface, waiting for it to
// come up: at boot, Docker is often ready before a VPN interface has an address.
// With no interface name it binds to loopback.
func listen(ctx context.Context, iface, port string) ([]net.Listener, error) {
	if iface == "" {
		l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
		return []net.Listener{l}, err
	}
	for logged := false; ; {
		if hosts := interfaceHosts(iface); len(hosts) > 0 {
			var out []net.Listener
			for _, h := range hosts {
				l, err := net.Listen("tcp", net.JoinHostPort(h, port))
				if err != nil {
					return nil, err
				}
				out = append(out, l)
			}
			return out, nil
		}
		if !logged {
			log.Printf("waiting for an address on interface %q", iface)
			logged = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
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
		// counts against the time allowed for the upload and the reply.
		select {
		case uploads <- struct{}{}:
			defer func() { <-uploads }()
		case <-r.Context().Done():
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
