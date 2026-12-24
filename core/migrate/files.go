package migrate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// rolesFile is run by a superuser. Every other numbered file is run by wf_owner.
const rolesFile = "000_roles.sql"

type file struct {
	name   string
	sql    string
	sha256 string
}

var (
	numbered   = regexp.MustCompile(`^[0-9]{3}_[a-z0-9_]+\.sql$`)
	beginLine  = regexp.MustCompile(`(?m)^BEGIN;[ \t]*$`)
	commitLine = regexp.MustCompile(`(?m)^COMMIT;[ \t]*$`)
	variable   = regexp.MustCompile(`:'([a-z_]+)'|:"([a-z_]+)"`)
)

// readFiles returns the roles file and the numbered migrations in db/, in order.
// Files without a number, such as queries.sql, are not migrations.
func readFiles(fsys fs.FS) (roles file, migrations []file, err error) {
	entries, err := fs.ReadDir(fsys, "db") // sorted by name
	if err != nil {
		return file{}, nil, err
	}
	numbers := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		if !numbered.MatchString(name) {
			continue
		}
		if other, taken := numbers[name[:3]]; taken {
			return file{}, nil, fmt.Errorf("%s and %s have the same number", other, name)
		}
		numbers[name[:3]] = name
		b, err := fs.ReadFile(fsys, path.Join("db", name))
		if err != nil {
			return file{}, nil, err
		}
		sum := sha256.Sum256(b)
		f := file{name: name, sql: string(b), sha256: hex.EncodeToString(sum[:])}
		if name == rolesFile {
			roles = f
		} else {
			migrations = append(migrations, f)
		}
	}
	if roles.name == "" {
		return file{}, nil, fmt.Errorf("db/%s is missing", rolesFile)
	}
	return roles, migrations, nil
}

// body returns the file without its own BEGIN and COMMIT, so that the migration
// and the record that it ran can share one transaction.
func (f file) body() (string, error) {
	begins := len(beginLine.FindAllString(f.sql, -1))
	commits := len(commitLine.FindAllString(f.sql, -1))
	if begins == 0 && commits == 0 {
		return f.sql, nil
	}
	if begins != 1 || commits != 1 || !strings.HasSuffix(strings.TrimSpace(f.sql), "COMMIT;") {
		return "", fmt.Errorf("%s: want one BEGIN; and one COMMIT; at the end, or neither", f.name)
	}
	return commitLine.ReplaceAllString(beginLine.ReplaceAllString(f.sql, ""), ""), nil
}

// statements splits a simple SQL file at its semicolons and drops the comments.
// It understands quotes but not dollar quoting, which the roles file does not use.
func statements(sql string) []string {
	var out []string
	var b strings.Builder
	var quote byte
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case strings.HasPrefix(sql[i:], "--"):
			end := strings.IndexByte(sql[i:], '\n')
			if end < 0 {
				end = len(sql) - i
			}
			i += end - 1
			continue
		case c == ';':
			out = append(out, strings.TrimSpace(b.String()))
			b.Reset()
			continue
		}
		b.WriteByte(c)
	}
	if rest := strings.TrimSpace(b.String()); rest != "" {
		out = append(out, rest)
	}
	return out
}

// interpolate fills in psql variables: :'name' as a literal, :"name" as an
// identifier. It relies on standard_conforming_strings, which is on by default
// and which the caller sets.
func interpolate(stmt string, vars map[string]string) (string, error) {
	var missing error
	out := variable.ReplaceAllStringFunc(stmt, func(m string) string {
		name := m[2 : len(m)-1]
		v, ok := vars[name]
		if !ok {
			missing = fmt.Errorf("no value for the variable %s", name)
			return m
		}
		if m[1] == '"' {
			return pgx.Identifier{v}.Sanitize()
		}
		return "'" + strings.ReplaceAll(v, "'", "''") + "'"
	})
	return out, missing
}
