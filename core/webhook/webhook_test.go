package webhook

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/credentials"
	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/run"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/core/testnodes"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/PixlHead/patchbay/spec"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The node of the tests is never run: a test plays the worker and says what came out.
const manifestOfNodes = `{
  "manifest_version": "v1alpha1", "module": "t", "version": "1.2.3", "title": "Test",
  "nodes": [{"name": "safe", "title": "Safe", "description": "Takes anything.", "params": {"type": "object"}, "capabilities": [], "idempotency": "safe"}]
}`

// env is a database with a receiver, which answers over real connections.
type env struct {
	*testing.T
	cfg    migrate.Config
	conn   *pgx.Conn
	nodes  *catalog.Catalog
	store  *credentials.Store
	engine *run.Engine
	r      *Receiver
	addr   string
	stop   func() // and waits for the end

	mu    sync.Mutex
	lines []string
}

func newEnv(t *testing.T, change func(*timing)) *env {
	t.Helper()
	t.Parallel()
	cfg := testdb.New(t)
	v := &env{T: t, cfg: cfg, conn: testdb.Engine(t, cfg)}
	v.nodes = testnodes.Catalog(t, sdk.Module{Manifest: []byte(manifestOfNodes), Nodes: map[string]sdk.Node{"safe": testnodes.Idle[sdk.None]()}})
	v.engine = run.New(v.nodes)

	key := make([]byte, 32)
	crand.Read(key)
	file := filepath.Join(t.TempDir(), "keys")
	v.ok(os.WriteFile(file, []byte("k1 "+base64.StdEncoding.EncodeToString(key)), 0o600))
	keys, err := credentials.ReadKeys(file)
	v.ok(err)
	v.store = &credentials.Store{Conn: v.conn, Nodes: v.nodes, Keys: keys, Operator: "tester"}

	pool, err := pgxpool.New(t.Context(), cfg.URL("wf_engine", cfg.EnginePassword, cfg.Database))
	v.ok(err)
	t.Cleanup(pool.Close)
	v.r = New(Config{Pool: pool, Nodes: v.nodes, Keys: keys, Say: func(format string, args ...any) {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.lines = append(v.lines, fmt.Sprintf(format, args...))
	}})
	v.r.times.look, v.r.times.again = 10*time.Millisecond, 20*time.Millisecond
	if change != nil {
		change(&v.r.times)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	v.ok(err)
	v.addr = l.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	over := make(chan struct{})
	go func() {
		v.r.Run(ctx, l)
		close(over)
	}()
	v.stop = func() {
		cancel()
		<-over
	}
	t.Cleanup(v.stop)
	return v
}

func (v *env) ok(err error) {
	v.Helper()
	if err != nil {
		v.Fatal(err)
	}
}

// secret stores a new secret and returns it.
func (v *env) secret(name string) string {
	v.Helper()
	s := crand.Text()
	_, err := v.store.Add(v.Context(), name, catalog.WebhookSecret, fmt.Appendf(nil, `{"secret": %q}`, s))
	v.ok(err)
	return s
}

const oneStep = `"steps": [{"id": "a", "type": "node", "node": "t.safe"}]`

// save saves the workflow flow with one webhook, whose id is h.
func (v *env) save(trigger string, body ...string) {
	v.Helper()
	if body == nil {
		body = []string{oneStep}
	}
	doc := `{"schema_version": "v1alpha1", "id": "flow", "triggers": [{"id": "h", "type": "webhook", ` + trigger + `}], ` + strings.Join(body, ", ") + `}`
	_, err := save.Definition(v.Context(), v.conn, []byte(doc), v.nodes, "tester")
	v.ok(err)
}

const open = `"path": "/x", "auth": {"type": "none"}`

type reply struct {
	status int
	body   string
}

// call sends a call. headers are names and values in turn.
func (v *env) call(method, path, body string, headers ...string) reply {
	v.Helper()
	req, err := http.NewRequestWithContext(v.Context(), method, "http://"+v.addr+path, strings.NewReader(body))
	v.ok(err)
	for i := 0; i < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}
	res, err := (&http.Transport{DisableKeepAlives: true}).RoundTrip(req)
	if err != nil {
		v.Errorf("%s %s: %v", method, path, err)
		return reply{}
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		v.Error(err)
	}
	if kind := res.Header.Get("Content-Type"); kind != "application/json" {
		v.Errorf("%s %s: the answer has the type %q", method, path, kind)
	}
	return reply{res.StatusCode, strings.TrimSuffix(string(b), "\n")}
}

func (v *env) post(body string, headers ...string) reply {
	v.Helper()
	return v.call("POST", "/webhooks/x", body, headers...)
}

func (v *env) want(what string, got reply, status int, body string) {
	v.Helper()
	if got != (reply{status, body}) {
		v.Errorf("%s: got %d %s, want %d %s", what, got.status, got.body, status, body)
	}
}

// started checks that a call has started a run, and returns the run.
func (v *env) started(what string, got reply, status int, state string) string {
	v.Helper()
	var b began
	if err := json.Unmarshal([]byte(got.body), &b); err != nil || got.status != status || b.Status != state || b.Run == "" {
		v.Errorf("%s: got %d %s, want %d and a run that is %s", what, got.status, got.body, status, state)
	}
	return b.Run
}

func (v *env) one(sql string, args ...any) string {
	v.Helper()
	var s *string
	v.ok(v.conn.QueryRow(v.Context(), sql, args...).Scan(&s))
	if s == nil {
		return "null"
	}
	return *s
}

func (v *env) runs(want int) {
	v.Helper()
	if got := v.one(`SELECT count(*)::text FROM runs`); got != fmt.Sprint(want) {
		v.Errorf("there are %s runs, want %d", got, want)
	}
}

func (v *env) until(what string, f func() bool) {
	v.Helper()
	for deadline := time.Now().Add(20 * time.Second); !f(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			v.Fatalf("never happened: %s. Lines: %q", what, v.said())
		}
	}
}

func (v *env) said() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.lines)
}

const loggedRefusals = `SELECT string_agg(concat_ws(' ', data->>'reason', data->>'count'), ', ' ORDER BY id) FROM events WHERE type = 'webhook.rejected'`

// wantRefusals waits until the log has these events, and no more.
func (v *env) wantRefusals(want string) {
	v.Helper()
	got := ""
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if got = v.one(loggedRefusals); got == want {
			return
		}
	}
	v.Errorf("refused calls in the log: %s, want %s", got, want)
}

// finish plays the worker for the next step.
func (v *env) finish(output string, failure *sdk.Error) {
	v.Helper()
	c, err := run.Claim(v.Context(), v.conn, "w1", []string{"default"})
	v.ok(err)
	if c == nil {
		v.Fatal("there is no step to do")
	}
	if failure != nil {
		v.ok(v.engine.Fail(v.Context(), v.conn, c.Attempt, failure))
		return
	}
	v.ok(v.engine.Complete(v.Context(), v.conn, c.Attempt, []byte(output)))
}

func sign(secret, body string) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(body))
	return hex.EncodeToString(h.Sum(nil))
}

func TestWhoMayCall(t *testing.T) {
	v := newEnv(t, nil)
	secret := v.secret("s")
	const body = `{"n": 1}`
	mac := sign(secret, body)
	type sent struct {
		name    string
		headers []string
		in      bool
	}
	for _, tc := range []struct {
		auth, reason string
		calls        []sent
	}{
		{`{"type": "hmac_sha256", "credential": "s"}`, badSignature, []sent{
			{"as GitHub does", []string{"X-Hub-Signature-256", "sha256=" + mac}, true},
			{"without the prefix", []string{"X-Hub-Signature-256", mac}, true},
			{"in upper case", []string{"X-Hub-Signature-256", strings.ToUpper(mac)}, true},
			{"nothing", nil, false},
			{"empty", []string{"X-Hub-Signature-256", ""}, false},
			{"only the prefix", []string{"X-Hub-Signature-256", "sha256="}, false},
			{"with another secret", []string{"X-Hub-Signature-256", sign("x"+secret, body)}, false},
			{"of another body", []string{"X-Hub-Signature-256", sign(secret, body+" ")}, false},
			{"cut", []string{"X-Hub-Signature-256", mac[:62]}, false},
			{"no hex", []string{"X-Hub-Signature-256", "x" + mac[1:]}, false},
			{"the secret itself", []string{"X-Hub-Signature-256", secret}, false},
			{"another algorithm", []string{"X-Hub-Signature-256", "sha1=" + mac}, false},
			{"in another header", []string{"X-Signature", mac}, false},
			{"twice", []string{"X-Hub-Signature-256", mac, "X-Hub-Signature-256", mac}, false},
		}},
		{`{"type": "hmac_sha256", "credential": "s", "header": "X-Signature"}`, badSignature, []sent{
			{"in its header", []string{"X-Signature", mac}, true},
			{"in the usual one", []string{"X-Hub-Signature-256", mac}, false},
		}},
		{`{"type": "bearer", "credential": "s"}`, badToken, []sent{
			{"the token", []string{"Authorization", "Bearer " + secret}, true},
			{"in lower case", []string{"Authorization", "bearer " + secret}, true},
			{"nothing", nil, false},
			{"only the word", []string{"Authorization", "Bearer "}, false},
			{"without the word", []string{"Authorization", secret}, false},
			{"another scheme", []string{"Authorization", "Basic " + secret}, false},
			{"more", []string{"Authorization", "Bearer " + secret + "x"}, false},
			{"less", []string{"Authorization", "Bearer " + secret[1:]}, false},
			{"another case", []string{"Authorization", "Bearer " + strings.ToLower(secret)}, false},
		}},
		{`{"type": "bearer", "credential": "s", "header": "authorization"}`, badToken, []sent{
			{"the usual header, written out", []string{"Authorization", "Bearer " + secret}, true},
			{"without the word", []string{"Authorization", secret}, false},
		}},
		{`{"type": "bearer", "credential": "s", "header": "X-Token"}`, badToken, []sent{
			{"the token alone", []string{"X-Token", secret}, true},
			{"with the word", []string{"X-Token", "Bearer " + secret}, false},
			{"in the usual header", []string{"Authorization", "Bearer " + secret}, false},
		}},
		{`{"type": "none"}`, "", []sent{{"nobody asks", nil, true}}},
	} {
		v.save(`"path": "/x", "auth": ` + tc.auth)
		for _, c := range tc.calls {
			before := v.one(`SELECT count(*)::text FROM runs`)
			got := v.post(body, c.headers...)
			if c.in {
				v.started(tc.auth+": "+c.name, got, 202, "running")
			} else {
				v.want(tc.auth+": "+c.name, got, 401, `{"error":"`+tc.reason+`"}`)
				if after := v.one(`SELECT count(*)::text FROM runs`); after != before {
					t.Errorf("%s: %s: it started a run", tc.auth, c.name)
				}
			}
		}
	}

	// A new secret is used at once, and the old one no longer.
	v.save(`"path": "/x", "auth": {"type": "bearer", "credential": "s"}`)
	next := crand.Text()
	_, err := v.store.Rotate(t.Context(), "s", fmt.Appendf(nil, `{"secret": %q}`, next))
	v.ok(err)
	v.want("the old secret", v.post(body, "Authorization", "Bearer "+secret), 401, `{"error":"bad_token"}`)
	v.started("the new secret", v.post(body, "Authorization", "Bearer "+next), 202, "running")
}

// The example from GitHub's own documentation.
func TestSignatureOfGitHub(t *testing.T) {
	var secret sdk.Secret
	_ = secret.UnmarshalText([]byte("It's a Secret to Everybody"))
	if !signed([]byte("Hello, World!"), "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17", secret) {
		t.Error("the signature was refused")
	}
}

// The first half of M5's item about webhooks: a bad signature is rejected and logged.
func TestABadSignatureIsLogged(t *testing.T) {
	v := newEnv(t, nil)
	v.secret("s")
	v.save(`"path": "/x", "auth": {"type": "hmac_sha256", "credential": "s"}`)
	v.want("the call", v.post(`{}`, "X-Hub-Signature-256", "sha256=00"), 401, `{"error":"bad_signature"}`)
	v.wantRefusals("bad_signature 1")
	if got, want := v.one(`SELECT concat_ws(' ', actor_type, run_id IS NULL, data) FROM events WHERE type = 'webhook.rejected'`),
		`engine t {"count": 1, "reason": "bad_signature", "trigger_id": "h", "workflow_id": "flow"}`; got != want {
		t.Errorf("the event: %s, want %s", got, want)
	}
	v.until("a line", func() bool { return len(v.said()) > 0 })
	if got := v.said(); !slices.Equal(got, []string{"webhook h of workflow flow: refused 1 call: bad_signature"}) {
		t.Errorf("said %q", got)
	}
	v.runs(0)
}

// The other half: a repeated delivery id starts one run, also if all calls come at once.
func TestARepeatedDelivery(t *testing.T) {
	v := newEnv(t, func(times *timing) { times.wait = 0 }) // so the first one does not wait
	v.save(open + `, "dedupe_header": "X-Id", "respond": "wait"`)
	replies := make([]reply, 20)
	var all sync.WaitGroup
	for i := range replies {
		all.Go(func() { replies[i] = v.post(`{}`, "X-Id", "one") })
	}
	all.Wait()
	ids, statuses := map[string]bool{}, map[int]int{}
	for _, r := range replies {
		ids[v.started("a call", r, r.status, "running")] = true
		statuses[r.status]++
	}
	if len(ids) != 1 || !maps.Equal(statuses, map[int]int{202: 1, 200: 19}) {
		t.Errorf("the calls got the runs %v and %v", ids, statuses)
	}
	v.runs(1)
	v.finish(`{}`, nil)
	v.started("after the end", v.post(`{}`, "X-Id", "one"), 200, "success")
	v.started("another id", v.post(`{}`, "X-Id", "two"), 202, "running")
	v.runs(2)
}

func TestDeliveryIDs(t *testing.T) {
	v := newEnv(t, nil)
	secret := v.secret("s")
	v.save(`"path": "/x", "auth": {"type": "bearer", "credential": "s"}, "dedupe_header": "X-Id"`)
	token := []string{"Authorization", "Bearer " + secret}
	for name, headers := range map[string][]string{
		"none": nil, "empty": {"X-Id", ""}, "twice": {"X-Id", "a", "X-Id", "a"}, "too long": {"X-Id", strings.Repeat("x", 201)},
		"no ASCII": {"X-Id", "é"}, "a tab": {"X-Id", "a\tb"}, "the secret": {"X-Id", "a" + secret},
	} {
		v.want(name, v.post(`{}`, append(headers, token...)...), 400, `{"error":"no_delivery_id"}`)
	}
	v.runs(0)
	for name, id := range map[string]string{"200 characters": strings.Repeat("x", 200), "signs": "a b:c/~'\""} {
		v.started(name, v.post(`{}`, append([]string{"X-Id", id}, token...)...), 202, "running")
		if got := v.one(`SELECT count(*)::text FROM runs WHERE dedupe_key = $1`, "hook:flow:h:"+id); got != "1" {
			t.Errorf("%s: %s runs have the key", name, got)
		}
	}
}

func TestInput(t *testing.T) {
	v := newEnv(t, nil)
	const schema = `"input": {"type": "object", "properties": {"n": {"type": ["integer", "string"]}, "port": {"default": 22}, "list": {"items": {"type": "integer"}}}}`
	input := func(what string, got reply, want string) {
		t.Helper()
		id := v.started(what, got, 202, "running")
		if got := v.one(`SELECT input::text FROM runs WHERE id = $1`, id); got != want {
			t.Errorf("%s: the input is %s, want %s", what, got, want)
		}
	}
	refused := func(what string, got reply, problems ...string) {
		t.Helper()
		b, err := json.Marshal(fault{"bad_input", problems})
		v.ok(err)
		v.want(what, got, 400, string(b))
	}
	v.save(open+`, "input": {"by": "hook"}`, schema, oneStep)
	input("the body, a default and the trigger's own", v.post(`{"n": 12345678901234567890, "by": "me"}`), `{"n": 12345678901234567890, "by": "hook", "port": 22}`)
	input("a query of a POST is not read", v.call("POST", "/webhooks/x?n=5", `{}`), `{"by": "hook", "port": 22}`)
	refused("no body", v.post(``), "input: json: line 1: unexpected EOF")
	refused("a list", v.post(`[]`), "input: schema: must be a JSON object")
	refused("a form", v.post(`n=5`), "input: json: line 1: invalid character '=' in literal null (expecting 'u')")
	refused("it does not fit", v.post(`{"n": true}`), "input: schema: n: got boolean, want integer or string")
	refused("a name twice", v.post(`{"n": 1, "n": 2}`), `input: json: n: line 1: duplicate object member name`)
	if got := v.post(`{"list": [` + strings.TrimSuffix(strings.Repeat(`"x", `, 30), ", ") + `]}`); strings.Count(got.body, "got string") != 20 || got.status != 400 {
		t.Errorf("30 problems: %d %s", got.status, got.body)
	}
	v.runs(2)
	v.wantRefusals("bad_input 1")

	v.save(`"path": "/x", "method": "GET", "auth": {"type": "none"}, "input": {"by": "hook"}`, schema, oneStep)
	input("a GET", v.call("GET", "/webhooks/x?n=5&by=me&s=a+b", ``), `{"n": "5", "s": "a b", "by": "hook", "port": 22}`)
	refused("a name twice in the query", v.call("GET", "/webhooks/x?n=5&n=6", ``), `input: schema: the query has "n" more than once`)
	v.save(`"path": "/x", "method": "PUT", "auth": {"type": "none"}`)
	input("a PUT", v.call("PUT", "/webhooks/x", `{"n": 1}`), `{"n": 1}`)
}

// What does not lead to a webhook gets the same answer, and leaves nothing behind.
func TestUnknownAddresses(t *testing.T) {
	v := newEnv(t, nil)
	v.save(`"enabled": false, ` + open)
	for _, c := range [][2]string{
		{"POST", "/webhooks/x"}, // switched off
		{"POST", "/webhooks/y"}, {"GET", "/webhooks/x"}, {"DELETE", "/webhooks/x"}, {"POST", "/x"}, {"POST", "/"}, {"POST", "/webhooks"},
		{"POST", "/webhooks/"}, {"POST", "/webhooksx"}, {"POST", "/webhooks//x"}, {"POST", "/webhooks/X"}, {"POST", "/webhooks/x%00"},
		{"POST", "/webhooks/%ff"}, {"POST", "/webhooks/../x"}, {"POST", "/webhooks/x%0a"},
	} {
		v.want(c[0]+" "+c[1], v.call(c[0], c[1], `{}`), 404, `{"error":"not_found"}`)
	}
	v.save(`"enabled": true, ` + open)
	_, err := v.conn.Exec(t.Context(), `UPDATE workflows SET enabled = false`)
	v.ok(err)
	v.want("a workflow that is switched off", v.post(`{}`), 404, `{"error":"not_found"}`)
	v.stop() // tells what is left
	v.runs(0)
	if got := v.said(); v.one(loggedRefusals) != "null" || got != nil {
		t.Errorf("said %q", got)
	}
}

// What the limit on runs at once does to a run is in the answer.
func TestAnswersAtTheLimit(t *testing.T) {
	v := newEnv(t, func(times *timing) { times.wait = time.Second / 2 })
	for onLimit, want := range map[string]string{"queue": "queued", "skip": "skipped", "fail": "failed"} {
		for _, respond := range []string{"ack", "wait"} {
			_, err := v.conn.Exec(t.Context(), `UPDATE runs SET status = 'canceled', finished_at = now() WHERE finished_at IS NULL`)
			v.ok(err)
			v.save(open+`, "respond": "`+respond+`"`, `"concurrency": {"limit": 1, "on_limit": "`+onLimit+`"}`, oneStep)
			_, err = v.engine.Start(t.Context(), v.conn, "flow", []byte(`{}`), "tester")
			v.ok(err)
			got := v.post(`{}`)
			if respond == "wait" && onLimit == "fail" { // it is over, and its error is known
				id := v.one(`SELECT id::text FROM runs ORDER BY created_at DESC LIMIT 1`)
				v.want("fail, wait", got, 500, `{"run":"`+id+`","status":"failed","error":"concurrency_limit"}`)
				continue
			}
			v.started(onLimit+", "+respond, got, 202, want)
		}
	}
}

func TestWait(t *testing.T) {
	// The time to arrive is shorter than the wait, and must not end it.
	v := newEnv(t, func(times *timing) { times.arrive = 300 * time.Millisecond })
	replies := make(chan reply, 1)
	wait := func(more ...string) string {
		t.Helper()
		before := v.one(`SELECT count(*)::text FROM runs`)
		v.save(open+`, "respond": "wait"`, append(more, oneStep)...)
		go func() { replies <- v.post(`{}`) }()
		v.until("a run", func() bool { return v.one(`SELECT count(*)::text FROM runs`) != before })
		time.Sleep(600 * time.Millisecond)
		select {
		case r := <-replies:
			t.Fatalf("an answer before the end of the run: %v", r)
		default:
		}
		return v.one(`SELECT id::text FROM runs ORDER BY created_at DESC LIMIT 1`)
	}
	wait(`"output": {"n": "${steps.a.output.n}", "s": "<é>"}`)
	v.finish(`{"n": 12345678901234567890}`, nil)
	got := <-replies
	var output any
	d := json.NewDecoder(strings.NewReader(got.body))
	d.UseNumber()
	if err := d.Decode(&output); err != nil || got.status != 200 || !reflect.DeepEqual(output, map[string]any{"n": json.Number("12345678901234567890"), "s": "<é>"}) {
		t.Errorf("the output: %d %s", got.status, got.body)
	}
	wait()
	v.finish(`{}`, nil)
	v.want("no output", <-replies, 200, `null`)

	id := wait()
	v.finish(``, &sdk.Error{Code: "busy", Message: "a message for people"})
	v.want("a failure", <-replies, 500, `{"run":"`+id+`","status":"failed","error":"busy"}`)

	id = wait()
	_, err := v.engine.Cancel(t.Context(), v.conn, id, "tester")
	v.ok(err)
	v.want("a cancel", <-replies, 500, `{"run":"`+id+`","status":"canceled","error":null}`)

	id = wait()
	began := time.Now()
	v.stop()
	if got := v.started("a stop of the engine", <-replies, 202, "running"); got != id || time.Since(began) > 5*time.Second {
		t.Errorf("run %s after %v, want %s", got, time.Since(began), id)
	}
}

func TestWaitThatTakesTooLong(t *testing.T) {
	v := newEnv(t, func(times *timing) { times.wait = 200 * time.Millisecond })
	v.save(open + `, "respond": "wait"`)
	id := v.started("the answer", v.post(`{}`), 202, "running")
	v.finish(`{}`, nil) // the run goes on
	if got := v.one(`SELECT status FROM runs WHERE id = $1`, id); got != "success" {
		t.Errorf("the run is %s", got)
	}
	if n := len(v.r.waiting.ids()); n != 0 {
		t.Errorf("%d calls are still noted as waiting", n)
	}
}

// 100 calls can wait, and hold no connection to the database. One more is answered at once. When
// the callers hang up, there is room again.
func TestManyWaits(t *testing.T) {
	v := newEnv(t, nil)
	v.save(open + `, "respond": "wait"`)
	ctx, hangUp := context.WithCancel(t.Context())
	defer hangUp()
	for range mostWaiting {
		go func() {
			req, _ := http.NewRequestWithContext(ctx, "POST", "http://"+v.addr+"/webhooks/x", strings.NewReader(`{}`))
			for { // until there is a place among the 50
				res, err := http.DefaultTransport.RoundTrip(req.Clone(ctx))
				if err != nil {
					return
				}
				res.Body.Close()
				time.Sleep(10 * time.Millisecond)
				req.Body = io.NopCloser(strings.NewReader(`{}`))
			}
		}()
	}
	v.until("100 calls wait", func() bool { return len(v.r.waiting.ids()) == mostWaiting })
	if n := len(v.r.calls); n != 0 {
		t.Errorf("%d of the 50 places are taken by calls that only wait", n)
	}
	if n := v.r.Pool.Stat().AcquiredConns(); n > 1 { // the look at the runs
		t.Errorf("%d connections are in use", n)
	}
	began := time.Now()
	v.started("one more", v.post(`{}`), 202, "running")
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("one more was answered after %v", took)
	}
	hangUp()
	v.until("room again", func() bool { return len(v.r.waiting.ids()) == 0 })
}

// dial opens a connection and sends the beginning of a call.
func (v *env) dial(text string) net.Conn {
	v.Helper()
	conn, err := net.Dial("tcp", v.addr)
	v.ok(err)
	v.Cleanup(func() { conn.Close() })
	_, err = io.WriteString(conn, text)
	v.ok(err)
	v.ok(conn.SetDeadline(time.Now().Add(20 * time.Second)))
	return conn
}

func (v *env) statusFrom(conn net.Conn) int {
	v.Helper()
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		v.Errorf("no answer: %v", err)
		return 0
	}
	res.Body.Close()
	return res.StatusCode
}

func TestSizes(t *testing.T) {
	v := newEnv(t, nil)
	v.save(open)
	full := `{"s": "` + strings.Repeat("x", largestBody-9) + `"}`
	if len(full) != largestBody {
		t.Fatal(len(full))
	}
	v.started("1 MiB", v.post(full), 202, "running")
	v.want("a byte more", v.post(full+" "), 413, `{"error":"too_large"}`)
	// Also if the call does not say how long it is.
	conn := v.dial("POST /webhooks/x HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	go func() {
		chunk := fmt.Sprintf("%x\r\n%s\r\n", 1<<16, strings.Repeat("x", 1<<16))
		for range 32 {
			if _, err := io.WriteString(conn, chunk); err != nil {
				return
			}
		}
	}()
	if got := v.statusFrom(conn); got != 413 {
		t.Errorf("chunks: %d", got)
	}
	if got := v.statusFrom(v.dial("POST /webhooks/x HTTP/1.1\r\nHost: x\r\nX-Long: " + strings.Repeat("x", 30<<10) + "\r\n\r\n")); got != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("30 KiB of headers: %d", got)
	}
	v.runs(1)
	v.wantRefusals("too_large 1")
}

// A call that does not arrive in time is given up, and its place is free again. One that is cut off
// starts nothing.
func TestSlowCalls(t *testing.T) {
	v := newEnv(t, func(times *timing) { times.headers, times.arrive = 200*time.Millisecond, 500*time.Millisecond })
	v.save(open)
	const begin = "POST /webhooks/x HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\n"
	if got := v.statusFrom(v.dial(begin + "{")); got != 400 {
		t.Errorf("a slow body: %d", got)
	}
	v.dial(begin + "{").Close()
	v.wantRefusals("not_read 1")
	began := time.Now()
	if b, err := io.ReadAll(v.dial("POST /webhooks/x HTTP/1.1\r\nHost:")); err != nil || len(b) > 0 && !bytes.Contains(b, []byte(" 408 ")) || time.Since(began) > 5*time.Second {
		t.Errorf("slow headers: %q, %v, after %v", b, err, time.Since(began))
	}
	v.until("no call is left", func() bool { return len(v.r.calls) == 0 })
	v.runs(0)
}

// The 51st call at once gets 503. It does not need the database for that.
func TestManyCallsAtOnce(t *testing.T) {
	v := newEnv(t, nil)
	v.save(open)
	for range mostCalls {
		v.dial("POST /webhooks/x HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\n{")
	}
	v.until("50 calls", func() bool { return len(v.r.calls) == mostCalls })
	for range 3 {
		v.want("one more", v.post(`{}`), 503, `{"error":"busy"}`)
	}
	v.until("a line", func() bool { return len(v.said()) > 0 })
	if got := v.said(); !slices.Equal(got, []string{"webhooks: refused 1 call: busy: too many others were being handled"}) {
		t.Errorf("said %q", got)
	}
	if got := v.one(loggedRefusals); got != "null" {
		t.Errorf("events: %s", got)
	}
}

// Checking an input takes many times the memory of the body, so only a few calls do it at once. One
// whose turn does not come gets 503.
func TestChecksTakeTurns(t *testing.T) {
	v := newEnv(t, func(times *timing) { times.answer = 300 * time.Millisecond })
	v.save(open)
	for range cap(v.r.checks) {
		v.r.checks <- struct{}{}
	}
	v.want("no turn", v.post(`{}`), 503, `{"error":"busy"}`)
	<-v.r.checks
	for range 5 { // each one gives its turn back, also after a wrong input
		v.want("a wrong input", v.post(`[]`), 400, `{"error":"bad_input","problems":["input: schema: must be a JSON object"]}`)
	}
	v.started("the next one", v.post(`{}`), 202, "running")
}

// What is wrong on our side is not the caller's business, but the operator hears of it.
func TestFaultsOfOurs(t *testing.T) {
	v := newEnv(t, nil)
	_, err := v.store.Add(t.Context(), "ops", "discord.webhook", []byte(`{"url": "https://example.com/made-up"}`))
	v.ok(err)
	heard := func(line string) {
		t.Helper()
		v.until(line, func() bool { return slices.Contains(v.said(), "webhook h of workflow flow: refused 1 call: "+line) })
	}
	v.save(`"path": "/x", "auth": {"type": "bearer", "credential": "gone"}`)
	v.want("no credential", v.post(`{}`), 503, `{"error":"bad_credential"}`)
	heard(`bad_credential: there is no credential "gone"`)

	// A workflow that this engine cannot run yet. Who may call comes first.
	secret := v.secret("alert_hook_secret")
	b, err := spec.FS.ReadFile("examples/disk-cleanup.workflow.json")
	v.ok(err)
	_, err = save.Definition(t.Context(), v.conn, b, v.nodes, "tester")
	v.ok(err)
	alert := func(mac string) reply {
		return v.call("POST", "/webhooks/hooks/disk-alert", `{}`, "X-Signature", mac, "X-Delivery-Id", "1")
	}
	v.want("the example, with a wrong signature", alert("00"), 401, `{"error":"bad_signature"}`)
	v.want("the example", alert(sign(secret, `{}`)), 503, `{"error":"cannot_start"}`)
	v.until("why", func() bool {
		return slices.ContainsFunc(v.said(), func(s string) bool {
			return strings.HasPrefix(s, `webhook disk_alert of workflow disk_cleanup: refused 1 call: cannot_start: triage: type: this version of the engine cannot run a step of the type "agent"; `)
		})
	})
	v.runs(0)
}

// Definitions that no save lets through any more. In doubt nobody gets in.
func TestOldDefinitions(t *testing.T) {
	for name, change := range map[string][2]string{
		"a signature of a GET":        {"{triggers,0,auth}", `{"type": "hmac_sha256", "credential": "s"}`},
		"another way to check":        {"{triggers,0,auth}", `{"type": "mtls"}`},
		"no word about it":            {"{triggers,0,auth}", `null`},
		"steps that cannot be read":   {"{steps}", `5`},
		"nothing in it can be read":   {"{triggers,0,input}", `5`},
		"a step that cannot run here": {"{steps,0,type}", `"agent"`},
	} {
		t.Run(name, func(t *testing.T) {
			v := newEnv(t, nil)
			secret := v.secret("s")
			v.save(`"path": "/x", "method": "GET", "auth": {"type": "none"}, "input": {}`)
			tx, err := testdb.Owner(t, v.cfg).Begin(t.Context())
			v.ok(err)
			_, err = tx.Exec(t.Context(), `ALTER TABLE workflow_versions DISABLE TRIGGER USER`)
			v.ok(err)
			_, err = tx.Exec(t.Context(), `UPDATE workflow_versions SET definition = jsonb_set(definition, $1::text::text[], $2::text::jsonb)`, change[0], change[1])
			v.ok(err)
			_, err = tx.Exec(t.Context(), `ALTER TABLE workflow_versions ENABLE TRIGGER USER`)
			v.ok(err)
			v.ok(tx.Commit(t.Context()))
			v.want("the call", v.call("GET", "/webhooks/x", ``, "X-Hub-Signature-256", sign(secret, ``)), 503, `{"error":"cannot_start"}`)
			v.wantRefusals("cannot_start 1")
			v.runs(0)
		})
	}
}

// A save takes away the check while a call is read. The call was not let in by the old version, and
// is judged by the new one from the beginning, and the other way round.
func TestASaveDuringACall(t *testing.T) {
	v := newEnv(t, nil)
	v.secret("s")
	const strict = `"path": "/x", "auth": {"type": "bearer", "credential": "s"}`
	call := func(from, to string) int {
		t.Helper()
		v.save(from)
		conn := v.dial("POST /webhooks/x HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{")
		v.until("the call has begun", func() bool { return len(v.r.calls) == 1 })
		time.Sleep(200 * time.Millisecond) // it has read the definition and waits for the body
		v.save(to)
		_, err := io.WriteString(conn, "}")
		v.ok(err)
		return v.statusFrom(conn)
	}
	if got := call(open, strict); got != 401 {
		t.Errorf("a check that is new: %d", got)
	}
	v.runs(0)
	if got := call(open, open+`, "input": {"n": 2}`); got != 202 {
		t.Errorf("another version: %d", got)
	}
	if got := v.one(`SELECT input::text FROM runs`); got != `{"n": 2}` {
		t.Errorf("the input is that of the old version: %s", got)
	}
	if got := call(open, `"path": "/y", "auth": {"type": "none"}`); got != 404 {
		t.Errorf("the route is gone: %d", got)
	}
	v.runs(1)
}

// The first refused call gives an event at once. After that there is one for each interval, with the
// count, and a last one when the engine stops.
func TestRefusedCallsAreCounted(t *testing.T) {
	v := newEnv(t, func(times *timing) { times.quiet = 700 * time.Millisecond })
	v.secret("s")
	v.save(`"path": "/x", "auth": {"type": "bearer", "credential": "s"}, "dedupe_header": "X-Id"`)
	v.post(`{}`)
	v.wantRefusals("bad_token 1")
	for range 5 {
		v.post(`{}`)
	}
	time.Sleep(200 * time.Millisecond)
	if got := v.one(loggedRefusals); got != "bad_token 1" {
		t.Errorf("before the interval is over: %s", got)
	}
	v.wantRefusals("bad_token 1, bad_token 5")
	time.Sleep(3 * time.Second / 2) // nothing happens, so nothing is written, and it is forgotten
	v.wantRefusals("bad_token 1, bad_token 5")
	v.r.refused.mu.Lock()
	if n := len(v.r.refused.kinds); n != 0 {
		t.Errorf("%d kinds are still remembered", n)
	}
	v.r.refused.mu.Unlock()
	v.post(`{}`)
	v.wantRefusals("bad_token 1, bad_token 5, bad_token 1")
	v.post(`{}`)
	v.post(`{}`)
	v.stop()
	v.wantRefusals("bad_token 1, bad_token 5, bad_token 1, bad_token 2")
	if got := v.said(); !slices.Equal(got, []string{
		"webhook h of workflow flow: refused 1 call: bad_token", "webhook h of workflow flow: refused 5 calls: bad_token",
		"webhook h of workflow flow: refused 1 call: bad_token", "webhook h of workflow flow: refused 2 calls: bad_token",
	}) {
		t.Errorf("said %q", got)
	}
}

// Events that cannot be stored are stored later, and none is lost.
func TestRefusedCallsWhileTheLogIsClosed(t *testing.T) {
	v := newEnv(t, func(times *timing) { times.quiet = 50 * time.Millisecond })
	v.secret("s")
	v.save(`"path": "/x", "auth": {"type": "bearer", "credential": "s"}`)
	owner := testdb.Owner(t, v.cfg)
	_, err := owner.Exec(t.Context(), `REVOKE INSERT ON events FROM engine_app`)
	v.ok(err)
	for range 3 {
		v.want("a call", v.post(`{}`), 401, `{"error":"bad_token"}`)
	}
	v.until("a line", func() bool { return len(v.said()) > 0 })
	_, err = owner.Exec(t.Context(), `GRANT INSERT ON events TO engine_app`)
	v.ok(err)
	v.until("all three", func() bool {
		return v.one(`SELECT sum((data->>'count')::int)::text FROM events WHERE type = 'webhook.rejected'`) == "3"
	})
	v.until("it is over", func() bool {
		return slices.Contains(v.said(), "could not store which calls of webhooks were refused: this is over")
	})
	if got := v.said()[0]; !strings.HasPrefix(got, "could not store which calls of webhooks were refused: event webhook.rejected: ") {
		t.Errorf("said %q", got)
	}
}

// Without a database a call gets 503, and the operator is told why.
func TestNoDatabase(t *testing.T) {
	v := newEnv(t, nil)
	v.save(open)
	v.r.Pool.Close()
	v.want("a call", v.post(`{}`), 503, `{"error":"unavailable"}`)
	v.until("a line", func() bool { return slices.Contains(v.said(), "webhooks: refused 1 call: unavailable: closed pool") })
	v.runs(0)
}

// A database that does not answer keeps a call for a limited time only.
func TestASlowDatabase(t *testing.T) {
	v := newEnv(t, func(times *timing) { times.answer = 300 * time.Millisecond })
	v.save(open)
	holder := testdb.Engine(t, v.cfg)
	tx, err := holder.Begin(t.Context())
	v.ok(err)
	defer tx.Rollback(context.Background())
	_, err = tx.Exec(t.Context(), `LOCK TABLE runs IN SHARE MODE`)
	v.ok(err)
	began := time.Now()
	v.want("a call", v.post(`{}`), 503, `{"error":"unavailable"}`)
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("it took %v", took)
	}
	v.ok(tx.Rollback(t.Context()))
	v.runs(0)
}

// A caller that hangs up when it has sent everything starts a run all the same.
func TestACallerThatDoesNotWait(t *testing.T) {
	v := newEnv(t, nil)
	v.save(open)
	holder := testdb.Engine(t, v.cfg)
	tx, err := holder.Begin(t.Context())
	v.ok(err)
	_, err = tx.Exec(t.Context(), `LOCK TABLE runs IN SHARE MODE`) // it cannot be stored yet
	v.ok(err)
	conn := v.dial("POST /webhooks/x HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}")
	v.until("it is being stored", func() bool {
		return v.one(`SELECT (count(*) > 0)::text FROM pg_locks WHERE NOT granted`) == "true"
	})
	v.ok(conn.Close())
	time.Sleep(200 * time.Millisecond)
	v.ok(tx.Commit(t.Context()))
	v.until("the run", func() bool { return v.one(`SELECT count(*)::text FROM runs`) == "1" })
}

// A stop lets a call that has begun finish.
func TestStopDuringACall(t *testing.T) {
	v := newEnv(t, nil)
	v.save(open)
	conn := v.dial("POST /webhooks/x HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{")
	v.until("the call has begun", func() bool { return len(v.r.calls) == 1 })
	stopped := make(chan struct{})
	go func() {
		v.stop()
		close(stopped)
	}()
	v.until("no new calls", func() bool {
		c, err := net.Dial("tcp", v.addr)
		if err == nil {
			c.Close()
		}
		return err != nil
	})
	select {
	case <-stopped:
		t.Fatal("it did not wait for the call")
	default:
	}
	_, err := io.WriteString(conn, "}")
	v.ok(err)
	if got := v.statusFrom(conn); got != 202 {
		t.Errorf("the call got %d", got)
	}
	<-stopped
	v.runs(1)
}

// The secret is nowhere, whatever a caller does with it: not in the database, not in the output of
// the engine and not in an answer.
func TestSecretsStayOut(t *testing.T) {
	v := newEnv(t, func(times *timing) { times.quiet = 10 * time.Millisecond })
	token, key := v.secret("token"), v.secret("key")
	var answers strings.Builder
	post := func(status int, body string, headers ...string) {
		t.Helper()
		got := v.post(body, headers...)
		if got.status != status {
			t.Errorf("got %d %s, want %d", got.status, got.body, status)
		}
		answers.WriteString(got.body)
	}
	for _, more := range []string{`, "dedupe_header": "X-Id"`, ``} {
		v.save(`"path": "/x", "auth": {"type": "bearer", "credential": "token"}`+more, `"input": {"type": "object", "properties": {"n": {"type": "integer"}}}`, oneStep)
		in := []string{"Authorization", "Bearer " + token, "X-Id", "1"}
		post(202, `{"echo": "my token is `+token+`", "`+token+`": 1, "deep": [{"x": "`+token+`"}]}`, in...)
		post(400, `{"n": "`+token+`"}`, in...)
		post(400, `"`+token+`"`, in...)
		post(401, `{}`, "Authorization", "Basic "+token, "X-Id", "1")
		post(401, `{}`, "Authorization", "Bearer x"+token, "X-Id", "1")
	}
	v.save(`"path": "/x", "auth": {"type": "bearer", "credential": "token"}, "dedupe_header": "X-Id"`)
	post(400, `{}`, "Authorization", "Bearer "+token, "X-Id", token)
	v.save(`"path": "/x", "method": "GET", "auth": {"type": "bearer", "credential": "token"}`)
	if got := v.call("GET", "/webhooks/x?token="+token, ``, "Authorization", "Bearer "+token); got.status != 202 {
		t.Errorf("a GET: %v", got)
	}
	v.save(`"path": "/x", "auth": {"type": "hmac_sha256", "credential": "key"}`)
	body := `{"key": "` + key + `"}`
	post(202, body, "X-Hub-Signature-256", sign(key, body))
	post(401, body, "X-Hub-Signature-256", key)
	v.stop()

	if got := v.one(`SELECT count(*)::text FROM runs WHERE input::text LIKE '%[secret]%'`); got != "4" {
		t.Errorf("%s runs had a secret in their input, want 4", got)
	}
	texts := []string{token, key, hex.EncodeToString([]byte(token)), hex.EncodeToString([]byte(key))}
	owner := testdb.Owner(t, v.cfg)
	rows, _ := owner.Query(t.Context(), `SELECT tablename::text FROM pg_tables WHERE schemaname = 'public'`)
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	v.ok(err)
	if !slices.Contains(tables, "events") || !slices.Contains(tables, "runs") {
		t.Fatalf("tables: %v", tables)
	}
	for _, s := range texts {
		for _, table := range tables {
			var n int
			v.ok(owner.QueryRow(t.Context(), `SELECT count(*) FROM `+pgx.Identifier{table}.Sanitize()+` x WHERE strpos(x::text, $1) > 0`, s).Scan(&n))
			if n > 0 {
				t.Errorf("%d rows of %s have a secret", n, table)
			}
		}
		if strings.Contains(strings.Join(v.said(), "\n"), s) || strings.Contains(answers.String(), s) {
			t.Error("a line or an answer has a secret")
		}
	}
}
