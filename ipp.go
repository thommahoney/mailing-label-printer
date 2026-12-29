package main

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/OpenPrinting/goipp"
)

const (
	ippPath        = "/ipp/print"
	maxJobSize     = 40 << 20
	maxAttributes  = 64 << 10 // bytes of IPP attributes in one request
	maxIntake      = 2        // documents being received at once
	maxPendingJobs = 10
	maxJobHistory  = 50
	maxCopies      = 10
	maxName        = 255             // bytes in a job or user name, as IPP allows
	heldFor        = 5 * time.Minute // a created job waits this long for its document
	retryFor       = 10 * time.Minute
	urfSupport     = "V1.4,CP99,W8,SRGB24,RS300-600,IS1,MT1-5,OB10,PQ4,DM1"
)

// intakeWait is how long a request waits for a turn to send its document.
var intakeWait = 30 * time.Second

var documentFormats = []string{
	"application/pdf", "image/urf", "image/pwg-raster", "image/jpeg", "image/png", "application/octet-stream",
}

// Job states from RFC 8011.
const (
	jobPending    = 3
	jobHeld       = 4 // created, waiting for its document
	jobProcessing = 5
	jobStopped    = 6 // waiting for the real printer
	jobCanceled   = 7
	jobAborted    = 8
	jobCompleted  = 9
)

type job struct {
	id, copies, sheets     int
	name, user, format     string
	state                  int
	reason, message        string
	data                   []byte
	created, began, finish time.Time
	cancel                 context.CancelFunc
	hasDoc                 bool // its document arrived
	receiving              int  // uploads of its document in progress
}

func (j *job) done() bool { return j.state >= jobCanceled }

// Printer is an IPP printer whose jobs become label sheets.
type Printer struct {
	name, uuid string
	conv       *Converter
	fwd        *Forwarder
	started    time.Time
	wake       chan struct{} // tells Run that a job became pending
	intake     chan struct{}

	mu     sync.Mutex
	jobs   []*job
	nextID int
	seen   map[string]bool // clients already logged
}

// firstContact reports whether this client is new, for connection diagnosis.
func (p *Printer) firstContact(host string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen[host] || len(p.seen) >= 1000 {
		return false
	}
	p.seen[host] = true
	return true
}

func NewPrinter(name string, conv *Converter, fwd *Forwarder) *Printer {
	// The UUID must survive restarts or clients see a new printer each time.
	host, _ := os.Hostname()
	h := sha1.Sum([]byte("mailing-label-printer/" + host + "/" + name))
	h[6], h[8] = h[6]&0x0f|0x50, h[8]&0x3f|0x80
	return &Printer{
		name: name, conv: conv, fwd: fwd, started: time.Now(), nextID: 1, seen: map[string]bool{},
		uuid: fmt.Sprintf("%x-%x-%x-%x-%x", h[0:4], h[4:6], h[6:8], h[8:10], h[10:16]),
		wake: make(chan struct{}, 1), intake: make(chan struct{}, maxIntake),
	}
}

// Run processes jobs in order until ctx ends.
func (p *Printer) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if j := p.next(); j != nil {
			p.process(ctx, j)
			continue
		}
		select {
		case <-ctx.Done():
		case <-p.wake:
		}
	}
}

// next returns the oldest job that is ready to print, or nil.
func (p *Printer) next() *job {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, j := range p.jobs {
		if j.state == jobPending {
			return j
		}
	}
	return nil
}

func (p *Printer) process(ctx context.Context, j *job) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	p.mu.Lock()
	if j.done() {
		p.mu.Unlock()
		return
	}
	data, copies := j.data, j.copies
	j.state, j.reason, j.began, j.cancel = jobProcessing, "job-printing", time.Now(), cancel
	p.mu.Unlock()

	pdf, sheets, err := p.conv.Convert(ctx, data)
	for deadline := time.Now().Add(retryFor); err == nil; {
		err = p.fwd.Send(ctx, pdf, j.name, j.user, copies)
		if !errors.Is(err, errRetry) || ctx.Err() != nil || time.Now().After(deadline) {
			break
		}
		log.Printf("job %d: waiting for the printer: %v", j.id, err)
		p.update(j, jobStopped, "printer-stopped", "Waiting for the label printer to come online.")
		err = nil
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}

	var ue userError
	switch {
	case err == nil:
		p.mu.Lock()
		j.sheets = sheets * copies
		p.mu.Unlock()
		log.Printf("job %d: sent %d sheet(s) to the printer", j.id, sheets*copies)
		p.update(j, jobCompleted, "job-completed-successfully", "")
	case ctx.Err() != nil:
		log.Printf("job %d: canceled", j.id)
		p.update(j, jobCanceled, "job-canceled-by-user", "")
	case errors.As(err, &ue):
		log.Printf("job %d: %v", j.id, err)
		p.update(j, jobAborted, "document-format-error", ue.Error())
	default:
		log.Printf("job %d failed: %v", j.id, err)
		p.update(j, jobAborted, "aborted-by-system", "The label could not be sent to the printer.")
	}
}

func (p *Printer) update(j *job, state int, reason, message string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !j.done() {
		p.setState(j, state, reason, message)
	}
}

// setState needs p.mu.
func (p *Printer) setState(j *job, state int, reason, message string) {
	j.state, j.reason, j.message = state, reason, message
	if j.done() {
		j.finish, j.data = time.Now(), nil
	}
}

func (p *Printer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "This address is a printer. Add it with the ipp:// scheme.", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path != "/" && r.URL.Path != ippPath {
		http.NotFound(w, r)
		return
	}
	if ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); strings.TrimSpace(ct) != goipp.ContentType {
		http.Error(w, "expected "+goipp.ContentType, http.StatusUnsupportedMediaType)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJobSize)
	var req goipp.Message
	if err := req.Decode(&io.LimitedReader{R: r.Body, N: maxAttributes}); err != nil {
		http.Error(w, "malformed IPP request", http.StatusBadRequest)
		return
	}
	res := p.handle(&req, w, r)
	if status := goipp.Status(res.Code); status >= 0x0400 {
		log.Printf("ipp: %s from %s: %s", goipp.Op(req.Code), r.RemoteAddr, status)
	}
	if host, _, _ := net.SplitHostPort(r.RemoteAddr); p.firstContact(host) {
		log.Printf("ipp: first contact from %s", host)
	}
	w.Header().Set("Content-Type", goipp.ContentType)
	w.Header().Set("Cache-Control", "no-store")
	_ = res.Encode(w)
}

type ippError struct {
	status goipp.Status
	msg    string
}

func (e ippError) Error() string { return e.msg }

func (p *Printer) handle(req *goipp.Message, w http.ResponseWriter, r *http.Request) *goipp.Message {
	version := req.Version
	if m := version.Major(); m != 1 && m != 2 {
		version = goipp.DefaultVersion
	}
	res := goipp.NewResponse(version, goipp.StatusOk, req.RequestID)
	res.Operation.Add(charsetAttr)
	res.Operation.Add(languageAttr)
	if err := p.dispatch(req, w, r, res); err != nil {
		var ie ippError
		if !errors.As(err, &ie) {
			ie = ippError{goipp.StatusErrorInternal, "internal error"}
			log.Printf("ipp: %v", err)
		}
		res.Code = goipp.Code(ie.status)
		res.Operation.Add(attr("status-message", goipp.TagText, ie.msg))
	}
	return res
}

func (p *Printer) dispatch(req *goipp.Message, w http.ResponseWriter, r *http.Request, res *goipp.Message) error {
	op := req.Operation
	if m := req.Version.Major(); m != 1 && m != 2 {
		return ippError{goipp.StatusErrorVersionNotSupported, "unsupported IPP version"}
	}
	if req.RequestID == 0 {
		return ippError{goipp.StatusErrorBadRequest, "request-id must not be 0"}
	}
	if len(op) < 2 || op[0].Name != "attributes-charset" || op[1].Name != "attributes-natural-language" {
		return ippError{goipp.StatusErrorBadRequest, "charset and language must come first"}
	}
	if cs := strings.ToLower(str(op, "attributes-charset")); cs != "utf-8" && cs != "us-ascii" {
		return ippError{goipp.StatusErrorCharset, "unsupported charset"}
	}
	if str(op, "printer-uri") == "" && str(op, "job-uri") == "" {
		return ippError{goipp.StatusErrorBadRequest, "no printer or job was named"}
	}
	uri := "ipp://" + r.Host + ippPath
	p.mu.Lock()
	p.active() // so no reply shows a job that has expired as still waiting
	p.mu.Unlock()

	switch goipp.Op(req.Code) {
	case goipp.OpGetPrinterAttributes:
		add := filtered(op, &res.Printer, nil)
		for _, a := range p.attributes(uri) {
			add(a)
		}
		// The spec asks for this large attribute only when named.
		if slices.Contains(strs(op, "requested-attributes"), "media-col-database") {
			add(mediaColDatabase())
		}
		return nil

	case goipp.OpValidateJob:
		return checkDocument(op)

	case goipp.OpPrintJob, goipp.OpCreateJob:
		if err := checkDocument(op); err != nil {
			return err
		}
		var data []byte
		if goipp.Op(req.Code) == goipp.OpPrintJob {
			if p.full() {
				return errBusy
			}
			release, err := p.admit(w, r)
			if err != nil {
				return err
			}
			defer release()
			if data, err = readDocument(r); err != nil {
				return err
			}
		}
		j, err := p.addJob(op, req.Job, data)
		if err != nil {
			return err
		}
		p.describe(j, uri, func(a goipp.Attribute) { res.Job.Add(a) })
		return nil

	case goipp.OpSendDocument:
		if !slices.ContainsFunc(op, func(a goipp.Attribute) bool { return a.Name == "last-document" }) {
			return ippError{goipp.StatusErrorBadRequest, "last-document is required"}
		}
		if err := checkDocument(op); err != nil {
			return err
		}
		j, err := p.find(op)
		if err != nil {
			return err
		}
		// Before the document is read: a job that has ended can't take one.
		done, err := p.receive(j)
		if err != nil {
			return err
		}
		defer done()
		release, err := p.admit(w, r)
		if err != nil {
			return err
		}
		defer release()
		data, err := readDocumentOrEmpty(r)
		if err != nil {
			return err
		}
		if err := p.attach(j, op, data); err != nil {
			return err
		}
		p.describe(j, uri, func(a goipp.Attribute) { res.Job.Add(a) })
		return nil

	case goipp.OpCloseJob:
		j, err := p.find(op)
		if err != nil {
			return err
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if j.state == jobHeld {
			p.setState(j, jobAborted, "aborted-by-system", "No document was sent.")
		}
		return nil

	case goipp.OpCancelJob:
		j, err := p.find(op)
		if err != nil {
			return err
		}
		if !p.cancelJob(j) {
			return ippError{goipp.StatusErrorNotPossible, "the job has already finished"}
		}
		return nil

	case goipp.OpCancelMyJobs:
		user := userOf(op)
		p.mu.Lock()
		jobs := slices.Clone(p.jobs)
		p.mu.Unlock()
		for _, j := range jobs {
			if j.user == user {
				p.cancelJob(j)
			}
		}
		return nil

	case goipp.OpGetJobAttributes:
		j, err := p.find(op)
		if err != nil {
			return err
		}
		p.describe(j, uri, filtered(op, &res.Job, nil))
		return nil

	case goipp.OpGetJobs:
		p.listJobs(op, uri, res)
		return nil

	case goipp.OpIdentifyPrinter:
		log.Print("a client asked the printer to identify itself")
		return nil
	}
	return ippError{goipp.StatusErrorOperationNotSupported, "operation not supported"}
}

func checkDocument(op goipp.Attributes) error {
	if f := str(op, "document-format"); f != "" && !slices.Contains(documentFormats, strings.ToLower(f)) {
		return ippError{goipp.StatusErrorDocumentFormatNotSupported, clip("unsupported document format " + f)}
	}
	if c := str(op, "compression"); c != "" && c != "none" {
		return ippError{goipp.StatusErrorCompressionNotSupported, "unsupported compression"}
	}
	return nil
}

func readDocument(r *http.Request) ([]byte, error) {
	data, err := readDocumentOrEmpty(r)
	if err == nil && len(data) == 0 {
		return nil, ippError{goipp.StatusErrorBadRequest, "the job has no document"}
	}
	return data, err
}

func readDocumentOrEmpty(r *http.Request) ([]byte, error) {
	data, err := io.ReadAll(r.Body)
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return nil, ippError{goipp.StatusErrorRequestEntity, "the document is too large"}
	}
	if err != nil {
		return nil, ippError{goipp.StatusErrorBadRequest, "the document was cut short"}
	}
	return data, nil
}

var errBusy = ippError{goipp.StatusErrorBusy, "too many jobs are waiting"}

// full reports whether the queue has no room, so a document that would be
// refused isn't read into memory first.
func (p *Printer) full() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active() >= maxPendingJobs
}

// active counts unfinished jobs, after giving up on those whose document
// never came. It needs p.mu.
func (p *Printer) active() int {
	n := 0
	for _, j := range p.jobs {
		if j.state == jobHeld && j.receiving == 0 && time.Since(j.created) > heldFor {
			p.setState(j, jobAborted, "aborted-by-system", "No document was sent.")
		}
		if !j.done() {
			n++
		}
	}
	return n
}

// admit waits for a turn to receive a document, which bounds the memory held
// by uploads in flight. The wait is short, because a waiting request holds
// memory too, and it doesn't count against the time allowed for the upload.
// A client that gives up isn't noticed until the wait ends: the server only
// watches for that once the request's body has been read.
func (p *Printer) admit(w http.ResponseWriter, r *http.Request) (release func(), err error) {
	select {
	case p.intake <- struct{}{}:
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(readTimeout))
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		return func() { <-p.intake }, nil
	case <-r.Context().Done():
		return nil, errBusy
	case <-time.After(intakeWait):
		return nil, errBusy
	}
}

func (p *Printer) addJob(op, template goipp.Attributes, data []byte) (*job, error) {
	copies := 1
	if v, ok := integer(template, "copies"); ok {
		copies = min(max(v, 1), maxCopies)
	}
	name := str(op, "job-name")
	if name == "" {
		name = str(op, "document-name")
	}
	if name == "" {
		name = "Label"
	}
	name, user := clip(name), userOf(op)

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active() >= maxPendingJobs {
		return nil, errBusy
	}
	j := &job{
		id: p.nextID, copies: copies, name: name, user: user, format: str(op, "document-format"),
		state: jobHeld, reason: "job-incoming", created: time.Now(),
	}
	p.nextID++
	p.jobs = append(p.jobs, j)
	for len(p.jobs) > maxJobHistory {
		i := slices.IndexFunc(p.jobs, (*job).done)
		if i < 0 {
			break
		}
		p.jobs = slices.Delete(p.jobs, i, i+1)
	}
	if data != nil {
		p.enqueue(j, data)
	}
	log.Printf("job %d: %q accepted", j.id, name)
	return j, nil
}

// enqueue needs p.mu. It must not block: Run needs p.mu to take the job.
func (p *Printer) enqueue(j *job, data []byte) {
	j.data, j.hasDoc = data, true
	p.setState(j, jobPending, "none", "")
	select {
	case p.wake <- struct{}{}:
	default: // Run already has a wake-up waiting
	}
}

func (p *Printer) attach(j *job, op goipp.Attributes, data []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if j.state != jobHeld {
		if !j.hasDoc {
			return errGone
		}
		if len(data) == 0 {
			return nil // an empty last document just closes the job
		}
		return ippError{goipp.StatusErrorMultipleJobsNotSupported, "a job holds one document"}
	}
	if len(data) == 0 {
		p.setState(j, jobAborted, "aborted-by-system", "No document was sent.")
		return nil
	}
	if f := str(op, "document-format"); f != "" {
		j.format = f
	}
	p.enqueue(j, data)
	return nil
}

var errGone = ippError{goipp.StatusErrorNotPossible, "the job ended before its document came"}

// receive notes that the job's document is on its way, which keeps the job
// from expiring meanwhile. It refuses a job that was cancelled or gave up
// waiting before any document arrived.
func (p *Printer) receive(j *job) (done func(), err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if j.done() && !j.hasDoc {
		return nil, errGone
	}
	j.receiving++
	return func() {
		p.mu.Lock()
		j.receiving--
		p.mu.Unlock()
	}, nil
}

// userOf returns the name the client gave for its user, as jobs record it.
func userOf(op goipp.Attributes) string {
	if user := clip(str(op, "requesting-user-name")); user != "" {
		return user
	}
	return "anonymous"
}

// clip makes a client's text valid UTF-8 with no control characters, and
// shortens it to what IPP allows for a name, without splitting a character.
// Names are kept, logged, listed and sent on to the printer.
func clip(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
	if len(s) <= maxName {
		return s
	}
	n := maxName
	for !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (p *Printer) cancelJob(j *job) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if j.done() {
		return false
	}
	if j.cancel != nil {
		j.cancel()
	}
	p.setState(j, jobCanceled, "job-canceled-by-user", "")
	return true
}

func (p *Printer) find(op goipp.Attributes) (*job, error) {
	id, ok := integer(op, "job-id")
	if !ok {
		uri := str(op, "job-uri")
		var err error
		if id, err = strconv.Atoi(uri[strings.LastIndex(uri, "/")+1:]); err != nil {
			return nil, ippError{goipp.StatusErrorBadRequest, "no job given"}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, j := range p.jobs {
		if j.id == id {
			return j, nil
		}
	}
	return nil, ippError{goipp.StatusErrorNotFound, "no such job"}
}

func (p *Printer) listJobs(op goipp.Attributes, uri string, res *goipp.Message) {
	which, user := str(op, "which-jobs"), ""
	if boolean(op, "my-jobs") {
		user = userOf(op)
	}
	limit, ok := integer(op, "limit")
	if !ok || limit < 1 {
		limit = maxJobHistory
	}
	p.mu.Lock()
	jobs := slices.Clone(p.jobs)
	p.mu.Unlock()
	if which == "completed" {
		slices.Reverse(jobs) // newest first
	}
	groups := goipp.Groups{{Tag: goipp.TagOperationGroup, Attrs: res.Operation}}
	for _, j := range jobs {
		p.mu.Lock()
		done := j.done()
		p.mu.Unlock()
		if done != (which == "completed") || (user != "" && j.user != user) || len(groups) > limit {
			continue
		}
		var attrs goipp.Attributes
		p.describe(j, uri, filtered(op, &attrs, []string{"job-id", "job-uri"}))
		groups.Add(goipp.Group{Tag: goipp.TagJobGroup, Attrs: attrs})
	}
	res.Groups = groups
}

func (p *Printer) uptime(t time.Time) int { return int(t.Sub(p.started).Seconds()) + 1 }

// describe passes each of the job's attributes to add.
func (p *Printer) describe(j *job, uri string, add func(goipp.Attribute)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	add(ints("job-id", goipp.TagInteger, j.id))
	add(attr("job-uri", goipp.TagURI, uri+"/"+strconv.Itoa(j.id)))
	add(attr("job-printer-uri", goipp.TagURI, uri))
	add(attr("job-uuid", goipp.TagURI, fmt.Sprintf("urn:uuid:%s%012x", p.uuid[:24], j.id)))
	add(attr("job-name", goipp.TagName, j.name))
	add(attr("job-originating-user-name", goipp.TagName, j.user))
	add(ints("job-state", goipp.TagEnum, j.state))
	add(attr("job-state-reasons", goipp.TagKeyword, j.reason))
	add(attr("job-state-message", goipp.TagText, j.message))
	add(ints("job-impressions-completed", goipp.TagInteger, j.sheets))
	add(ints("job-media-sheets-completed", goipp.TagInteger, j.sheets))
	add(ints("copies", goipp.TagInteger, j.copies))
	add(ints("job-printer-up-time", goipp.TagInteger, p.uptime(time.Now())))
	if j.format != "" {
		add(attr("document-format", goipp.TagMimeType, j.format))
	}
	stamp := func(name string, t time.Time) {
		if t.IsZero() {
			add(goipp.MakeAttribute("time-at-"+name, goipp.TagNoValue, goipp.Void{}))
			add(goipp.MakeAttribute("date-time-at-"+name, goipp.TagNoValue, goipp.Void{}))
			return
		}
		add(ints("time-at-"+name, goipp.TagInteger, p.uptime(t)))
		add(goipp.MakeAttribute("date-time-at-"+name, goipp.TagDateTime, goipp.Time{Time: t}))
	}
	stamp("creation", j.created)
	stamp("processing", j.began)
	stamp("completed", j.finish)
}

var paperSizes = []struct {
	name string
	w, h int // hundredths of a millimetre
}{
	{"na_letter_8.5x11in", 21590, 27940},
	{"na_index-4x6_4x6in", 10160, 15240},
	{"na_legal_8.5x14in", 21590, 35560},
	{"iso_a4_210x297mm", 21000, 29700},
	{"iso_a6_105x148mm", 10500, 14800},
}

func mediaSize(w, h int) goipp.Attribute {
	return goipp.MakeAttribute("media-size", goipp.TagBeginCollection, goipp.Collection{
		ints("x-dimension", goipp.TagInteger, w), ints("y-dimension", goipp.TagInteger, h),
	})
}

func mediaCol(w, h int) goipp.Collection {
	return goipp.Collection{
		mediaSize(w, h),
		ints("media-top-margin", goipp.TagInteger, 0), ints("media-bottom-margin", goipp.TagInteger, 0),
		ints("media-left-margin", goipp.TagInteger, 0), ints("media-right-margin", goipp.TagInteger, 0),
		attr("media-source", goipp.TagKeyword, "auto"), attr("media-type", goipp.TagKeyword, "labels"),
	}
}

func mediaColDatabase() goipp.Attribute {
	a := goipp.Attribute{Name: "media-col-database"}
	for _, s := range paperSizes {
		a.Values.Add(goipp.TagBeginCollection, mediaCol(s.w, s.h))
	}
	return a
}

// attributes describes the printer. Margins are zero and it claims to print on
// anything, because incoming pages are only searched for a label.
func (p *Printer) attributes(uri string) goipp.Attributes {
	p.mu.Lock()
	active, state, reason := 0, 3, "none"
	for _, j := range p.jobs {
		if !j.done() {
			active++
		}
		if j.state == jobProcessing {
			state = 4
		} else if j.state == jobStopped {
			state, reason = 5, "connecting-to-device"
		}
	}
	p.mu.Unlock()

	const kw, en, num, text = goipp.TagKeyword, goipp.TagEnum, goipp.TagInteger, goipp.TagText
	res := func(name string, dpis ...int) goipp.Attribute {
		a := goipp.Attribute{Name: name}
		for _, d := range dpis {
			a.Values.Add(goipp.TagResolution, goipp.Resolution{Xres: d, Yres: d, Units: goipp.UnitsDpi})
		}
		return a
	}
	yes := func(name string, v bool) goipp.Attribute {
		return goipp.MakeAttribute(name, goipp.TagBoolean, goipp.Boolean(v))
	}
	rng := func(name string, lo, hi int) goipp.Attribute {
		return goipp.MakeAttribute(name, goipp.TagRange, goipp.Range{Lower: lo, Upper: hi})
	}
	var names []string
	sizes := goipp.Attribute{Name: "media-size-supported"}
	for _, s := range paperSizes {
		names = append(names, s.name)
		sizes.Values.Add(goipp.TagBeginCollection, goipp.Collection{
			ints("x-dimension", num, s.w), ints("y-dimension", num, s.h),
		})
	}
	letter := mediaCol(paperSizes[0].w, paperSizes[0].h)
	now := time.Now()

	return goipp.Attributes{
		attr("printer-uri-supported", goipp.TagURI, uri),
		attr("uri-security-supported", kw, "none"),
		attr("uri-authentication-supported", kw, "none"),
		attr("printer-name", goipp.TagName, p.name),
		attr("printer-dns-sd-name", goipp.TagName, p.name),
		attr("printer-info", text, p.name),
		attr("printer-location", text, ""),
		attr("printer-make-and-model", text, "Mailing Label Printer"),
		attr("printer-device-id", text, "MFG:mailing-label-printer;MDL:Mailing Label Printer;CMD:PDF,URF,PWGRaster,JPEG,PNG;"),
		attr("printer-uuid", goipp.TagURI, "urn:uuid:"+p.uuid),
		attr("printer-more-info", goipp.TagURI, "http"+strings.TrimPrefix(strings.TrimSuffix(uri, ippPath), "ipp")+"/"),
		attr("printer-geo-location", goipp.TagURI, "geo:0,0"),
		attr("printer-organization", text, ""),
		attr("printer-organizational-unit", text, ""),
		attr("printer-kind", kw, "document", "label"),
		ints("printer-state", en, state),
		attr("printer-state-reasons", kw, reason),
		attr("printer-state-message", text, ""),
		ints("printer-state-change-time", num, 1),
		goipp.MakeAttribute("printer-state-change-date-time", goipp.TagDateTime, goipp.Time{Time: p.started}),
		ints("printer-config-change-time", num, 1),
		goipp.MakeAttribute("printer-config-change-date-time", goipp.TagDateTime, goipp.Time{Time: p.started}),
		ints("printer-up-time", num, p.uptime(now)),
		goipp.MakeAttribute("printer-current-time", goipp.TagDateTime, goipp.Time{Time: now}),
		yes("printer-is-accepting-jobs", true),
		ints("queued-job-count", num, active),
		attr("ipp-versions-supported", kw, "1.1", "2.0"),
		attr("ipp-features-supported", kw, "airprint-1.7"),
		ints("operations-supported", en,
			int(goipp.OpPrintJob), int(goipp.OpValidateJob), int(goipp.OpCreateJob), int(goipp.OpSendDocument),
			int(goipp.OpCancelJob), int(goipp.OpGetJobAttributes), int(goipp.OpGetJobs), int(goipp.OpGetPrinterAttributes),
			int(goipp.OpCancelMyJobs), int(goipp.OpCloseJob), int(goipp.OpIdentifyPrinter)),
		attr("identify-actions-default", kw, "display"),
		attr("identify-actions-supported", kw, "display"),
		attr("charset-configured", goipp.TagCharset, "utf-8"),
		attr("charset-supported", goipp.TagCharset, "utf-8", "us-ascii"),
		attr("natural-language-configured", goipp.TagLanguage, "en"),
		attr("generated-natural-language-supported", goipp.TagLanguage, "en"),
		attr("document-format-default", goipp.TagMimeType, "application/octet-stream"),
		attr("document-format-preferred", goipp.TagMimeType, "application/pdf"),
		attr("document-format-supported", goipp.TagMimeType, documentFormats...),
		attr("compression-supported", kw, "none"),
		attr("pdl-override-supported", kw, "attempted"),
		attr("pdf-versions-supported", kw, "adobe-1.4", "adobe-1.5", "adobe-1.6", "iso-32000-1_2008"),
		attr("urf-supported", kw, strings.Split(urfSupport, ",")...),
		res("pwg-raster-document-resolution-supported", 300, 600),
		attr("pwg-raster-document-type-supported", kw, "sgray_8", "srgb_8"),
		attr("pwg-raster-document-sheet-back", kw, "normal"),
		rng("job-k-octets-supported", 0, maxJobSize/1024),
		rng("pdf-k-octets-supported", 0, maxJobSize/1024),
		rng("jpeg-k-octets-supported", 0, maxJobSize/1024),
		rng("jpeg-x-dimension-supported", 1, 16384),
		rng("jpeg-y-dimension-supported", 1, 16384),
		yes("multiple-document-jobs-supported", false),
		ints("multiple-operation-time-out", num, 300),
		attr("multiple-operation-time-out-action", kw, "abort-job"),
		attr("multiple-document-handling-default", kw, "separate-documents-collated-copies"),
		attr("multiple-document-handling-supported", kw, "separate-documents-collated-copies"),
		attr("which-jobs-supported", kw, "completed", "not-completed"),
		yes("job-ids-supported", false),
		attr("job-creation-attributes-supported", kw, "copies", "media", "media-col", "sides", "print-color-mode",
			"print-quality", "printer-resolution", "orientation-requested", "print-scaling", "output-bin", "multiple-document-handling", "job-name", "ipp-attribute-fidelity"),
		attr("printer-get-attributes-supported", kw, "document-format"),
		yes("page-ranges-supported", false),
		yes("preferred-attributes-supported", false),

		ints("copies-default", num, 1),
		rng("copies-supported", 1, maxCopies),
		attr("media-default", kw, names[0]),
		attr("media-ready", kw, names[0]),
		attr("media-supported", kw, names...),
		sizes,
		goipp.MakeAttribute("media-col-default", goipp.TagBeginCollection, letter),
		goipp.MakeAttribute("media-col-ready", goipp.TagBeginCollection, letter),
		attr("media-col-supported", kw, "media-size", "media-top-margin", "media-bottom-margin", "media-left-margin", "media-right-margin", "media-source", "media-type"),
		ints("media-top-margin-supported", num, 0),
		ints("media-bottom-margin-supported", num, 0),
		ints("media-left-margin-supported", num, 0),
		ints("media-right-margin-supported", num, 0),
		attr("media-source-supported", kw, "auto"),
		attr("media-type-supported", kw, "labels"),
		attr("sides-default", kw, "one-sided"),
		attr("sides-supported", kw, "one-sided"),
		yes("color-supported", false),
		ints("pages-per-minute", num, 20),
		attr("print-color-mode-default", kw, "monochrome"),
		attr("print-color-mode-supported", kw, "auto", "monochrome"),
		attr("print-content-optimize-default", kw, "auto"),
		attr("print-content-optimize-supported", kw, "auto"),
		attr("print-rendering-intent-default", kw, "auto"),
		attr("print-rendering-intent-supported", kw, "auto"),
		attr("print-scaling-default", kw, "auto"),
		attr("print-scaling-supported", kw, "auto", "auto-fit", "fill", "fit", "none"),
		ints("print-quality-default", en, 4),
		ints("print-quality-supported", en, 4),
		res("printer-resolution-default", 600),
		res("printer-resolution-supported", 300, 600),
		ints("orientation-requested-default", en, 3),
		ints("orientation-requested-supported", en, 3, 4, 5, 6),
		attr("output-bin-default", kw, "face-down"),
		attr("output-bin-supported", kw, "face-down"),
		ints("finishings-default", en, 3),
		ints("finishings-supported", en, 3),
	}
}
