package credentials

import (
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	"errors"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/PixlHead/patchbay/sdk"
)

const (
	hidden   = "[secret]"
	shortest = 8 // in characters. Replacing anything shorter would damage ordinary text
)

// Filter takes the credentials of one call out of everything the node returned or
// logged. All of that must pass through it before it is stored, and before it is cut or
// changed in any other way, or the filter may not recognise a value.
//
// It replaces each value, and each line of a value that has several. It misses a value
// that was changed on the way, by base64 for example, a part of a value, and a value or
// a line with fewer than 8 characters.
type Filter struct {
	// A function, because package fmt would print the values that a struct holds.
	replace func(string) string
}

// newFilter makes a filter for the values of any number of credentials.
func newFilter(values []string) *Filter {
	var secrets []string
	add := func(s string) {
		if utf8.RuneCountInString(s) >= shortest {
			secrets = append(secrets, s)
		}
	}
	for _, v := range values {
		add(v)
		for line := range strings.Lines(v) {
			add(strings.TrimSpace(line))
		}
	}
	// Where two begin at the same place the longer one goes, or its end would stay.
	slices.SortFunc(secrets, func(a, b string) int {
		return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a, b))
	})
	var pairs []string
	for _, s := range slices.Compact(secrets) {
		pairs = append(pairs, s, hidden)
	}
	return &Filter{strings.NewReplacer(pairs...).Replace}
}

// Text filters a text, such as a log line. Give it whole lines: a value that is split
// over two calls is not found.
func (f *Filter) Text(s string) string { return f.replace(s) }

// Error filters the error of a step. The result has no cause, which could hold a value.
func (f *Filter) Error(e *sdk.Error) *sdk.Error {
	code := e.Code
	if f.replace(code) != code {
		code = "node_error"
	}
	return &sdk.Error{Code: code, Message: f.replace(e.Message), Retryable: e.Retryable}
}

// Output filters the JSON a node returned: every text in it, names included, and every
// number. A number that holds a value becomes a text.
func (f *Filter) Output(b []byte) ([]byte, error) {
	var out bytes.Buffer
	// Two names can become the same one. Postgres keeps the last of them.
	d := jsontext.NewDecoder(bytes.NewReader(b), jsontext.AllowDuplicateNames(true))
	e := jsontext.NewEncoder(&out, jsontext.AllowDuplicateNames(true))
	for {
		t, err := d.ReadToken()
		if err == io.EOF {
			return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
		}
		if err == nil {
			if k := t.Kind(); k == '"' || k == '0' {
				if s := t.String(); f.replace(s) != s {
					t = jsontext.String(f.replace(s))
				}
			}
			err = e.WriteToken(t)
		}
		if err != nil {
			return nil, errors.New("the output is not valid JSON") // the error may quote it
		}
	}
}

// tooShort says whether the filter would miss a value once the space around it is gone.
func tooShort(value string) bool {
	return value != "" && utf8.RuneCountInString(strings.TrimSpace(value)) < shortest
}
