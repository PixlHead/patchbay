// Package credentials stores the secrets that nodes use, encrypted, reads them for one
// attempt at a step, and keeps them out of what the step leaves behind. The design is in
// docs/design/node-interface.md.
package credentials

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Database is a connection or a pool, signed in as wf_engine.
type Database interface {
	db.DBTX
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

// Store is where the credentials are. Each change writes its event in the same
// transaction. No error and no event has a value in it.
type Store struct {
	Conn     Database
	Nodes    *catalog.Catalog // has the credential types. Not needed by Reencrypt and Delete
	Keys     *Keys            // not needed by Delete
	Operator string           // a database role, which the events name. Not needed by Read
}

// Credential describes a stored credential, without its value.
type Credential struct {
	Name  string `json:"name"`
	Type  string `json:"type"`   // for example ssh.key
	KeyID string `json:"key_id"` // the key that encrypts it

	// Short lists the fields that Add or Rotate stored and that the filter will miss,
	// because the value has fewer than 8 characters.
	Short []string `json:"-"`
}

var nameForm = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`) // as the table has it

func missing(name string) error { return fmt.Errorf("there is no credential %q", name) }

// Add stores a new credential. value is a JSON object with a string for each field.
func (s *Store) Add(ctx context.Context, name, kind string, value []byte) (Credential, error) {
	if !nameForm.MatchString(name) {
		return Credential{}, fmt.Errorf("%q is not a name for a credential: use up to 63 lower-case letters, digits and underscores, with a letter first", name)
	}
	plain, short, err := s.encode(kind, value)
	if err != nil {
		return Credential{}, err
	}
	ciphertext, keyID := s.Keys.seal(name, kind, plain)
	c := Credential{Name: name, Type: kind, KeyID: keyID, Short: short}
	return c, s.change(ctx, func(q *db.Queries) error {
		_, err := q.InsertCredential(ctx, db.InsertCredentialParams{Name: name, Type: kind, Ciphertext: ciphertext, KeyID: keyID})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("there is a credential %q already: rotate replaces its value", name)
		}
		if err != nil {
			return err
		}
		return s.log(ctx, q, "credential.added", c)
	})
}

// Rotate replaces the value of a credential. It does not read the old value, so it also
// works when the key for that one is lost.
func (s *Store) Rotate(ctx context.Context, name string, value []byte) (Credential, error) {
	var c Credential
	err := s.change(ctx, func(q *db.Queries) error {
		row, err := q.GetCredential(ctx, name)
		if errors.Is(err, pgx.ErrNoRows) {
			return missing(name)
		}
		if err != nil {
			return err
		}
		plain, short, err := s.encode(row.Type, value)
		if err != nil {
			return err
		}
		ciphertext, keyID := s.Keys.seal(row.Name, row.Type, plain)
		c = Credential{Name: row.Name, Type: row.Type, KeyID: keyID, Short: short}
		_, err = q.UpdateCredential(ctx, db.UpdateCredentialParams{ID: row.ID, Ciphertext: ciphertext, KeyID: keyID, Column4: true})
		if errors.Is(err, pgx.ErrNoRows) { // deleted since it was read
			return missing(name)
		}
		if err != nil {
			return err
		}
		return s.log(ctx, q, "credential.rotated", c)
	})
	return c, err
}

// Reencrypt encrypts every credential again with the first key, and leaves the values as
// they are. If one of them cannot be decrypted, none is changed.
func (s *Store) Reencrypt(ctx context.Context) ([]Credential, error) {
	var all []Credential
	err := s.change(ctx, func(q *db.Queries) error {
		rows, err := q.ListCredentials(ctx) // locks them
		if err != nil {
			return err
		}
		var faults []error
		for _, row := range rows {
			plain, err := s.Keys.open(row.Name, row.Type, row.KeyID, row.Ciphertext)
			if err != nil {
				faults = append(faults, fmt.Errorf("credential %q: %w", row.Name, err))
				continue
			}
			ciphertext, keyID := s.Keys.seal(row.Name, row.Type, plain)
			if _, err := q.UpdateCredential(ctx, db.UpdateCredentialParams{ID: row.ID, Ciphertext: ciphertext, KeyID: keyID}); err != nil {
				return err
			}
			c := Credential{Name: row.Name, Type: row.Type, KeyID: keyID}
			if err := s.log(ctx, q, "credential.reencrypted", c); err != nil {
				return err
			}
			all = append(all, c)
		}
		return errors.Join(faults...)
	})
	if err != nil {
		return nil, err
	}
	return all, nil
}

// Delete removes a credential.
func (s *Store) Delete(ctx context.Context, name string) (Credential, error) {
	var c Credential
	err := s.change(ctx, func(q *db.Queries) error {
		row, err := q.DeleteCredential(ctx, name)
		if errors.Is(err, pgx.ErrNoRows) {
			return missing(name)
		}
		if err != nil {
			return err
		}
		c = Credential{Name: name, Type: row.Type, KeyID: row.KeyID}
		return s.log(ctx, q, "credential.deleted", c)
	})
	return c, err
}

// Read returns the credentials for one attempt at a step, as sdk.Request takes them, and
// the filter for what the node returns and logs. names says which credential each slot is
// bound to. Read them again for each attempt, so that a new value is used from then on.
//
// A credential that is missing, has the wrong type or cannot be decrypted gives an
// *sdk.Error with the code bad_credential, which is what the step failed with. Any other
// error is a fault of the database and says nothing about the step.
func (s *Store) Read(ctx context.Context, node catalog.Node, names map[string]string) (map[string][]byte, *Filter, error) {
	slots := map[string][]byte{}
	var values []string
	for _, slot := range slices.Sorted(maps.Keys(node.Credentials)) {
		name, isBound := names[slot]
		if !isBound {
			return nil, nil, sdk.Fail("bad_credential", "there is no credential for the slot %q", slot)
		}
		bad := func(format string, args ...any) error {
			return sdk.Fail("bad_credential", "the credential %q for the slot %q: %s", name, slot, fmt.Sprintf(format, args...))
		}
		row, err := s.get(ctx, name)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, bad("it does not exist")
		}
		if err != nil {
			return nil, nil, err
		}
		want := node.CredentialType(slot)
		if row.Type != want {
			return nil, nil, bad("it has the type %s, and the slot takes %s", row.Type, want)
		}
		plain, fields, err := s.decode(row)
		if err != nil {
			return nil, nil, bad("%v", err)
		}
		slots[slot] = plain
		values = slices.AppendSeq(values, maps.Values(fields))
	}
	return slots, newFilter(values), nil
}

// WebhookSecret returns the secret of a webhook, and the filter for what the caller sent. Its
// errors are like those of Read. Read it again for each call.
func (s *Store) WebhookSecret(ctx context.Context, name string) (secret sdk.Secret, filter *Filter, err error) {
	bad := func(err error) error { return sdk.Fail("bad_credential", "%w", err) }
	row, err := s.get(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return secret, nil, bad(missing(name))
	}
	if err != nil {
		return secret, nil, err
	}
	if row.Type != catalog.WebhookSecret {
		return secret, nil, bad(fmt.Errorf("the credential %q has the type %s, and a webhook takes %s", name, row.Type, catalog.WebhookSecret))
	}
	_, fields, err := s.decode(row)
	if err != nil {
		return secret, nil, bad(fmt.Errorf("the credential %q: %w", name, err))
	}
	if err := secret.UnmarshalText([]byte(fields["secret"])); err != nil {
		return secret, nil, err
	}
	return secret, newFilter([]string{fields["secret"]}), nil
}

func (s *Store) get(ctx context.Context, name string) (db.GetCredentialRow, error) {
	row, err := db.New(s.Conn).GetCredential(ctx, name)
	if err != nil {
		err = fmt.Errorf("read the credential %q: %w", name, err)
	}
	return row, err
}

// decode decrypts a stored value and checks it again, because its type may have changed since.
func (s *Store) decode(row db.GetCredentialRow) (plain []byte, fields map[string]string, err error) {
	if plain, err = s.Keys.open(row.Name, row.Type, row.KeyID, row.Ciphertext); err != nil {
		return nil, nil, err
	}
	t, _ := s.Nodes.CredentialType(row.Type)
	if fields, err = check(t, plain); err != nil {
		return nil, nil, fmt.Errorf("the stored value does not fit the type any more: %w", err)
	}
	return plain, fields, nil
}

// encode checks a value and returns what to encrypt, and the fields that are too short.
func (s *Store) encode(kind string, value []byte) (plain []byte, short []string, err error) {
	t, ok := s.Nodes.CredentialType(kind)
	if !ok {
		return nil, nil, fmt.Errorf("this build has no credential type %q", kind)
	}
	fields, err := check(t, value)
	if err != nil {
		return nil, nil, fmt.Errorf("the value was not accepted: %w", err)
	}
	for _, field := range slices.Sorted(maps.Keys(fields)) {
		if tooShort(fields[field]) {
			short = append(short, field)
		}
	}
	plain, err = json.Marshal(fields)
	return plain, short, err
}

func (s *Store) change(ctx context.Context, f func(*db.Queries) error) error {
	return pgx.BeginTxFunc(ctx, s.Conn, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		return f(db.New(tx))
	})
}

func (s *Store) log(ctx context.Context, q *db.Queries, kind string, c Credential) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if err := q.AppendEvent(ctx, db.AppendEventParams{
		Type: kind, ActorType: "operator", ActorID: pgtype.Text{String: s.Operator, Valid: true}, Data: data,
	}); err != nil {
		return fmt.Errorf("event %s: %w", kind, err)
	}
	return nil
}
