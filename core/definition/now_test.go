package definition

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/core/testnodes"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5/pgtype"
)

const inZone = "PATCHBAY_TEST_IN_ZONE"

// now() is the time of the database transaction, in UTC, also when the machine is in
// another time zone. Go reads the zone once, so each one gets a process of its own.
func TestNowIsTheTimeOfTheDatabase(t *testing.T) {
	if os.Getenv(inZone) != "" {
		nowInThisZone(t)
		return
	}
	for _, zone := range []string{"Asia/Kathmandu", "America/St_Johns", "UTC"} {
		t.Run(zone, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNowIsTheTimeOfTheDatabase$", "-test.v")
			cmd.Env = append(os.Environ(), "TZ="+zone, inZone+"="+zone)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "--- PASS: TestNowIsTheTimeOfTheDatabase") {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
}

func nowInThisZone(t *testing.T) {
	want, err := time.LoadLocation(os.Getenv(inZone))
	if err != nil {
		t.Fatal(err)
	}
	_, offset := moment.In(time.Local).Zone()
	if _, expected := moment.In(want).Zone(); offset != expected {
		t.Fatalf("this process is %d seconds from UTC, and %s is %d", offset, want, expected)
	}

	ctx := t.Context()
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	conn := testdb.Engine(t, testdb.New(t))
	tx, err := conn.Begin(ctx)
	ok(err)
	defer tx.Rollback(ctx)
	q := db.New(tx)

	// A run with one pending step, as engine run will make it.
	const wf = "clock"
	ok(q.UpsertWorkflow(ctx, wf))
	version, err := q.InsertWorkflowVersion(ctx, db.InsertWorkflowVersionParams{WorkflowID: wf, Column2: []byte(`{}`), Sha256: "x", Column4: []byte(`{}`)})
	ok(err)
	policy, err := q.InsertPolicyVersion(ctx, db.InsertPolicyVersionParams{Version: 1, Document: []byte(`{}`)})
	ok(err)
	var run, scope, step pgtype.UUID
	ok(tx.QueryRow(ctx, `SELECT gen_random_uuid(), gen_random_uuid(), gen_random_uuid()`).Scan(&run, &scope, &step))
	_, err = q.CreateRun(ctx, db.CreateRunParams{ID: run, WorkflowID: wf, VersionID: version.ID, PolicyVersionID: policy, Status: "running", Lane: "default", Priority: 50, Input: []byte(`{}`)})
	ok(err)
	ok(q.CreateScope(ctx, db.CreateScopeParams{ID: scope, RunID: run}))
	ok(q.InsertStep(ctx, db.InsertStepParams{
		ID: step, ScopeID: scope, RunID: run, StepKey: "a", Path: "a", Kind: "node", Node: pgtype.Text{String: "echo.echo", Valid: true},
		Status: "pending", MaxAttempts: 1, Lane: "default", Priority: 50,
	}))

	// By now the clock of the machine is well past the time of the transaction.
	_, err = tx.Exec(ctx, `SELECT pg_sleep(0.2)`)
	ok(err)
	row, err := q.ReadRun(ctx, run)
	ok(err)
	r := resolver(t, Facts{Now: row.DbNow.Time, RunID: run.String(), StartedAt: row.StartedAt.Time, Input: row.Input})
	nodes := testnodes.Catalog(t, sdk.Module{
		Manifest: []byte(`{"manifest_version": "v1alpha1", "module": "echo", "version": "0.1.0", "title": "Echo", "nodes": [
			{"name": "echo", "title": "Echo", "description": "Echo.", "params": {"type": "object"}, "capabilities": [], "idempotency": "safe"}]}`),
		Nodes: map[string]sdk.Node{"echo": testnodes.Idle[sdk.None]()},
	})
	with, err := r.Params(nodes, "echo.echo", map[string]any{
		"now": "${now()}", "text": "at ${now()}", "berlin": `${now(timezone("Europe/Berlin"))}`, "hour": "${now().Hour()}",
		"started": "${run.started_at}", "started_hour": "${run.started_at.Hour()}", "first": "${now() == run.started_at}",
	})
	ok(err)
	input, err := json.Marshal(map[string]any{"with": with})
	ok(err)
	_, err = q.QueueStep(ctx, db.QueueStepParams{ID: step, Input: input})
	ok(err)

	// The database compares what was stored with its own time.
	var got [8]bool
	ok(tx.QueryRow(ctx, `
		SELECT (w->>'now')::timestamptz = now(), w->>'now' LIKE '%Z', w->>'text' = 'at ' || (w->>'now'),
		       (w->>'berlin')::timestamptz = now(), (w->>'hour')::int = extract(hour FROM now() AT TIME ZONE 'UTC'),
		       (w->>'started')::timestamptz = now(), w->'started_hour' = w->'hour', (w->>'first')::boolean
		FROM (SELECT input->'with' AS w FROM steps WHERE id = $1) AS s`, step).Scan(
		&got[0], &got[1], &got[2], &got[3], &got[4], &got[5], &got[6], &got[7]))
	if got != [8]bool{true, true, true, true, true, true, true, true} {
		t.Errorf("%v for %s", got, input)
	}
}
