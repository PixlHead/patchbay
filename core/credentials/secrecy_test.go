package credentials

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/core/testnodes"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type leakyKey struct {
	Key struct {
		Token sdk.Secret `json:"token"`
		PEM   sdk.Secret `json:"pem"`
	} `json:"key"`
}

// leak is a node that does everything wrong: it writes its credential to all three
// streams, and then returns it, fails with it or panics with it.
func leak(_ context.Context, call sdk.Call[struct {
	How string `json:"how"`
}, leakyKey]) (map[string]any, error) {
	token, pem := call.Credentials.Key.Token.Reveal(), call.Credentials.Key.PEM.Reveal()
	fmt.Fprintf(call.Log.Stdout, "token=%s\n%s", token, pem)
	fmt.Fprintf(call.Log.Stderr, "bad token %s!\n", token)
	call.Log.Printf("signed in with %s and %s", token, call.Credentials.Key)
	switch call.Params.How {
	case "fail":
		return nil, sdk.Retry("refused", "the server said: %s\n%s", token, pem)
	case "panic":
		panic("cannot use " + pem)
	}
	return map[string]any{"token": token, "list": []string{"x" + pem}, token: 1, "ok": true}, nil
}

const leakyModule = `{
	"manifest_version": "v1alpha1", "module": "leaky", "version": "1.0.0", "title": "T",
	"credential_types": {"key": {"title": "K", "schema": {"type": "object", "properties": {"token": {"type": "string"}, "pem": {"type": "string"}}}}},
	"nodes": [{"name": "leak", "title": "L", "description": "D", "params": {"type": "object", "properties": {"how": {"type": "string"}}},
		"credentials": {"key": "key"}, "capabilities": [], "idempotency": "safe"}]}`

func uuid() pgtype.UUID {
	id := pgtype.UUID{Valid: true}
	rand.Read(id.Bytes[:])
	return id
}

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

// attempt runs the next step in the queue, with the statements a worker will use (M3).
// With filtered false it stores what the node gave as it is.
func (e *env) attempt(filtered bool) {
	e.Helper()
	ctx := e.Context()
	step := must[db.ClaimStepRow](e)(db.New(e.conn).ClaimStep(ctx, db.ClaimStepParams{WorkerID: text("w1"), Column2: []string{"default"}}))
	var input struct {
		With        json.RawMessage
		Credentials map[string]string
	}
	if err := json.Unmarshal(step.Input, &input); err != nil {
		e.Fatal(err)
	}
	n := node(e, e.store.Nodes, step.Node.String)
	slots, filter, err := e.store.Read(ctx, n, input.Credentials)
	if err != nil {
		e.Fatal(err)
	}
	if !filtered {
		filter = newFilter(nil)
	}
	var stdout, stderr, notes bytes.Buffer
	output, err := n.Func.Run(ctx, sdk.Request{
		Params: input.With, Credentials: slots, Key: "key", Log: &sdk.Log{Stdout: &stdout, Stderr: &stderr, Notes: &notes},
	})
	var streams, lines []string
	for _, s := range []struct {
		name string
		from io.Reader
	}{{"stdout", &stdout}, {"stderr", &stderr}, {"engine", &notes}} {
		for line := range strings.Lines(string(must[[]byte](e)(io.ReadAll(s.from)))) {
			streams, lines = append(streams, s.name), append(lines, filter.Text(strings.TrimSuffix(line, "\n")))
		}
	}
	if err := db.New(e.conn).InsertStepLogs(ctx, db.InsertStepLogsParams{Column1: step.ID, Column2: step.Attempt, Column3: streams, Column4: lines}); err != nil {
		e.Fatal(err)
	}
	// The event carries the error, so that the test covers events too.
	event := db.AppendEventParams{Type: "step.succeeded", RunID: step.RunID, StepID: step.ID, ActorType: "worker", ActorID: text("w1"), Data: []byte(`{}`)}
	if err := pgx.BeginFunc(ctx, e.conn, func(tx pgx.Tx) error {
		q := db.New(tx)
		if failure, ok := errors.AsType[*sdk.Error](err); ok {
			data, err := json.Marshal(filter.Error(failure))
			if err != nil {
				return err
			}
			event.Type, event.Data = "step.failed", data
			if _, err := q.FailStep(ctx, db.FailStepParams{ID: step.ID, WorkerID: text("w1"), Attempt: step.Attempt, Error: data}); err != nil {
				return err
			}
			return q.AppendEvent(ctx, event)
		}
		output, err := filter.Output(output)
		if err != nil {
			return err
		}
		if _, err := q.CompleteStep(ctx, db.CompleteStepParams{ID: step.ID, WorkerID: text("w1"), Attempt: step.Attempt, Output: output}); err != nil {
			return err
		}
		return q.AppendEvent(ctx, event)
	}); err != nil {
		e.Fatal(err)
	}
}

// found lists every column in the database that holds one of the texts.
func (e *env) found(texts []string) []string {
	e.Helper()
	ctx := e.Context()
	owner := testdb.Owner(e, e.cfg) // may read every table
	rows, _ := owner.Query(ctx, `
		SELECT table_name || '.' || column_name FROM information_schema.columns JOIN information_schema.tables USING (table_schema, table_name)
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY 1`)
	columns := must[[]string](e)(pgx.CollectRows(rows, pgx.RowTo[string]))
	for _, needed := range []string{"steps.input", "steps.output", "steps.error", "events.data", "step_logs.line", "credentials.ciphertext", "workflow_versions.definition"} {
		if !slices.Contains(columns, needed) {
			e.Fatalf("%s is not among the columns to search", needed)
		}
	}
	places := map[string]bool{}
	for _, c := range columns {
		table, column, _ := strings.Cut(c, ".")
		if strings.HasPrefix(table, "events_") {
			continue // a month of the table events
		}
		// JSON is searched in both forms: as stored, and with its escapes undone.
		sql := fmt.Sprintf(`SELECT %[1]s::text FROM %[2]s WHERE %[1]s IS NOT NULL`, pgx.Identifier{column}.Sanitize(), pgx.Identifier{table}.Sanitize())
		rows, _ := owner.Query(ctx, sql)
		for _, v := range must[[]string](e)(pgx.CollectRows(rows, pgx.RowTo[string])) {
			unescaped := strings.NewReplacer(`\n`, "\n", `\"`, `"`, `\\`, `\`).Replace(v)
			for _, s := range texts {
				if strings.Contains(v, s) || strings.Contains(unescaped, s) {
					places[c] = true
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(places))
}

// The last item of M2's "Done when" list: a credential's value never reaches a step
// input, an event or a log line. Nor any other column of any table.
func TestValuesNeverReachTheDatabase(t *testing.T) {
	for _, filtered := range []bool{true, false} {
		t.Run(map[bool]string{true: "filtered", false: "the same without the filter"}[filtered], func(t *testing.T) {
			e := setup(t)
			ctx := t.Context()
			e.store.Nodes = testnodes.Catalog(t, sdk.Module{Manifest: []byte(leakyModule), Nodes: map[string]sdk.Node{"leak": sdk.New(leak)}})
			token, old, first, last := rand.Text(), rand.Text(), rand.Text(), rand.Text()
			value := func(token string) []byte {
				b, _ := json.Marshal(map[string]string{"token": token, "pem": first + "\n" + last + "\n"})
				return b
			}

			// Through every change that a credential can go through.
			must[Credential](t)(e.store.Add(ctx, "ops", "leaky.key", value(old)))
			must[Credential](t)(e.store.Rotate(ctx, "ops", value(token)))
			e.store = e.with("k2 "+newKey(), e.line)
			must[[]Credential](t)(e.store.Reencrypt(ctx))
			must[Credential](t)(e.store.Add(ctx, "gone", "leaky.key", value(old)))
			must[Credential](t)(e.store.Delete(ctx, "gone"))
			if _, err := e.store.Add(ctx, "ops", "leaky.key", value(token)); err == nil {
				t.Error("a taken name was accepted")
			}

			// A saved workflow, and a run of it with one step for each way to leak.
			var steps []string
			ways := []string{"return", "fail", "panic"}
			for _, how := range ways {
				steps = append(steps, fmt.Sprintf(`{"id": %q, "type": "node", "node": "leaky.leak", "credentials": {"key": "ops"}, "with": {"how": %[1]q}}`, how))
			}
			doc := fmt.Sprintf(`{"schema_version": "v1alpha1", "id": "w", "name": "W", "steps": [%s]}`, strings.Join(steps, ", "))
			if _, err := save.Definition(ctx, e.conn, []byte(doc), e.store.Nodes, "wf_engine"); err != nil {
				t.Fatal(err)
			}
			q := db.New(e.conn)
			version := must[db.GetWorkflowRow](t)(q.GetWorkflow(ctx, "w")).CurrentVersionID.Int64
			var policy int64
			if err := e.conn.QueryRow(ctx, `INSERT INTO policy_versions (version, document) VALUES (1, '{}') RETURNING id`).Scan(&policy); err != nil {
				t.Fatal(err)
			}
			run, scope := uuid(), uuid()
			must[pgtype.UUID](t)(q.CreateRun(ctx, db.CreateRunParams{ID: run, WorkflowID: "w", VersionID: version, PolicyVersionID: policy, Status: "running", Lane: "default", Priority: 50, Input: []byte(`{}`)}))
			if err := q.CreateScope(ctx, db.CreateScopeParams{ID: scope, RunID: run}); err != nil {
				t.Fatal(err)
			}
			for _, how := range ways {
				id := uuid()
				if err := q.InsertStep(ctx, db.InsertStepParams{
					ID: id, ScopeID: scope, RunID: run, StepKey: how, Path: how, Kind: "node", Node: text("leaky.leak"), NodeVersion: text("1.0.0"),
					Status: "pending", RerunSafe: true, MaxAttempts: 1, Lane: "default", Priority: 50,
				}); err != nil {
					t.Fatal(err)
				}
				// The form of the input is the one in the design note.
				input := fmt.Sprintf(`{"with": {"how": %q}, "credentials": {"key": "ops"}}`, how)
				must[pgtype.UUID](t)(q.QueueStep(ctx, db.QueueStepParams{ID: id, Input: []byte(input)}))
				e.attempt(filtered)
			}
			e.equal("the steps", e.lines(`SELECT step_key || ' ' || status || ' ' || COALESCE(error->>'code', '') FROM steps ORDER BY seq`),
				[]string{"return success ", "fail failed refused", "panic failed panic"})

			var texts []string
			for _, s := range []string{token, old, first, last} {
				texts = append(texts, s, hex.EncodeToString([]byte(s)), base64.StdEncoding.EncodeToString([]byte(s)))
			}
			// Without the filter the values are in all of these, or the search would prove nothing.
			want := []string{"events.data", "step_logs.line", "steps.error", "steps.output"}
			if filtered {
				want = nil
				hiddenIn := e.lines(`SELECT DISTINCT p FROM (
					SELECT 'output' p FROM steps WHERE output::text LIKE '%[secret]%' UNION ALL
					SELECT 'error' FROM steps WHERE error::text LIKE '%[secret]%' UNION ALL
					SELECT 'event' FROM events WHERE data::text LIKE '%[secret]%' UNION ALL
					SELECT stream FROM step_logs WHERE line LIKE '%[secret]%') x ORDER BY p`)
				e.equal("where [secret] is", hiddenIn, []string{"engine", "error", "event", "output", "stderr", "stdout"})
			}
			e.equal("columns with a value in them", e.found(texts), want)
		})
	}
}
