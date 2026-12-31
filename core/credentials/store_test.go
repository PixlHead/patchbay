package credentials

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/core/testnodes"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
)

// These tests need the development Postgres: make db-up. Each has a database of its own
// and works as wf_engine.

type env struct {
	*testing.T
	cfg   migrate.Config
	conn  *pgx.Conn
	line  string // of the key file: the key k1
	store *Store
}

func setup(t *testing.T) *env {
	t.Helper()
	t.Parallel()
	cfg := testdb.New(t)
	e := &env{T: t, cfg: cfg, conn: testdb.Engine(t, cfg), line: "k1 " + newKey()}
	e.store = &Store{Conn: e.conn, Nodes: testnodes.Catalog(t), Keys: readKeys(t, e.line), Operator: "wf_engine"}
	return e
}

// with returns the store as an engine with another key file has it.
func (e *env) with(lines ...string) *Store {
	e.Helper()
	s := *e.store
	s.Keys = readKeys(e, lines...)
	return &s
}

func must[T any](t testing.TB) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func (e *env) exec(sql string, args ...any) {
	e.Helper()
	if _, err := e.conn.Exec(e.Context(), sql, args...); err != nil {
		e.Fatal(err)
	}
}

// owner runs what only the owner of the tables may do.
func (e *env) owner(sql string) {
	e.Helper()
	if _, err := testdb.Owner(e, e.cfg).Exec(e.Context(), sql); err != nil {
		e.Fatal(err)
	}
}

// lines runs a query that gives one text a row.
func (e *env) lines(sql string, args ...any) []string {
	e.Helper()
	rows, err := e.conn.Query(e.Context(), sql, args...)
	if err != nil {
		e.Fatal(err)
	}
	return must[[]string](e)(pgx.CollectRows(rows, pgx.RowTo[string]))
}

func (e *env) rows() []string {
	return e.lines(`SELECT to_jsonb(c)::text FROM credentials c ORDER BY name`)
}

// events lists the event log, one line for each event.
func (e *env) events() []string {
	return e.lines(`SELECT concat_ws(' ', type, actor_type, actor_id, data->>'name', data->>'type', data->>'key_id',
		(SELECT count(*) FROM jsonb_object_keys(data))) FROM events ORDER BY id`)
}

func (e *env) equal(what string, got, want []string) {
	e.Helper()
	if !slices.Equal(got, want) {
		e.Errorf("%s\ngot\n  %s\nwant\n  %s", what, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func hook(url string) []byte { return fmt.Appendf(nil, `{"url": %q}`, url) }

func node(t testing.TB, c *catalog.Catalog, ref string) catalog.Node {
	t.Helper()
	n, ok := c.Node(ref)
	if !ok {
		t.Fatalf("there is no node %s", ref)
	}
	return n
}

// url reads the credential as a step of discord.send_message does.
func (e *env) url(s *Store, name string) (string, error) {
	e.Helper()
	slots, _, err := s.Read(e.Context(), node(e, s.Nodes, "discord.send_message"), map[string]string{"webhook": name})
	if err != nil {
		return "", err
	}
	var v struct{ URL string }
	if err := json.Unmarshal(slots["webhook"], &v); err != nil || len(slots) != 1 {
		e.Fatalf("%d slots, %v", len(slots), err)
	}
	return v.URL, nil
}

// The life of a credential, with the exact events. Each has the name, the type and the
// key id, and nothing else.
func TestLifeOfACredential(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	one, two := rand.Text(), rand.Text()
	expect := func(what string, s *Store, want string) {
		t.Helper()
		if got, err := e.url(s, "alerts"); err != nil || got != want {
			t.Errorf("%s: another value comes back, error %v", what, err)
		}
	}
	rotated := func() bool {
		return e.lines(`SELECT (rotated_at IS NOT NULL)::text FROM credentials WHERE name = 'alerts'`)[0] == "true"
	}

	c := must[Credential](t)(e.store.Add(ctx, "alerts", "discord.webhook", hook(one)))
	if c.Name != "alerts" || c.Type != "discord.webhook" || c.KeyID != "k1" || c.Short != nil {
		t.Errorf("added %+v", c)
	}
	must[Credential](t)(e.store.Add(ctx, "ops_ssh", "ssh.key", fmt.Appendf(nil, `{"private_key": %q, "known_hosts": %q}`, rand.Text(), rand.Text())))
	expect("added", e.store, one)

	// To another key: the values stay, and the old key is no longer needed.
	line2 := "k2 " + newKey()
	all := must[[]Credential](t)(e.with(line2, e.line).Reencrypt(ctx))
	if len(all) != 2 || all[0].Name != "alerts" || all[1].Name != "ops_ssh" || all[0].KeyID != "k2" {
		t.Errorf("encrypted again: %+v", all)
	}
	e.equal("key ids", e.lines(`SELECT name || ' ' || key_id FROM credentials ORDER BY name`), []string{"alerts k2", "ops_ssh k2"})
	if rotated() {
		t.Error("another key set rotated_at")
	}
	k2 := e.with(line2)
	expect("with the new key only", k2, one)
	if _, err := e.url(e.store, "alerts"); err == nil {
		t.Error("the old key still decrypts it")
	}

	// A new value needs no old key. It is used by the next read.
	line3 := "k3 " + newKey()
	k3 := e.with(line3)
	if c := must[Credential](t)(k3.Rotate(ctx, "alerts", hook(two))); c.KeyID != "k3" || c.Type != "discord.webhook" {
		t.Errorf("rotated %+v", c)
	}
	expect("rotated", k3, two)
	if !rotated() {
		t.Error("a new value did not set rotated_at")
	}

	// Delete needs neither the keys nor the nodes.
	if c := must[Credential](t)((&Store{Conn: e.conn, Operator: "wf_engine"}).Delete(ctx, "alerts")); c.Type != "discord.webhook" || c.KeyID != "k3" {
		t.Errorf("deleted %+v", c)
	}
	e.equal("what is left", e.lines(`SELECT name FROM credentials`), []string{"ops_ssh"})
	e.equal("events", e.events(), []string{
		"credential.added operator wf_engine alerts discord.webhook k1 3",
		"credential.added operator wf_engine ops_ssh ssh.key k1 3",
		"credential.reencrypted operator wf_engine alerts discord.webhook k2 3",
		"credential.reencrypted operator wf_engine ops_ssh ssh.key k2 3",
		"credential.rotated operator wf_engine alerts discord.webhook k3 3",
		"credential.deleted operator wf_engine alerts discord.webhook k3 3",
	})
}

// What is refused changes nothing and logs nothing.
func TestRefused(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	secret := rand.Text()
	must[Credential](t)(e.store.Add(ctx, "alerts", "discord.webhook", hook(rand.Text())))
	rows, events := e.rows(), e.events()
	add := func(name, kind, value string) func() error {
		return func() error { _, err := e.store.Add(ctx, name, kind, []byte(value)); return err }
	}
	rotate := func(name, value string) func() error {
		return func() error { _, err := e.store.Rotate(ctx, name, []byte(value)); return err }
	}
	good := string(hook(secret))
	for _, tc := range []struct {
		name string
		do   func() error
		want string
	}{
		{"a taken name", add("alerts", "discord.webhook", good), `there is a credential "alerts" already: rotate replaces its value`},
		{"a malformed name", add("Ops-SSH", "discord.webhook", good), `"Ops-SSH" is not a name for a credential: use up to 63 lower-case letters, digits and underscores, with a letter first`},
		{"an unknown type", add("x", "discord.token", good), `this build has no credential type "discord.token"`},
		{"an unlisted field", add("x", "discord.webhook", `{"url": "u", "`+secret+`": "x"}`), "the value was not accepted: it has a field that the type discord.webhook does not list. The type has: url"},
		{"not a string", add("x", "discord.webhook", `{"url": ["`+secret+`"]}`), `the value was not accepted: the field "url" is not a string`},
		{"an unlisted field, in a new value", rotate("alerts", `{"url": "u", "`+secret+`": "x"}`), "the value was not accepted: it has a field that the type discord.webhook does not list. The type has: url"},
		{"not a string, in a new value", rotate("alerts", `{"url": 8675309123}`), `the value was not accepted: the field "url" is not a string`},
		{"a new value for nothing", rotate("none", good), `there is no credential "none"`},
		{"deleting nothing", func() error { _, err := e.store.Delete(ctx, "none"); return err }, `there is no credential "none"`},
	} {
		if err := tc.do(); err == nil || err.Error() != tc.want {
			t.Errorf("%s:\ngot  %v\nwant %s", tc.name, err, tc.want)
		}
		e.equal(tc.name+": the credentials", e.rows(), rows)
		e.equal(tc.name+": the events", e.events(), events)
	}
}

// A change and its event share a transaction: without the event there is no change.
func TestNoChangeWithoutItsEvent(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	for _, name := range []string{"a", "b"} {
		must[Credential](t)(e.store.Add(ctx, name, "discord.webhook", hook(rand.Text())))
	}
	rows, events := e.rows(), e.events()
	changes := []struct {
		what string
		do   func() error
	}{
		{"add", func() error { _, err := e.store.Add(ctx, "c", "discord.webhook", hook(rand.Text())); return err }},
		{"rotate", func() error { _, err := e.store.Rotate(ctx, "a", hook(rand.Text())); return err }},
		{"rotate --key", func() error { _, err := e.store.Reencrypt(ctx); return err }},
		{"delete", func() error { _, err := e.store.Delete(ctx, "a"); return err }},
	}
	// The second event of a transaction fails too, for the two of rotate --key.
	for _, when := range []string{"true", "NEW.data->>'name' = 'b'"} {
		e.owner(`CREATE OR REPLACE FUNCTION no_event() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN IF ` + when + ` THEN RAISE EXCEPTION 'no event'; END IF; RETURN NEW; END $$;
			CREATE OR REPLACE TRIGGER no_event BEFORE INSERT ON events FOR EACH ROW EXECUTE FUNCTION no_event()`)
		for _, change := range changes {
			if when != "true" && change.what != "rotate --key" {
				continue
			}
			if err := change.do(); err == nil || !strings.Contains(err.Error(), "no event") {
				t.Errorf("%s: %v", change.what, err)
			}
			e.equal(change.what+": the credentials", e.rows(), rows)
			e.equal(change.what+": the events", e.events(), events)
		}
	}
	e.owner(`DROP TRIGGER no_event ON events`)
	for _, change := range changes {
		before := e.rows()
		if err := change.do(); err != nil || slices.Equal(e.rows(), before) {
			t.Errorf("%s changed nothing once events work: %v", change.what, err)
		}
	}
}

// One credential that cannot be decrypted stops the move to another key, and every such
// credential is named.
func TestReencryptAllOrNone(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	lost := e.with("k0 " + newKey())
	for _, name := range []string{"a", "c", "e"} {
		must[Credential](t)(e.store.Add(ctx, name, "discord.webhook", hook(rand.Text())))
	}
	for _, name := range []string{"b", "d"} {
		must[Credential](t)(lost.Add(ctx, name, "discord.webhook", hook(rand.Text())))
	}
	rows, events := e.rows(), e.events()
	const want = `credential "b": it is encrypted with the key "k0", which is not in the key file` + "\n" +
		`credential "d": it is encrypted with the key "k0", which is not in the key file`
	if _, err := e.with("k2 "+newKey(), e.line).Reencrypt(ctx); err == nil || err.Error() != want {
		t.Errorf("got %v", err)
	}
	e.equal("the credentials", e.rows(), rows)
	e.equal("the events", e.events(), events)
}

// A value replaced while everything moves to another key is never lost.
func TestRotateDuringReencrypt(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	for _, name := range []string{"alerts", "b", "c", "d"} {
		must[Credential](t)(e.store.Add(ctx, name, "discord.webhook", hook(rand.Text())))
	}
	mover := *e.store
	mover.Conn = testdb.Engine(t, e.cfg)
	stop, stopped := make(chan struct{}), make(chan error, 1)
	moves := 0
	go func() {
		for {
			select {
			case <-stop:
				stopped <- nil
				return
			default:
			}
			if _, err := mover.Reencrypt(ctx); err != nil {
				stopped <- err
				return
			}
			moves++
		}
	}()
	for range 100 {
		value := rand.Text()
		must[Credential](t)(e.store.Rotate(ctx, "alerts", hook(value)))
		if got, err := e.url(e.store, "alerts"); err != nil || got != value {
			t.Fatalf("the new value is gone, error %v", err)
		}
	}
	close(stop)
	if err := <-stopped; err != nil || moves == 0 {
		t.Errorf("%d moves, error %v", moves, err)
	}
}

func TestShortValues(t *testing.T) {
	e := setup(t)
	for i, tc := range []struct{ passphrase, want string }{
		{"", ""}, {"1234567", "passphrase"}, {"1234567\n", "passphrase"}, {"12345678", ""}, {"пароль1", "passphrase"},
	} {
		value, _ := json.Marshal(map[string]string{"private_key": rand.Text() + "\nAB==\n", "known_hosts": rand.Text(), "passphrase": tc.passphrase})
		name := fmt.Sprintf("c%d", i)
		c := must[Credential](t)(e.store.Add(t.Context(), name, "ssh.key", value))
		if got := strings.Join(c.Short, ","); got != tc.want {
			t.Errorf("add %q: %q", tc.passphrase, got)
		}
		c = must[Credential](t)(e.store.Rotate(t.Context(), name, value))
		if got := strings.Join(c.Short, ","); got != tc.want {
			t.Errorf("rotate %q: %q", tc.passphrase, got)
		}
	}
}

// badCredential checks that a step fails with this message and is not tried again.
func badCredential(t *testing.T, what string, err error, want string) {
	t.Helper()
	got, ok := errors.AsType[*sdk.Error](err)
	if !ok || got.Code != "bad_credential" || got.Retryable || got.Message != want {
		t.Errorf("%s:\ngot  %#v\nwant %s", what, err, want)
	}
}

func TestReadErrors(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	must[Credential](t)(e.store.Add(ctx, "ops_ssh", "ssh.key", fmt.Appendf(nil, `{"private_key": %q, "known_hosts": %q}`, rand.Text(), rand.Text())))
	const changed = `the credential "x" for the slot "webhook": it cannot be decrypted: the stored row was changed, or the key "k1" is another one now`
	for _, tc := range []struct{ name, credential, change, want string }{
		{"missing", "none", ``, `the credential "none" for the slot "webhook": it does not exist`},
		{"the wrong type", "ops_ssh", ``, `the credential "ops_ssh" for the slot "webhook": it has the type ssh.key, and the slot takes discord.webhook`},
		{"copied from another row", "x", `UPDATE credentials SET ciphertext = (SELECT ciphertext FROM credentials WHERE name = 'y') WHERE name = 'x'`, changed},
		{"renamed", "z", `UPDATE credentials SET name = 'z' WHERE name = 'x'`, strings.Replace(changed, `"x"`, `"z"`, 1)},
		{"given another type", "ops_ssh", `UPDATE credentials SET type = 'discord.webhook' WHERE name = 'ops_ssh'`, strings.Replace(changed, `"x"`, `"ops_ssh"`, 1)},
		{"given another key id", "x", `UPDATE credentials SET key_id = 'k2' WHERE name = 'x'`, strings.Replace(changed, `"k1"`, `"k2"`, 1)},
		{"a lost key", "x", `UPDATE credentials SET key_id = 'k9' WHERE name = 'x'`, `the credential "x" for the slot "webhook": it is encrypted with the key "k9", which is not in the key file`},
		{"cut", "x", `UPDATE credentials SET ciphertext = substr(ciphertext, 1, 20) WHERE name = 'x'`, changed},
		{"empty", "x", `UPDATE credentials SET ciphertext = '' WHERE name = 'x'`, changed},
	} {
		store := e.with(e.line, "k2 "+newKey())
		e.exec(`DELETE FROM credentials WHERE name IN ('x', 'y', 'z')`)
		for _, name := range []string{"x", "y"} {
			must[Credential](t)(store.Add(ctx, name, "discord.webhook", hook(rand.Text())))
		}
		if tc.change != "" {
			e.exec(tc.change)
		}
		_, err := e.url(store, tc.credential)
		badCredential(t, tc.name, err, tc.want)
	}

	e.exec(`DELETE FROM credentials WHERE name = 'x'`)
	must[Credential](t)(e.store.Add(ctx, "x", "discord.webhook", hook(rand.Text())))
	_, err := e.url(e.with("k1 "+newKey()), "x")
	badCredential(t, "another key with the same id", err, changed)

	_, _, err = e.store.Read(ctx, node(t, e.store.Nodes, "discord.send_message"), nil)
	badCredential(t, "a slot with nothing bound", err, `there is no credential for the slot "webhook"`)

	// A node without credentials needs none, and gets a filter all the same.
	slots, filter, err := e.store.Read(ctx, catalog.Node{Ref: "a.b"}, nil)
	if err != nil || len(slots) != 0 || filter.Text("text") != "text" {
		t.Errorf("no slots: %v, %v", slots, err)
	}

	// The step is not to blame when the database is gone.
	e.conn.Close(ctx)
	if _, err = e.url(e.store, "x"); err == nil {
		t.Error("a closed connection gave a credential")
	} else if _, ok := errors.AsType[*sdk.Error](err); ok {
		t.Errorf("a lost database looks like the step's error: %v", err)
	}
}

// The module may have changed since the value was stored.
func TestStoredValueNoLongerFits(t *testing.T) {
	e := setup(t)
	version := func(fields ...string) *Store {
		quoted := make([]string, len(fields))
		for i, f := range fields {
			quoted[i] = fmt.Sprintf(`%q: {"type": "string"}`, f)
		}
		required, _ := json.Marshal(fields)
		schema := fmt.Sprintf(`{"type": "object", "properties": {%s}, "required": %s}`, strings.Join(quoted, ", "), required)
		var use sdk.Node
		if len(fields) == 1 {
			use = testnodes.Idle[struct {
				Key struct {
					A sdk.Secret `json:"a"`
				} `json:"key"`
			}]()
		} else {
			use = testnodes.Idle[struct {
				Key struct {
					A sdk.Secret `json:"a"`
					B sdk.Secret `json:"b"`
				} `json:"key"`
			}]()
		}
		s := *e.store
		s.Nodes = testnodes.Catalog(t, module("m", schema, use))
		return &s
	}
	one, two := version("a"), version("a", "b")
	must[Credential](t)(one.Add(t.Context(), "small", "m.key", fmt.Appendf(nil, `{"a": %q}`, rand.Text())))
	must[Credential](t)(two.Add(t.Context(), "large", "m.key", fmt.Appendf(nil, `{"a": %q, "b": %q}`, rand.Text(), rand.Text())))
	read := func(s *Store, name string) error {
		_, _, err := s.Read(t.Context(), node(t, s.Nodes, "m.use"), map[string]string{"key": name})
		return err
	}
	if err := errors.Join(read(one, "small"), read(two, "large")); err != nil {
		t.Error(err)
	}
	const start = `for the slot "key": the stored value does not fit the type any more: `
	badCredential(t, "a field was added", read(two, "small"), `the credential "small" `+start+`the field "b" is missing`)
	badCredential(t, "a field was removed", read(one, "large"), `the credential "large" `+start+`it has a field that the type m.key does not list. The type has: a`)
}

// The secret of a webhook has a type of its own, which every build has.
func TestWebhookSecret(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	secret := rand.Text()
	add := func(name, value string) error {
		_, err := e.store.Add(ctx, name, catalog.WebhookSecret, fmt.Appendf(nil, `{"secret": %q}`, value))
		return err
	}
	if err := add("hook", secret); err != nil {
		t.Fatal(err)
	}
	got, filter, err := e.store.WebhookSecret(ctx, "hook")
	if err != nil || got.Reveal() != secret || filter.Text("a "+secret) != "a [secret]" {
		t.Errorf("got another secret, or %v", err)
	}
	next := rand.Text()
	must[Credential](t)(e.store.Rotate(ctx, "hook", fmt.Appendf(nil, `{"secret": %q}`, next)))
	if got, _, err := e.store.WebhookSecret(ctx, "hook"); err != nil || got.Reveal() != next {
		t.Errorf("after rotate: another secret, or %v", err)
	}

	if err := add("just_enough", "sixteen letters!"); err != nil {
		t.Error(err)
	}
	const refused = `the value was not accepted: the field "secret" breaks the rule "%s" of the type engine.webhook_secret`
	for value, rule := range map[string]string{
		"fifteen letters": "minLength", secret + "\n": "pattern", " " + secret: "pattern",
	} {
		if err := add("bad", value); err == nil || err.Error() != fmt.Sprintf(refused, rule) {
			t.Errorf("%d characters: %v, want the rule %s", len(value), err, rule)
		}
	}
	_, err = e.store.Add(ctx, "bad", catalog.WebhookSecret, []byte(`{}`))
	if want := `the value was not accepted: the field "secret" is missing`; err == nil || err.Error() != want {
		t.Errorf("no secret: %v", err)
	}

	must[Credential](t)(e.store.Add(ctx, "ops", "discord.webhook", hook(rand.Text())))
	_, _, err = e.store.WebhookSecret(ctx, "none")
	badCredential(t, "missing", err, `there is no credential "none"`)
	_, _, err = e.store.WebhookSecret(ctx, "ops")
	badCredential(t, "the wrong type", err, `the credential "ops" has the type discord.webhook, and a webhook takes engine.webhook_secret`)
	_, _, err = e.with("k1 "+newKey()).WebhookSecret(ctx, "hook")
	badCredential(t, "another key", err, `the credential "hook": it cannot be decrypted: the stored row was changed, or the key "k1" is another one now`)

	e.conn.Close(ctx)
	if _, _, err := e.store.WebhookSecret(ctx, "hook"); err == nil {
		t.Error("read it without a database")
	} else if _, ours := errors.AsType[*sdk.Error](err); ours {
		t.Errorf("without a database the credential is to blame: %v", err)
	}
}
