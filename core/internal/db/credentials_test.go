package db_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/jackc/pgx/v5/pgtype"
)

// What the statements of docs/design/m2-node-interface.patch guarantee. The ciphertexts
// here are plain words: encrypting is the engine's work, and the database never knows.

const notNull = "23502"

func sealed(name, value, key string) db.InsertCredentialParams {
	return db.InsertCredentialParams{Name: name, Type: "ssh.key", Ciphertext: []byte(value), KeyID: key}
}

func replaced(id pgtype.UUID, value, key string, newValue bool) db.UpdateCredentialParams {
	return db.UpdateCredentialParams{ID: id, Ciphertext: []byte(value), KeyID: key, Column4: newValue}
}

func TestInsertAndDeleteCredential(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		stored := func(name string) string {
			c := maybe(e.q.GetCredential(e.ctx, name))
			if c == nil {
				return ""
			}
			return string(c.Ciphertext)
		}
		e.check("a name that was never stored gives no row", maybe(e.q.GetCredential(e.ctx, "ops_ssh")) == nil)
		first := must(e.q.InsertCredential(e.ctx, sealed("ops_ssh", "one", "k1")))
		e.check("a taken name gives no row and keeps the first value",
			maybe(e.q.InsertCredential(e.ctx, sealed("ops_ssh", "two", "k1"))) == nil && stored("ops_ssh") == "one")
		_, err := e.q.InsertCredential(e.ctx, sealed("Ops SSH", "x", "k1"))
		e.check("a malformed name is refused", code(err) == checkViolation, err)

		c1, _ := e.engine()
		tx, q := e.begin(c1)
		must(q.InsertCredential(e.ctx, sealed("web_hook", "theirs", "k1")))
		second := start(func() (pgtype.UUID, error) { return e.q.InsertCredential(e.ctx, sealed("web_hook", "mine", "k1")) })
		waited := waiting(second)
		done(tx.Commit(e.ctx))
		e.check("of two at the same moment, one is stored", waited && maybe(finish(second)) == nil && stored("web_hook") == "theirs", waited)

		gone := maybe(e.q.DeleteCredential(e.ctx, "ops_ssh"))
		e.check("deleting says what was deleted", gone != nil && *gone == db.DeleteCredentialRow{ID: first, Type: "ssh.key", KeyID: "k1"}, gone)
		e.check("deleting it again gives no row", maybe(e.q.DeleteCredential(e.ctx, "ops_ssh")) == nil)
		e.check("the others stay", stored("web_hook") == "theirs")
	})
}

func TestUpdateCredential(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		rotatedAt := func() pgtype.Timestamptz {
			return val[pgtype.Timestamptz](e, e.conn, `SELECT rotated_at FROM credentials WHERE name = 'ops_ssh'`)
		}
		id := must(e.q.InsertCredential(e.ctx, sealed("ops_ssh", "one", "k1")))
		must(e.q.UpdateCredential(e.ctx, replaced(id, "one again", "k2", false)))
		moved := must(e.q.GetCredential(e.ctx, "ops_ssh"))
		e.check("another key replaces the ciphertext and the key id, and leaves rotated_at", string(moved.Ciphertext) == "one again" && moved.KeyID == "k2" && !rotatedAt().Valid, moved)
		must(e.q.UpdateCredential(e.ctx, replaced(id, "two", "k2", true)))
		at := rotatedAt()
		e.check("a new value sets rotated_at", at.Valid, at)
		must(e.q.UpdateCredential(e.ctx, replaced(id, "two again", "k3", false)))
		e.check("another key keeps the rotated_at that was there", rotatedAt() == at, rotatedAt(), at)

		must(e.q.DeleteCredential(e.ctx, "ops_ssh"))
		must(e.q.InsertCredential(e.ctx, sealed("ops_ssh", "new", "k3")))
		late := maybe(e.q.UpdateCredential(e.ctx, replaced(id, "old", "k3", true)))
		now := must(e.q.GetCredential(e.ctx, "ops_ssh"))
		e.check("one that was deleted and added again is left alone", late == nil && string(now.Ciphertext) == "new", late, now)
	})
}

// Moving every credential to another key must never bring back a value that someone
// replaced at the same moment, whichever of the two comes first.
func TestListCredentialsLocks(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		var ids []pgtype.UUID
		for _, name := range []string{"b", "c", "a"} {
			ids = append(ids, must(e.q.InsertCredential(e.ctx, sealed(name, "old "+name, "k1"))))
		}
		value := func() string { return string(must(e.q.GetCredential(e.ctx, "b")).Ciphertext) }
		// move encrypts everything again with k2, on a transaction that stays open.
		move := func(q *db.Queries) ([]string, error) {
			list, err := q.ListCredentials(e.ctx)
			var names []string
			for _, c := range list {
				names = append(names, c.Name)
				if _, err := q.UpdateCredential(e.ctx, replaced(c.ID, string(c.Ciphertext)+" moved", "k2", false)); err != nil {
					return nil, err
				}
			}
			return names, err
		}
		c1, _ := e.engine()
		c2, q2 := e.engine()

		tx, q := e.begin(c1)
		names := must(move(q))
		e.check("every credential, by name", slices.Equal(names, []string{"a", "b", "c"}), names)
		e.check("a worker can still read while they are locked", value() == "old b")
		rotate := start(func() (db.UpdateCredentialRow, error) {
			return q2.UpdateCredential(e.ctx, replaced(ids[0], "new b", "k2", true))
		})
		waited := waiting(rotate)
		done(tx.Commit(e.ctx))
		_, err := finish(rotate)
		e.check("a value replaced during the move waits, and stays", waited && err == nil && value() == "new b", waited, err, value())

		tx, q = e.begin(c2)
		must(q.UpdateCredential(e.ctx, replaced(ids[0], "newer b", "k2", true)))
		tx1, q1 := e.begin(c1)
		moving := start(func() ([]string, error) { return move(q1) })
		waited = waiting(moving)
		done(tx.Commit(e.ctx))
		_, err = finish(moving)
		done(tx1.Commit(e.ctx))
		e.check("a move that comes second waits, and moves the new value", waited && err == nil && value() == "newer b moved", waited, err, value())
	})
}

func TestInsertStepLogs(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		step := e.step(e.q, e.run().top, "df")
		store := func(streams, lines []string) error {
			return e.q.InsertStepLogs(e.ctx, db.InsertStepLogsParams{Column1: step, Column2: 1, Column3: streams, Column4: lines})
		}
		stored := func() int64 { return val[int64](e, e.conn, `SELECT count(*) FROM step_logs`) }

		var streams, lines []string
		for i := range 5000 {
			streams, lines = append(streams, []string{"stdout", "stderr", "engine"}[i%3]), append(lines, fmt.Sprintf("line %d", i))
		}
		done(store(streams, lines))
		gotStreams := val[[]string](e, e.conn, `SELECT array_agg(stream ORDER BY id) FROM step_logs`)
		gotLines := val[[]string](e, e.conn, `SELECT array_agg(line ORDER BY id) FROM step_logs`)
		e.check("5000 lines keep their order and their streams", slices.Equal(gotStreams, streams) && slices.Equal(gotLines, lines), len(gotLines))
		done(store([]string{"stdout"}, []string{""}))
		e.check("an empty line is stored", stored() == 5001)
		done(store(nil, nil))
		done(store([]string{}, []string{}))
		e.check("an empty batch stores nothing", stored() == 5001)

		uneven := store([]string{"stdout", "stdout"}, []string{"one"})
		e.check("arrays of different lengths are refused whole", code(uneven) == notNull && stored() == 5001, uneven)
		unknown := store([]string{"stdout", "debug"}, []string{"one", "two"})
		e.check("so is a batch with an unknown stream", code(unknown) == checkViolation && stored() == 5001, unknown)
	})
}
