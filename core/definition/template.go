package definition

import (
	"errors"
	"strings"
)

// Part is a piece of a text: plain, or the source of one expression.
type Part struct {
	Text string
	Expr bool
}

// Template splits a text at its ${...} expressions. $${ stands for a plain ${.
func Template(s string) ([]Part, error) {
	var parts []Part
	var plain strings.Builder
	for i := 0; i < len(s); {
		switch {
		case strings.HasPrefix(s[i:], "$${"):
			plain.WriteString("${")
			i += 3
		case strings.HasPrefix(s[i:], "${"):
			n := closing(s[i+2:])
			if n < 0 {
				return nil, errors.New(`"${" is never closed; write "$${" for a plain "${"`)
			}
			if plain.Len() > 0 {
				parts = append(parts, Part{Text: plain.String()})
				plain.Reset()
			}
			parts = append(parts, Part{Text: s[i+2 : i+2+n], Expr: true})
			i += n + 3
		default:
			plain.WriteByte(s[i])
			i++
		}
	}
	if plain.Len() > 0 {
		parts = append(parts, Part{Text: plain.String()})
	}
	return parts, nil
}

// closing finds the brace that ends an expression, or returns -1. It steps over
// braces in Expr's strings, comments and maps.
func closing(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '{':
			depth++
		case c == '}':
			if depth == 0 {
				return i
			}
			depth--
		case c == '\'' || c == '"' || c == '`':
			for i++; i < len(s) && s[i] != c; i++ {
				if s[i] == '\\' && c != '`' {
					i++
				}
			}
		case strings.HasPrefix(s[i:], "//"):
			n := strings.IndexByte(s[i:], '\n')
			if n < 0 {
				return -1
			}
			i += n
		case strings.HasPrefix(s[i:], "/*"):
			n := strings.Index(s[i+2:], "*/")
			if n < 0 {
				return -1
			}
			i += n + 3
		}
	}
	return -1
}

// hasExpr says whether a value holds an expression at any depth.
func hasExpr(v any) bool {
	switch v := v.(type) {
	case string:
		parts, err := Template(v)
		if err != nil {
			return true // reported where the text is checked
		}
		for _, p := range parts {
			if p.Expr {
				return true
			}
		}
	case []any:
		for _, x := range v {
			if hasExpr(x) {
				return true
			}
		}
	case map[string]any:
		for _, x := range v {
			if hasExpr(x) {
				return true
			}
		}
	}
	return false
}

// plainValue is a value without expressions, with each $${ turned into ${.
func plainValue(v any) any {
	switch v := v.(type) {
	case string:
		parts, _ := Template(v)
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = plainValue(x)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			out[k] = plainValue(x)
		}
		return out
	}
	return v
}
