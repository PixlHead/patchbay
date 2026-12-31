package definition

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/internal/schemas"
)

// Load reads a definition and checks it against the schema and then, if that
// passes, against the second-stage rules. When the definition is wrong the error
// is of type Problems.
func Load(b []byte, nodes *catalog.Catalog) (*Workflow, error) {
	var doc any
	if err := schemas.Decode(b, &doc); err != nil {
		return nil, Problems{decodeProblem(b, nil, err)}
	}
	if problems := checkSchema(doc); len(problems) > 0 {
		return nil, problems
	}
	problems := checkStorable(doc)
	w := new(Workflow)
	if err := schemas.Decode(b, w); err != nil {
		if len(problems) == 0 { // otherwise it may be the same number again
			problems = Problems{decodeProblem(b, doc, err)}
		}
		return nil, problems
	}
	w.setDefaults()
	for _, p := range checkRules(w, nodes) {
		if p.Rule != RuleStorable || !slices.Contains(problems, p) { // the input of a schedule is looked at twice
			problems = append(problems, p)
		}
	}
	if len(problems) > 0 {
		return nil, problems
	}
	return w, nil
}

// decodeProblem explains an error from reading JSON. doc is nil when the text is
// not JSON at all. A document that passed the schema can still hold a number that
// is too large, or a whole number written as 5.0.
func decodeProblem(b []byte, doc any, err error) Problem {
	if s, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
		read := b[:min(max(s.ByteOffset, 0), int64(len(b)))]
		return Problem{Path: workflowPath, Field: fieldOf(tokensOf(s.JSONPointer)), Rule: RuleJSON,
			Message: fmt.Sprintf("line %d: %v", 1+bytes.Count(read, []byte("\n")), s.Err)}
	}
	p := Problem{Path: workflowPath, Rule: RuleSchema, Message: err.Error()}
	if s, ok := errors.AsType[*json.SemanticError](err); ok && doc != nil {
		p.Path, p.Field = locate(doc, tokensOf(s.JSONPointer))
		switch {
		case errors.Is(err, strconv.ErrRange):
			p.Message = s.JSONValue.String() + " is too large"
		case errors.Is(err, strconv.ErrSyntax):
			p.Message = s.JSONValue.String() + " must be written as a plain whole number"
		case s.Err != nil:
			p.Message = s.Err.Error()
		}
	}
	return p
}

func tokensOf(p jsontext.Pointer) []string { return slices.Collect(p.Tokens()) }
