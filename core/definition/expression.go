package definition

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/file"
	"github.com/expr-lang/expr/parser"
	"github.com/expr-lang/expr/types"
	"github.com/expr-lang/expr/vm"
)

// The names that are always there, and the ones a container adds. A foreach may
// not use one of them for its item, because it would hide it. What can be null is Any:
// compiled as a text, a comparison such as trigger.id == 'nightly' fails on a null.
var (
	alwaysInReach = types.Map{
		"input":   types.Any,
		"run":     types.Map{"id": types.String, "started_at": types.Any, "failed_step": types.Any, "error": types.Any},
		"trigger": types.Map{"id": types.Any, "type": types.String, "scheduled_for": types.Any},
	}
	reserved = []string{"input", "run", "trigger", "steps", "index", "loop"}

	stepType = types.Map{"output": types.Any, "status": types.String, "error": types.Any}
)

// typeOfVar is the type of a variable that a container adds. The checks on saving and the
// run itself both use it. Any other name is that of an item, which can be anything.
func typeOfVar(name string) types.Type {
	switch name {
	case "index":
		return types.Int
	case "loop":
		return types.Map{"iteration": types.Int}
	}
	return types.Any
}

func varsOf(names ...string) types.Map {
	vars := types.Map{}
	for _, name := range names {
		vars[name] = typeOfVar(name)
	}
	return vars
}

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

// parse reads one expression and collects the steps it names.
func parse(source string) (stepNames, error) {
	names := stepNames{named: map[*ast.IdentifierNode]bool{}}
	tree, err := parser.Parse(source)
	if err == nil {
		ast.Walk(&tree.Node, &names)
	}
	return names, err
}

// StepsRead returns the ids of the steps that the expressions in some values read, at any
// depth. An expression that is wrong adds none: evaluating it says what is wrong with it.
func StepsRead(values ...any) []string {
	var ids []string
	for _, v := range values {
		switch v := v.(type) {
		case string:
			parts, _ := Template(v)
			for _, p := range parts {
				if p.Expr {
					names, _ := parse(p.Text)
					ids = append(ids, names.ids...)
				}
			}
		case []any:
			ids = append(ids, StepsRead(v...)...)
		case map[string]any:
			ids = append(ids, StepsRead(slices.Collect(maps.Values(v))...)...)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// bareFunctions collects the functions that an expression names without calling them,
// such as now or len. Expr accepts them, and gives a function or a null for each.
type bareFunctions struct{ found map[ast.Node]bool }

func (b *bareFunctions) Visit(n *ast.Node) {
	switch node := (*n).(type) {
	case *ast.CallNode:
		// A node is visited after the ones below it, so the function comes first.
		delete(b.found, node.Callee)
	case *ast.IdentifierNode, *ast.MemberNode:
		if t := node.Type(); t != nil && t.Kind() == reflect.Func {
			b.found[node] = true
		}
	}
}

func (b *bareFunctions) first() ast.Node {
	return slices.SortedFunc(maps.Keys(b.found), func(x, y ast.Node) int {
		return x.Location().From - y.Location().From
	})[0]
}

// nowIs replaces Expr's own now, which reads the clock and the time zone of the machine.
func nowIs(now time.Time) expr.Option {
	return expr.Function("now", func(args ...any) (any, error) {
		if len(args) == 0 {
			return now, nil
		}
		zone, _ := args[0].(*time.Location)
		if zone == nil {
			return nil, errors.New(`now takes a time zone, as in now(timezone("Europe/Berlin"))`)
		}
		return now.In(zone), nil
	}, new(func() time.Time), new(func(*time.Location) time.Time))
}

// compile gets one expression ready to run, with the names it may use. It returns what is
// wrong instead, if anything is. The checks on saving and the run itself both use it, so
// one cannot accept what the other refuses. want is the kind of value the expression must
// give, or reflect.Invalid for any. inside may be nil. now is what now() gives. The program
// counts its work on m.
func compile(source string, want reflect.Kind, r *reach, inside map[string]string, now time.Time, m *meter) (*vm.Program, []string) {
	names, err := parse(source)
	if err != nil {
		return nil, []string{exprMessage(err)}
	}
	for _, named := range names.named {
		if !named {
			return nil, []string{`name one step, as in steps.<id>`}
		}
	}
	var unreachable []string
	for _, id := range names.ids {
		if ready, exists := r.step(id); ready {
			continue
		} else if exists {
			unreachable = append(unreachable, fmt.Sprintf("step %q is not sure to have finished at this point; add it to needs", id))
		} else if in, nested := inside[id]; nested {
			unreachable = append(unreachable, fmt.Sprintf("step %q is inside %s and cannot be read from here; read steps.%s.output", id, in, in[strings.LastIndexByte(in, '/')+1:]))
		} else {
			unreachable = append(unreachable, fmt.Sprintf("there is no step %q", id))
		}
	}
	if unreachable != nil {
		return nil, unreachable
	}
	bare := &bareFunctions{map[ast.Node]bool{}}
	options := []expr.Option{expr.Env(r.env()), expr.DisableBuiltin("$env"), nowIs(now), expr.Patch(bare)}
	switch want {
	case reflect.Bool:
		options = append(options, expr.AsBool())
	case reflect.Slice:
		options = append(options, expr.AsKind(reflect.Slice))
	}
	program, err := m.compileMetered(source, options...)
	if len(bare.found) > 0 {
		return nil, []string{fmt.Sprintf("%s is a function and not a value; add brackets to call it", bare.first())}
	}
	if err != nil {
		message := exprMessage(err)
		if got, wrong := strings.CutPrefix(message, "expected slice, but got "); wrong {
			message = "must give a list, not " + got
		} else if got, wrong := strings.CutPrefix(message, "expected bool, but got "); wrong {
			message = "must give true or false, not " + got
		}
		return nil, []string{message}
	}
	return program, nil
}

// checkExpr checks one expression of a definition.
func (c *checker) checkExpr(path, field, source string, want reflect.Kind, r *reach) {
	_, problems := compile(source, want, r, c.inside, time.Time{}, new(meter))
	for _, p := range problems {
		c.add(path, field, RuleExpression, "%s, in ${%s}", p, source)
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
