package definition

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/file"
	"github.com/expr-lang/expr/parser"
	"github.com/expr-lang/expr/types"
)

// The names that are always there, and the ones a container adds. A foreach may
// not use one of them for its item, because it would hide it.
var (
	alwaysInReach = types.Map{
		"input":   types.Any,
		"run":     types.Map{"id": types.String, "started_at": types.Any, "failed_step": types.String, "error": types.Any},
		"trigger": types.Map{"id": types.String, "type": types.String, "scheduled_for": types.Any},
	}
	reserved = []string{"input", "run", "trigger", "steps", "index", "loop"}

	stepType = types.Map{"output": types.Any, "status": types.String, "error": types.Any}
)

// reach is what an expression at one place may read.
type reach struct {
	outer *reach // the steps around the container this place is in
	// siblings are the steps of this scope: true for those that are sure to have
	// finished before the expression is evaluated.
	siblings map[string]bool
	vars     types.Map // from enclosing containers: an item, index, loop
}

// step says whether steps.<id> can be read, and whether a step in reach of the
// name exists at all. A sibling hides a step of the same name further out.
func (r *reach) step(id string) (ready, exists bool) {
	for ; r != nil; r = r.outer {
		if ready, exists := r.siblings[id]; exists {
			return ready, true
		}
	}
	return false, false
}

func (r *reach) ready() []string {
	names := map[string]bool{}
	for at := r; at != nil; at = at.outer {
		for id := range at.siblings {
			if ready, _ := r.step(id); ready {
				names[id] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(names))
}

func (r *reach) with(vars types.Map) *reach {
	out := *r
	out.vars = maps.Clone(out.vars)
	if out.vars == nil {
		out.vars = types.Map{}
	}
	maps.Copy(out.vars, vars)
	return &out
}

func (r *reach) env() types.Map {
	env := maps.Clone(alwaysInReach)
	maps.Copy(env, r.vars)
	steps := types.Map{}
	for _, id := range r.ready() {
		steps[id] = stepType
	}
	env["steps"] = steps
	return env
}

// stepNames collects the steps an expression reads, as steps.<id>.
type stepNames struct {
	ids   []string
	named map[*ast.IdentifierNode]bool // each "steps" that is followed by a name
	bare  bool                         // "steps" or "$env" used in any other way
}

func (s *stepNames) Visit(n *ast.Node) {
	// A node is visited after the ones below it, so the identifier comes first.
	switch n := (*n).(type) {
	case *ast.IdentifierNode:
		if n.Value == "steps" || n.Value == "$env" {
			s.named[n] = false
		}
	case *ast.MemberNode:
		id, ok := n.Node.(*ast.IdentifierNode)
		name, isName := n.Property.(*ast.StringNode)
		if ok && isName && id.Value == "steps" {
			s.named[id] = true
			s.ids = append(s.ids, name.Value)
		}
	}
}

// checkExpr compiles one expression with the names it may use. want is the kind
// of value it must give, or reflect.Invalid for any.
func (c *checker) checkExpr(path, field, source string, want reflect.Kind, r *reach) {
	fail := func(format string, args ...any) {
		c.add(path, field, RuleExpression, "%s, in ${%s}", fmt.Sprintf(format, args...), source)
	}
	tree, err := parser.Parse(source)
	if err != nil {
		fail("%s", exprMessage(err))
		return
	}
	names := stepNames{named: map[*ast.IdentifierNode]bool{}}
	ast.Walk(&tree.Node, &names)
	for _, named := range names.named {
		if !named {
			fail(`name one step, as in steps.<id>`)
			return
		}
	}
	unreachable := false
	for _, id := range names.ids {
		if ready, exists := r.step(id); ready {
			continue
		} else if exists {
			fail("step %q is not sure to have finished at this point; add it to needs", id)
		} else if in, nested := c.inside[id]; nested {
			fail("step %q is inside %s and cannot be read from here; read steps.%s.output", id, in, in[strings.LastIndexByte(in, '/')+1:])
		} else {
			fail("there is no step %q", id)
		}
		unreachable = true
	}
	if unreachable {
		return
	}
	options := []expr.Option{expr.Env(r.env()), expr.DisableBuiltin("$env")}
	switch want {
	case reflect.Bool:
		options = append(options, expr.AsBool())
	case reflect.Slice:
		options = append(options, expr.AsKind(reflect.Slice))
	}
	if _, err := expr.Compile(source, options...); err != nil {
		message := exprMessage(err)
		if got, wrong := strings.CutPrefix(message, "expected slice, but got "); wrong {
			message = "must give a list, not " + got
		} else if got, wrong := strings.CutPrefix(message, "expected bool, but got "); wrong {
			message = "must give true or false, not " + got
		}
		fail("%s", message)
	}
}

// exprMessage is Expr's message without its drawing of the source.
func exprMessage(err error) string {
	if e, ok := errors.AsType[*file.Error](err); ok {
		return e.Message
	}
	return err.Error()
}

// checkWhole checks a field that must be one expression and nothing else.
func (c *checker) checkWhole(path, field, text string, want reflect.Kind, r *reach) {
	parts, err := Template(text)
	switch {
	case err != nil:
		c.add(path, field, RuleExpression, "%v", err)
	case len(parts) != 1 || !parts[0].Expr:
		c.add(path, field, RuleExpression, "must be one ${...} expression and nothing else")
	default:
		c.checkExpr(path, field, parts[0].Text, want, r)
	}
}

// checkValue checks the expressions in a value of any shape.
func (c *checker) checkValue(path, field string, v any, r *reach) {
	switch v := v.(type) {
	case string:
		parts, err := Template(v)
		if err != nil {
			c.add(path, field, RuleExpression, "%v", err)
			return
		}
		for _, p := range parts {
			if p.Expr {
				c.checkExpr(path, field, p.Text, reflect.Invalid, r)
			}
		}
	case []any:
		for i, x := range v {
			c.checkValue(path, fmt.Sprintf("%s[%d]", field, i), x, r)
		}
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(v)) {
			c.checkValue(path, field+"."+k, v[k], r)
		}
	}
}
