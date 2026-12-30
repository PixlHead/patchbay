package definition

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"regexp/syntax"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/builtin"
	exprcheck "github.com/expr-lang/expr/checker"
	"github.com/expr-lang/expr/compiler"
	"github.com/expr-lang/expr/conf"
	"github.com/expr-lang/expr/optimizer"
	"github.com/expr-lang/expr/vm"
	"github.com/expr-lang/expr/vm/runtime"
)

// Expr cannot stop an expression that takes too long. So the engine adds calls to each one
// that count its work, and that fail when it is too much. The reasons are in "A limit on
// expressions" in docs/design/m3-running.md.
//
// A unit is about the work of 5 nanoseconds. It is counted and never timed, so that a
// retry and another machine give the same answer.

// WorkLimit is what the expressions of one step may use together: half a second or so.
const WorkLimit = 50_000_000

var errTooMuchWork = errors.New("takes too much work")

type meter struct {
	used  int
	total *int // counts for several meters together, without a limit of its own. It can be nil
}

func (m *meter) spend(n int) error {
	tooMuch := n < 0 || n > WorkLimit-m.used
	if tooMuch {
		n = WorkLimit - m.used
	}
	m.used += n
	if m.total != nil {
		*m.total += n
	}
	if tooMuch {
		return errTooMuchWork
	}
	return nil
}

// spendOn charges for every element of a value, at any depth. Counting them is work too,
// so it stops as soon as they are too many.
func (m *meter) spendOn(v any, each int) error {
	return m.spend(each * deepSize(v, (WorkLimit-m.used)/each+1))
}

// What the price of a function or an operator is multiplied with.
type measure string

const (
	free    measure = ""          // it costs the same whatever it is given
	perText measure = "work text" // the length of a text; nothing for anything else
	perItem measure = "work item" // the length of a text or a list, or of an object and its names
	perPart measure = "work part" // the same, and that of everything inside
)

// The other calls that are added. No author can write a name with a space.
const (
	perRound = "work round"
	uniq     = "work uniq"
	matches  = "work matches"
)

// textUnit is how many bytes of a text count as one element.
const textUnit = 16

type price struct {
	by   measure
	each int
}

// prices has every function of Expr. Those with a loop in brackets pay for each round, by
// the size of what is in the brackets. The prices were set by measuring, with the most
// expensive use that was found.
var prices = map[string]price{
	"all": {}, "none": {}, "any": {}, "one": {}, "filter": {}, "map": {}, "find": {}, "findIndex": {}, "findLast": {}, "findLastIndex": {},
	"count": {}, "groupBy": {}, "sortBy": {}, "reduce": {},
	"sum": {perItem, 5}, "mean": {perPart, 2}, "median": {perPart, 20}, "min": {perPart, 6}, "max": {perPart, 6},

	"type": {}, "abs": {}, "log2": {}, "ceil": {}, "floor": {}, "round": {}, "first": {}, "last": {}, "take": {}, "now": {}, "timezone": {},
	"bitand": {}, "bitor": {}, "bitxor": {}, "bitnand": {}, "bitshl": {}, "bitshr": {}, "bitushr": {}, "bitnot": {},

	"get": {perText, 1}, "len": {perText, 20}, "int": {perText, 5}, "float": {perText, 20}, "date": {perText, 30}, "duration": {perText, 30},
	"trim": {perText, 5}, "trimPrefix": {perText, 1}, "trimSuffix": {perText, 1}, "hasPrefix": {perText, 1}, "hasSuffix": {perText, 1},
	"upper": {perText, 16}, "lower": {perText, 16}, "split": {perText, 16}, "splitAfter": {perText, 16}, "replace": {perText, 16}, "repeat": {perText, 1},
	"indexOf": {perText, 5}, "lastIndexOf": {perText, 5}, "toBase64": {perText, 5}, "fromBase64": {perText, 5}, "fromJSON": {perText, 50},

	"keys": {perItem, 5}, "values": {perItem, 5}, "toPairs": {perItem, 20}, "fromPairs": {perPart, 20}, "merge": {perItem, 20},
	"reverse": {perItem, 3}, "concat": {perItem, 3},
	"join": {perPart, 5}, "flatten": {perPart, 10}, "sort": {perPart, 40}, "toJSON": {perPart, 20}, "string": {perPart, 20},

	"uniq": {}, // replaced by one that counts as it goes
}

// roundsOf is what a function adds to each round of its loop.
var roundsOf = map[string]int{"sortBy": 50, "groupBy": 50}

// size is what perText, perItem and perPart multiply a price with.
func (by measure) size(v any, most int) int {
	switch v := v.(type) {
	case string:
		return len(v) / textUnit
	case json.Number: // one that Expr cannot count with. It can have 100,000 digits
		return len(v) / textUnit
	}
	switch by {
	case perPart:
		return deepSize(v, most)
	case perItem:
		switch r := reflect.ValueOf(v); r.Kind() {
		case reflect.Slice, reflect.Array:
			return r.Len()
		case reflect.Map:
			n := r.Len()
			for k := range r.Seq() {
				if s, ok := k.Interface().(string); ok {
					n += len(s) / textUnit
				}
			}
			return n
		}
	}
	return 0
}

// deepSize counts the elements of a value at any depth. An element that is in it several
// times counts each time. It gives up at a number over most, also when the value is nested
// too deeply.
func deepSize(v any, most int) int { return sizeAt(v, most, 0) }

// deepest is how far lists and objects may be inside each other. Postgres refuses to store
// 20,000 of them, which would fail the whole transaction.
const deepest = 5000

func sizeAt(v any, most, depth int) int {
	if depth > deepest {
		return most + 1
	}
	n := 1
	switch v := v.(type) {
	case nil, bool, int, float64:
	case string:
		n += len(v) / textUnit
	case json.Number:
		n += len(v) / textUnit
	case []any:
		for i := 0; i < len(v) && n <= most; i++ {
			n += sizeAt(v[i], most-n, depth+1)
		}
	case map[string]any:
		for k, x := range v {
			if n > most {
				break
			}
			n += 2 + len(k)/textUnit + sizeAt(x, most-n, depth+1)
		}
	default:
		switch r := reflect.ValueOf(v); r.Kind() {
		case reflect.Slice, reflect.Array:
			for i := 0; i < r.Len() && n <= most; i++ {
				n += sizeAt(r.Index(i).Interface(), most-n, depth+1)
			}
		case reflect.Map:
			for k, x := range r.Seq2() {
				if n > most {
					break
				}
				n += sizeAt(k.Interface(), most-n, depth+1)
				n += 2 + sizeAt(x.Interface(), most-n, depth+1)
			}
		}
	}
	return n
}

// functions are the calls that metering adds to an expression.
func (m *meter) functions() map[string]func(...any) (any, error) {
	charge := func(by measure) func(...any) (any, error) {
		return func(args ...any) (any, error) {
			each, v := args[0].(int), args[1]
			return v, m.spend(each * by.size(v, (WorkLimit-m.used)/each+1))
		}
	}
	return map[string]func(...any) (any, error){
		perRound:        func(args ...any) (any, error) { return args[1], m.spend(args[0].(int)) },
		string(perText): charge(perText),
		string(perItem): charge(perItem),
		string(perPart): charge(perPart),
		uniq:            func(args ...any) (any, error) { return m.uniq(args[0]) },
		matches:         func(args ...any) (any, error) { return m.matches(args[0], args[1]) },
	}
}

// uniq gives what Expr's own uniq does. Lists and objects have to be compared with each
// other, so it pays for each time.
func (m *meter) uniq(list any) (any, error) {
	r := reflect.ValueOf(list)
	if r.Kind() != reflect.Slice && r.Kind() != reflect.Array {
		return nil, fmt.Errorf("cannot uniq %s", r.Kind())
	}
	out, others := []any{}, []any{}
	texts, wholes, wholesAsFloats, floats := map[string]bool{}, map[int]bool{}, map[float64]bool{}, map[float64]bool{}
	for i := range r.Len() {
		v := r.Index(i).Interface()
		if err := m.spend(10); err != nil {
			return nil, err
		}
		var seen bool
		if s, ok := v.(string); ok {
			if err := m.spend(len(s) / textUnit); err != nil {
				return nil, err
			}
			if seen = texts[s]; !seen {
				texts[s] = true
			}
		} else if n, ok := wholeKey(v); ok {
			if seen = wholes[n] || floats[float64(n)]; !seen {
				wholes[n], wholesAsFloats[float64(n)] = true, true
			}
		} else if f, ok := v.(float64); ok {
			if seen = floats[f] || wholesAsFloats[f]; !seen {
				floats[f] = true
			}
		} else {
			size := 10 * deepSize(v, WorkLimit)
			for _, o := range others {
				if err := m.spend(size); err != nil {
					return nil, err
				}
				if seen = runtime.Equal(v, o); seen {
					break
				}
			}
			if !seen {
				others = append(others, v)
			}
		}
		if !seen {
			out = append(out, v)
		}
	}
	return out, nil
}

// wholeKey is the value of an int of any size, but not of a type made from one, such as a
// length of time.
func wholeKey(v any) (int, bool) {
	t := reflect.TypeOf(v)
	if t == nil || t.PkgPath() != "" {
		return 0, false
	}
	r := reflect.ValueOf(v)
	switch {
	case r.CanInt():
		return int(r.Int()), true
	case r.CanUint():
		return int(r.Uint()), true
	}
	return 0, false
}

// matches is the operator for a pattern that is not fixed.
func (m *meter) matches(text, pattern any) (any, error) {
	if text == nil || pattern == nil {
		return false, nil
	}
	s, isText := text.(string)
	p, isPattern := pattern.(string)
	if !isText || !isPattern {
		return nil, fmt.Errorf("matches needs two texts, not %T and %T", text, pattern)
	}
	if err := m.spend(len(p) * 20); err != nil {
		return nil, err
	}
	size, err := patternSize(p)
	if err != nil {
		return nil, err
	}
	if err := m.spend(size * (20 + matchPrice*(1+len(s)/textUnit))); err != nil {
		return nil, err
	}
	re, err := regexp.Compile(p)
	if err != nil {
		return nil, err
	}
	return re.MatchString(s), nil
}

// matchPrice is for each element of the text and each instruction of the pattern.
const matchPrice = 8

// patternSize is how many instructions a pattern becomes: x{100} is short to write.
func patternSize(p string) (int, error) {
	re, err := syntax.Parse(p, syntax.Perl)
	if err != nil {
		return 0, err
	}
	program, err := syntax.Compile(re.Simplify())
	if err != nil {
		return 0, err
	}
	return len(program.Inst), nil
}

// compileMetered is expr.Compile, which adds the counting after the checks and the
// optimizer. So neither of them sees it, and the messages stay the same.
func (m *meter) compileMetered(source string, options ...expr.Option) (*vm.Program, error) {
	c := conf.CreateNew()
	for _, set := range options {
		set(c)
	}
	for name := range c.Disabled {
		delete(c.Builtins, name)
	}
	c.Check()
	tree, err := exprcheck.ParseCheck(source, c)
	if err != nil {
		return nil, err
	}
	if err := optimizer.Optimize(&tree.Node, c); err != nil {
		return nil, err
	}
	ast.Walk(&tree.Node, metering{})
	for name, f := range m.functions() {
		c.Functions[name] = &builtin.Function{Name: name, Func: f}
	}
	return compiler.Compile(tree, c)
}

// metering adds the calls. A node is visited after the ones below it.
type metering struct{}

func (v metering) Visit(at *ast.Node) {
	switch n := (*at).(type) {
	case *ast.BinaryNode:
		switch n.Operator {
		case "==", "!=":
			// Comparing stops at the end of the smaller one.
			if !plain(n.Left) && !plain(n.Right) {
				charge(&n.Left, price{perPart, 10})
			}
		case "in":
			charge(&n.Left, name)
			if !constantMap(n.Right) {
				charge(&n.Right, price{perPart, 6})
			}
		case "+", "<", "<=", ">", ">=":
			charge(&n.Left, price{perText, 1})
			charge(&n.Right, price{perText, 1})
		case "contains":
			charge(&n.Left, price{perText, 2})
			charge(&n.Right, price{perText, 2})
		case "startsWith", "endsWith":
			charge(&n.Right, price{perText, 1})
		case "matches":
			if p, fixed := n.Right.(*ast.StringNode); fixed {
				if size, err := patternSize(p.Value); err == nil { // otherwise the compiler reports it
					charge(&n.Left, price{perText, matchPrice * size})
				}
			} else {
				*at = call(matches, n, n.Left, n.Right)
			}
		}
	case *ast.MemberNode:
		charge(&n.Property, name)
	case *ast.PairNode:
		charge(&n.Key, name)
	case *ast.CallNode: // such as now().Format(...)
		for i := range n.Arguments {
			charge(&n.Arguments[i], price{perText, 5})
		}
	case *ast.BuiltinNode:
		if n.Map != nil { // from the optimizer. Walk leaves it out
			ast.Walk(&n.Map, v)
		}
		if n.Name == "uniq" {
			*at = call(uniq, n, n.Arguments...)
			return
		}
		for i := range n.Arguments {
			body, loop := n.Arguments[i].(*ast.PredicateNode)
			if !loop {
				charge(&n.Arguments[i], prices[n.Name])
				continue
			}
			round := 5 + roundsOf[n.Name] + weight(body.Node)
			if n.Map != nil {
				round += weight(n.Map)
			}
			if n.Name == "groupBy" || n.Name == "sortBy" {
				charge(&body.Node, name)
			}
			body.Node = call(perRound, body.Node, whole(round), body.Node)
		}
	}
}

// name is the price of looking a text up or storing something under it, which reads all of
// it. Comparing it with another one while sorting costs about the same.
var name = price{perText, 1}

// charge puts a call around an operand, which counts its size and gives it back.
func charge(at *ast.Node, p price) {
	if p.by == free || plain(*at) {
		return
	}
	*at = call(string(p.by), *at, whole(p.each), *at)
}

// plain says that a node is a value of a small size.
func plain(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.NilNode, *ast.BoolNode, *ast.IntegerNode, *ast.FloatNode:
		return true
	case *ast.StringNode:
		return len(n.Value) < 4*textUnit
	}
	switch n.Type().Kind() {
	case reflect.Bool, reflect.Int, reflect.Float64:
		return true
	}
	return false
}

// constantMap says that the optimizer has turned a list into a map, to look things up in.
func constantMap(n ast.Node) bool {
	c, ok := n.(*ast.ConstantNode)
	return ok && reflect.ValueOf(c.Value).Kind() == reflect.Map
}

func whole(n int) ast.Node { return &ast.IntegerNode{Value: n} }

// call makes a call that has the type and the place of the node it stands for.
func call(name string, instead ast.Node, args ...ast.Node) ast.Node {
	n := &ast.CallNode{Callee: &ast.IdentifierNode{Value: name}, Arguments: args}
	n.SetLocation(instead.Location())
	n.SetNature(*instead.Nature())
	return n
}

// weight is the price of evaluating a node once, without the rounds of the loops in it.
func weight(n ast.Node) int {
	w := &weighing{}
	w.add(n)
	return w.total
}

type weighing struct{ total int }

func (w *weighing) add(nodes ...ast.Node) {
	for _, n := range nodes {
		if n != nil {
			w.total += 2
			w.inside(n)
		}
	}
}

func (w *weighing) inside(n ast.Node) {
	switch n := n.(type) {
	case *ast.PredicateNode:
		w.total += 100 // Expr keeps some memory for each time it starts a loop
	case *ast.UnaryNode:
		w.add(n.Node)
	case *ast.BinaryNode:
		w.add(n.Left, n.Right)
	case *ast.ChainNode:
		w.add(n.Node)
	case *ast.MemberNode:
		w.add(n.Node, n.Property)
	case *ast.SliceNode:
		w.add(n.Node, n.From, n.To)
	case *ast.CallNode:
		w.total += 15
		w.add(n.Callee)
		w.add(n.Arguments...)
	case *ast.BuiltinNode:
		switch n.Name {
		case "timezone":
			w.total += 1000 // it reads a file
		case "date", "duration":
			w.total += 50
		}
		w.add(n.Map)
		w.add(n.Arguments...)
	case *ast.VariableDeclaratorNode:
		w.add(n.Value, n.Expr)
	case *ast.SequenceNode:
		w.add(n.Nodes...)
	case *ast.ConditionalNode:
		w.add(n.Cond, n.Exp1, n.Exp2)
	case *ast.ArrayNode:
		w.add(n.Nodes...)
	case *ast.MapNode:
		w.add(n.Pairs...)
	case *ast.PairNode:
		w.add(n.Key, n.Value)
	}
}
