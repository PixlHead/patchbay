// Package webhook receives the calls that start runs, as docs/design/m5-triggers.md describes. It
// decides who may call, and core/run does the rest. Any number of processes can do so at once.
package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/credentials"
	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/run"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Prefix is what the path of every webhook begins with, so that the API of M8 has room beside it.
const Prefix = "/webhooks"

const (
	largestBody     = 1 << 20
	largestHeaders  = 16 << 10
	longestDelivery = 200 // characters of a delivery id
	mostCalls       = 50  // that are read or stored at once
	mostWaiting     = 100 // calls that wait for the end of their run
	mostProblems    = 20  // that an answer lists
	mostBegins      = 10  // at one call, when saves keep coming in between
)

// Config is what a Receiver needs.
type Config struct {
	Pool  *pgxpool.Pool // signed in as wf_engine. It is for webhooks only, so that a flood of calls keeps nobody else waiting
	Nodes *catalog.Catalog
	Keys  *credentials.Keys

	// Say takes one line at a time for the operator, from any goroutine. No line has anything in
	// it that came with a call.
	Say func(format string, args ...any)
}

// timing holds every interval. The tests use shorter ones.
type timing struct {
	headers time.Duration // that the headers of a call get to arrive
	arrive  time.Duration // that the whole call gets
	answer  time.Duration // that the database gets for one call
	wait    time.Duration // that a run gets to end before its caller is told to go on
	look    time.Duration // between two looks at the runs that calls wait for
	write   time.Duration // that an answer gets to go out
	stop    time.Duration // that calls get to end when the engine stops
	last    time.Duration // that the events about refused calls get after that
	quiet   time.Duration // between two events about the same reason
	again   time.Duration // before an event that could not be stored is tried again
}

// stop and last fit into the 30 seconds that the steps of a worker get to end.
var normal = timing{
	headers: 5 * time.Second, arrive: 10 * time.Second, answer: 10 * time.Second, wait: 30 * time.Second, look: 200 * time.Millisecond,
	write: 10 * time.Second, stop: 22 * time.Second, last: 5 * time.Second, quiet: time.Minute, again: time.Second,
}

// Receiver answers the calls of webhooks.
type Receiver struct {
	Config
	engine   *run.Engine
	store    *credentials.Store
	times    timing
	calls    chan struct{} // has an entry for each call that is read or stored
	checks   chan struct{} // and for each whose input is checked
	waiting  waiting
	refused  refusals
	stopping <-chan struct{}
}

// New makes a Receiver.
func New(c Config) *Receiver {
	return &Receiver{
		Config: c, engine: run.New(c.Nodes), store: &credentials.Store{Conn: c.Pool, Nodes: c.Nodes, Keys: c.Keys}, times: normal,
		calls: make(chan struct{}, mostCalls),
		// 1 MiB of JSON can take 50 while it is checked. More at once would not be faster, and this
		// leaves processors to the steps.
		checks:  make(chan struct{}, max(1, runtime.GOMAXPROCS(0)/2)),
		waiting: waiting{runs: map[string]chan run.Finished{}, wake: make(chan struct{}, 1)},
		refused: refusals{kinds: map[kind]*tally{}, wake: make(chan struct{}, 1)},
	}
}

// Run answers calls until ctx ends, and finishes those that have begun by then. It closes the
// listener.
func (r *Receiver) Run(ctx context.Context, l net.Listener) {
	r.stopping = ctx.Done()
	server := &http.Server{
		Handler: r, MaxHeaderBytes: largestHeaders, ReadHeaderTimeout: r.times.headers, ReadTimeout: r.times.arrive,
		WriteTimeout: r.times.arrive + r.times.answer + r.times.wait + r.times.write, // from the end of the headers
		ErrorLog:     log.New(io.Discard, "", 0),                                     // it has the addresses of callers
	}
	alive, kill := context.WithCancel(context.WithoutCancel(ctx))
	defer kill()
	var beside sync.WaitGroup
	beside.Go(func() { r.watch(ctx) })
	beside.Go(func() { r.tell(alive) })

	served := make(chan error, 1)
	go func() { served <- server.Serve(l) }()
	select {
	case <-ctx.Done():
	case err := <-served:
		r.Say("webhooks are not received any more: %v", err)
		<-ctx.Done()
	}
	ending, cancel := context.WithTimeout(alive, r.times.stop)
	defer cancel()
	if server.Shutdown(ending) != nil {
		server.Close()
	}
	kill()
	beside.Wait()
}

// answer is what a call gets.
type answer struct {
	status int
	body   any    // written as JSON
	wait   string // the run whose output the caller wants. If that takes too long, body is the answer
}

// began is the answer that names a run.
type began struct {
	Run    string `json:"run"`
	Status string `json:"status"`
}

// ended is the answer about a run that did not succeed.
type ended struct {
	began
	Error *string `json:"error"` // the code, or null after a cancel
}

// fault is the answer to a call that was refused.
type fault struct {
	Error    string   `json:"error"`
	Problems []string `json:"problems,omitempty"` // of the input
}

var notFound = answer{status: http.StatusNotFound, body: fault{Error: "not_found"}}

func unavailable(why string) answer {
	return answer{status: http.StatusServiceUnavailable, body: fault{Error: why}}
}

func (r *Receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	defer func() {
		if p := recover(); p != nil {
			// Without p, which may quote the call.
			r.Say("a call of a webhook made the engine panic:\n%s", debug.Stack())
			write(w, answer{status: http.StatusInternalServerError, body: fault{Error: "panic"}})
		}
	}()
	a := r.receive(w, req)
	if a.wait != "" {
		a = r.await(req.Context(), a)
	}
	write(w, a)
}

func write(w http.ResponseWriter, a answer) {
	b, err := json.Marshal(a.body)
	if err != nil {
		panic(err) // the types above cannot fail, and an output comes from the database
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store") // a GET starts a run as well
	w.WriteHeader(a.status)
	_, _ = w.Write(append(b, '\n')) // the caller may be gone
}

// routeForm is that of a path in the workflow schema. Nothing else gets as far as the database.
var routeForm = regexp.MustCompile(`^/[a-z0-9][a-z0-9/_-]*$`)

// receive reads one call and stores its run.
func (r *Receiver) receive(w http.ResponseWriter, req *http.Request) answer {
	path, ok := strings.CutPrefix(req.URL.Path, Prefix)
	if !ok || !routeForm.MatchString(path) {
		return notFound
	}
	select {
	case r.calls <- struct{}{}:
	default:
		return r.busy()
	}
	defer func() { <-r.calls }()

	c := &call{Receiver: r, w: w, req: req, path: path, left: r.times.answer}
	var err error
	for range mostBegins {
		var a answer
		if a, err = c.handle(); err == nil {
			return a
		}
		if no, ok := errors.AsType[*rejection](err); ok {
			r.refused.add(kind{c.hook.Workflow, c.hook.Trigger.ID, no.reason}, no.detail)
			return answer{status: statusOf[no.reason], body: fault{no.reason, no.problems}}
		}
		if errors.Is(err, errBusy) {
			return r.busy()
		}
		if !errors.Is(err, run.ErrOtherVersion) {
			break
		}
	}
	r.refused.add(kind{reason: "unavailable"}, err.Error())
	return unavailable("unavailable")
}

// errBusy means that the turn to check an input did not come in time.
var errBusy = errors.New("too many others were being handled")

func (r *Receiver) busy() answer {
	r.refused.add(kind{reason: "busy"}, errBusy.Error())
	return unavailable("busy")
}

// Why a call is refused, as the event webhook.rejected has it.
const (
	badToken      = "bad_token"
	badSignature  = "bad_signature"
	badCredential = "bad_credential"
	noDeliveryID  = "no_delivery_id"
	tooLarge      = "too_large"
	notRead       = "not_read"
	badInput      = "bad_input"
	cannotStart   = "cannot_start"
)

var statusOf = map[string]int{
	badToken: http.StatusUnauthorized, badSignature: http.StatusUnauthorized,
	noDeliveryID: http.StatusBadRequest, notRead: http.StatusBadRequest, badInput: http.StatusBadRequest,
	tooLarge:      http.StatusRequestEntityTooLarge,
	badCredential: http.StatusServiceUnavailable, cannotStart: http.StatusServiceUnavailable,
}

// rejection says why a call is refused.
type rejection struct {
	reason   string
	detail   string   // for the operator, if the fault is ours. It has nothing from the call
	problems []string // for the caller
}

func (r *rejection) Error() string { return r.reason }

// call is one call while it is read and stored.
type call struct {
	*Receiver
	w    http.ResponseWriter
	req  *http.Request
	path string
	hook *run.Hook     // as it was read last
	body []byte        // nil until it is read
	left time.Duration // of the time for the database
}

// database runs f with what is left of the time. A caller who hangs up does not end it: the call
// has arrived, and not everyone waits for an answer.
func (c *call) database(f func(context.Context) error) error {
	began := time.Now()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.req.Context()), c.left)
	defer cancel()
	err := f(ctx)
	c.left -= time.Since(began)
	return err
}

// handle does everything from the beginning, with the current version of the workflow. After
// run.ErrOtherVersion it has to be called again, so that nobody gets in by a check that a save has
// just removed. Any error but that one, errBusy and a *rejection is a fault of the database.
func (c *call) handle() (answer, error) {
	if err := c.database(func(ctx context.Context) (err error) {
		c.hook, err = c.engine.FindHook(ctx, c.Pool, c.req.Method, c.path)
		return err
	}); err != nil {
		return answer{}, faultOf(err)
	}
	if c.hook == nil {
		return notFound, nil
	}
	trigger := c.hook.Trigger
	auth, err := c.auth()
	if err != nil {
		return answer{}, err
	}
	if auth.early && !auth.accepts(nil) {
		return answer{}, &rejection{reason: auth.reason}
	}
	if err := c.read(); err != nil {
		return answer{}, err
	}
	if !auth.early && !auth.accepts(c.body) {
		return answer{}, &rejection{reason: auth.reason}
	}

	delivery := ""
	if trigger.DedupeHeader != "" {
		delivery = only(c.req.Header, trigger.DedupeHeader)
		// One with the secret in it would be stored with the run.
		if !deliveryForm.MatchString(delivery) || len(delivery) > longestDelivery || auth.holdsSecret(delivery) {
			return answer{}, &rejection{reason: noDeliveryID}
		}
	}
	input, err := c.input(auth)
	if err != nil {
		return answer{}, faultOf(err)
	}
	var s run.Started
	var repeated bool
	if err := c.database(func(ctx context.Context) (err error) {
		s, repeated, err = c.engine.Receive(ctx, c.Pool, c.hook, input, delivery)
		return err
	}); err != nil {
		return answer{}, faultOf(err)
	}
	a := answer{status: http.StatusAccepted, body: began{s.ID, s.Status}}
	switch {
	case repeated:
		a.status = http.StatusOK
	case trigger.Respond == "wait" && s.Status != "skipped":
		a.wait = s.ID
	}
	return a, nil
}

// deliveryForm is printable ASCII.
var deliveryForm = regexp.MustCompile(`^[ -~]+$`)

// faultOf turns what is wrong with a workflow or an input into a rejection.
func faultOf(err error) error {
	if refused, ok := errors.AsType[*run.Refused](err); ok {
		return &rejection{reason: cannotStart, detail: strings.Join(refused.Reasons, "; ")}
	}
	if problems, ok := errors.AsType[definition.Problems](err); ok {
		no := &rejection{reason: badInput}
		for _, p := range problems[:min(len(problems), mostProblems)] {
			no.problems = append(no.problems, p.String())
		}
		return no
	}
	if e, ok := errors.AsType[*sdk.Error](err); ok { // of a credential
		return &rejection{reason: badCredential, detail: e.Message}
	}
	return err
}

// read reads the body. A GET has none.
func (c *call) read() error {
	if c.body != nil || c.req.Method == http.MethodGet {
		return nil
	}
	b, err := io.ReadAll(http.MaxBytesReader(c.w, c.req.Body, largestBody))
	if _, large := errors.AsType[*http.MaxBytesError](err); large {
		return &rejection{reason: tooLarge}
	}
	if err != nil {
		return &rejection{reason: notRead}
	}
	c.body = b
	return nil
}

// input returns what the run is stored with. The secret is taken out, if the caller sent it there
// too.
func (c *call) input(a *auth) ([]byte, error) {
	// The time for it is that of the database, which is free meanwhile.
	if err := c.database(func(ctx context.Context) error {
		select {
		case c.checks <- struct{}{}:
			return nil
		case <-ctx.Done():
			return errBusy
		}
	}); err != nil {
		return nil, err
	}
	defer func() { <-c.checks }()
	b := c.body
	if c.req.Method == http.MethodGet {
		var err error
		if b, err = definition.QueryInput(c.req.URL.RawQuery); err != nil {
			return nil, err
		}
	}
	if a.filter != nil {
		if clean, err := a.filter.Output(b); err == nil { // or it is no JSON, and is refused as that
			b = clean
		}
	}
	return c.hook.Input(b)
}
