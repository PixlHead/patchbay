package definition

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/internal/schemas"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/types"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// The codes of a step that cannot be queued.
const (
	codeBadExpression = "bad_expression"
	codeBadParams     = "bad_params"
	codeUnknownNode   = "unknown_node"
)

// Facts are what the expressions of a run can read, in the form the database returns
// them. JSON that is nil reads as null, and so do an empty text and a zero time.
type Facts struct {
	Now          time.Time // db_now of ReadRun or LockRun. It is what now() gives, in UTC
	Input        []byte
	RunID        string
	StartedAt    time.Time
	FailedStep   string // the path of the step; only for on_failure
	Error        []byte // only for on_failure
	TriggerID    string // empty for a run that a person started
	TriggerType  string // empty for a run that a person started: it reads as manual
	ScheduledFor time.Time
	// Vars holds the variables of the scopes around, as they are stored, the innermost
	// first. One of them hides those of the same name further out.
	Vars [][]byte
	// Steps holds the steps that are read, by their id, also those that have not ended. SetStep
	// adds others later. StepsRead says which ones an expression needs.
	Steps map[string]StepFacts
	// Spent counts the work of reading these facts and of all the expressions that are
	// evaluated with them, also by the resolvers that ForStep returns. Nil means that nobody
	// wants to know.
	Spent *int
}

// StepFacts are what expressions can read of one step.
type StepFacts struct {
	Status        string
	Output, Error []byte
}

// Resolver evaluates the expressions of a run. Its errors are of type *sdk.Error, as the
// step should record them, and never retryable.
type Resolver struct {
	now   time.Time
	reach *reach
	env   map[string]any
	work  *meter
}

// NewResolver reads the facts. An error means that they are not what the database returns.
func NewResolver(f Facts) (*Resolver, error) {
	if f.Now.IsZero() {
		return nil, errors.New("the time of the transaction is missing")
	}
	var faults []error
	value := func(what string, b []byte) any {
		v, err := fromStored(what, b, f.Spent)
		faults = append(faults, err)
		return v
	}
	text := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	// The driver returns times in the zone of the machine.
	moment := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return t.UTC()
	}
	triggerType := f.TriggerType
	or(&triggerType, "manual")
	r := &Resolver{work: &meter{total: f.Spent}, now: f.Now.UTC(), reach: &reach{siblings: map[string]bool{}}, env: map[string]any{
		"input": value("the input", f.Input),
		"run": map[string]any{
			"id": f.RunID, "started_at": moment(f.StartedAt), "failed_step": text(f.FailedStep), "error": value("the error of the run", f.Error),
		},
		"trigger": map[string]any{"id": text(f.TriggerID), "type": triggerType, "scheduled_for": moment(f.ScheduledFor)},
		"steps":   map[string]any{},
	}}
	names := types.Map{}
	for _, stored := range slices.Backward(f.Vars) {
		vars, _ := value("the variables of a scope", stored).(map[string]any)
		for name, v := range vars {
			names[name] = typeOfVar(name)
			r.env[name] = v
		}
	}
	r.reach = r.reach.with(names)
	for id, s := range f.Steps {
		faults = append(faults, r.SetStep(id, s))
	}
	return r, errors.Join(faults...)
}

// SetStep sets what expressions can read of one step, also in the resolvers that ForStep
// has returned.
func (r *Resolver) SetStep(id string, s StepFacts) error {
	steps := r.env["steps"].(map[string]any)
	switch s.Status {
	case "success", "failed", "skipped", "canceled":
	default:
		r.reach.siblings[id] = false
		delete(steps, id)
		return nil
	}
	output, err := fromStored("the output of step "+id, s.Output, r.work.total)
	failure, err2 := fromStored("the error of step "+id, s.Error, r.work.total)
	r.reach.siblings[id] = true
	steps[id] = map[string]any{"status": s.Status, "output": output, "error": failure}
	return errors.Join(err, err2)
}

// readPrice is for each element of a value that is read, at any depth. It was set by measuring
// with the most expensive value that was found, 4 MiB of small objects.
const readPrice = 50

// fromStored reads what the database returned, and adds the work of that to spent.
func fromStored(what string, b []byte, spent *int) (any, error) {
	if b == nil {
		return nil, nil
	}
	var v any
	if err := schemas.Decode(b, &v); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	v = forExpr(v)
	if spent != nil {
		*spent += readPrice * deepSize(v, math.MaxInt32)
	}
	return v, nil
}

// ForStep returns a resolver for the same facts that may use the whole limit on work
// again. Each step gets its own, for its if and its with together.
func (r *Resolver) ForStep() *Resolver {
	fresh := *r
	fresh.work = &meter{total: r.work.total}
	return &fresh
}

// Condition evaluates a field that must be one expression that gives true or false.
func (r *Resolver) Condition(field, text string) (bool, error) {
	parts, err := Template(text)
	if err != nil {
		return false, badExpression(field, "%v", err)
	}
	if len(parts) != 1 || !parts[0].Expr {
		return false, badExpression(field, "must be one ${...} expression and nothing else")
	}
	v, err := r.eval(field, parts[0].Text)
	if err != nil {
		return false, err
	}
	// Checked here, because Expr would take a null for false without a word.
	is, ok := v.(bool)
	if !ok {
		kind := "null"
		if v != nil {
			kind = fmt.Sprintf("%T", v)
		}
		return false, badExpression(field, "must give true or false, not %s, in ${%s}", kind, parts[0].Text)
	}
	return is, nil
}

// Timestamp gives the time in a field that is a timestamp, or one expression that gives one.
func (r *Resolver) Timestamp(field, text string) (time.Time, error) {
	v, err := r.Value(field, text)
	if err != nil {
		return time.Time{}, err
	}
	got := kindOf(v)
	if v, ok := v.(string); ok {
		t, err := parseTimestamp(v)
		if err == nil {
			return t, nil
		}
		got = strconv.Quote(shortened(v))
	}
	return time.Time{}, badExpression(field, "must give a timestamp, such as 2027-01-31T09:00:00Z, not %s, in %s", got, text)
}

// List gives the list in a field that is a list, with expressions at any depth, or one
// expression that gives one.
func (r *Resolver) List(field string, v any) ([]any, error) {
	got, err := r.Value(field, v)
	if err != nil {
		return nil, err
	}
	list, ok := got.([]any)
	if !ok {
		return nil, badExpression(field, "must give a list, not %s, in %v", kindOf(got), v)
	}
	return list, nil
}

// kindOf says in words what a JSON value is.
func kindOf(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "true or false"
	case json.Number:
		return "a number"
	case string:
		return "a text"
	case []any:
		return "a list"
	}
	return "an object"
}

// Text gives the text in a field. If one expression fills it and gives something else, this is
// written as JSON.
func (r *Resolver) Text(field, s string) (string, error) {
	v, err := r.Value(field, s)
	if err != nil {
		return "", err
	}
	if text, ok := v.(string); ok {
		return text, nil
	}
	written, err := appendCanonical(nil, v)
	if err != nil {
		return "", badExpression(field, "%v, in %s", err, s)
	}
	return string(written), nil
}

// Value evaluates the expressions at any depth of a JSON value. The result is a JSON
// value again, with its numbers as json.Number. field names the value in errors.
func (r *Resolver) Value(field string, v any) (any, error) {
	switch v := v.(type) {
	case string:
		return r.text(field, v)
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			var err error
			if out[i], err = r.Value(fmt.Sprintf("%s[%d]", field, i), x); err != nil {
				return nil, err
			}
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for _, k := range slices.Sorted(maps.Keys(v)) {
			var err error
			if out[k], err = r.Value(field+"."+k, v[k]); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return v, nil
}

// Params gives the parameters a node step is queued with: the expressions in with are
// evaluated, the defaults of the manifest's top-level parameters filled in, and the result
// is checked against the manifest.
func (r *Resolver) Params(nodes *catalog.Catalog, node string, with map[string]any) (map[string]any, error) {
	n, known := nodes.Node(node)
	if !known {
		return nil, sdk.Fail(codeUnknownNode, "there is no node %q in this build of the engine", node)
	}
	resolved, err := r.Value("with", with)
	if err != nil {
		return nil, err
	}
	params := resolved.(map[string]any)
	properties, _ := n.Params["properties"].(map[string]any)
	for name, p := range properties {
		p, _ := p.(map[string]any)
		fallback, has := p["default"]
		if _, given := params[name]; has && !given {
			params[name] = fallback
		}
	}
	err = n.ParamSchema.Validate(params)
	if err == nil {
		return params, nil
	}
	failure, ok := errors.AsType[*jsonschema.ValidationError](err)
	if !ok {
		return nil, sdk.Fail(codeBadParams, "%s", storable(err.Error()))
	}
	var lines []string
	for _, f := range explain(failure, nil, nil) {
		at := "with"
		if len(f.at) > 0 {
			at += "." + fieldOf(f.at)
		}
		lines = append(lines, at+": "+f.message)
	}
	slices.Sort(lines)
	return nil, sdk.Fail(codeBadParams, "%s", storable(strings.Join(slices.Compact(lines), "; ")))
}

// text evaluates a text. One expression that fills it keeps its type.
func (r *Resolver) text(field, s string) (any, error) {
	parts, err := Template(s)
	if err != nil {
		return nil, badExpression(field, "%v", err)
	}
	var b strings.Builder
	for _, p := range parts {
		if !p.Expr {
			b.WriteString(p.Text)
			continue
		}
		v, err := r.eval(field, p.Text)
		if err != nil {
			return nil, err
		}
		if v, err = fromExpr(v); err != nil {
			return nil, badExpression(field, "%v, in ${%s}", err, p.Text)
		}
		if len(parts) == 1 {
			return v, nil
		}
		if text, ok := v.(string); ok {
			b.WriteString(text)
			continue
		}
		written, err := appendCanonical(nil, v)
		if err != nil {
			return nil, badExpression(field, "%v, in ${%s}", err, p.Text)
		}
		b.Write(written)
	}
	return b.String(), nil
}

func (r *Resolver) eval(field, source string) (any, error) {
	program, problems := compile(source, reflect.Invalid, r.reach, nil, r.now, r.work)
	if problems != nil {
		return nil, badExpression(field, "%s, in ${%s}", strings.Join(problems, "; "), source)
	}
	v, err := expr.Run(program, r.env)
	if err == nil {
		// A list can hold another one many times over, and the result has to be written out.
		err = r.work.spendOn(v, 20)
	}
	if err != nil {
		return nil, badExpression(field, "%s, in ${%s}", exprMessage(err), source)
	}
	return v, nil
}

func badExpression(field, format string, args ...any) error {
	return sdk.Fail(codeBadExpression, "%s: %s", field, storable(fmt.Sprintf(format, args...)))
}

// storable replaces what Postgres cannot hold. An error can quote a text that an
// expression made, and failing the step must not fail in turn.
func storable(s string) string {
	return strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", "\uFFFD"), "\uFFFD")
}

// forExpr turns the numbers in a JSON value into ones that Expr can count with. A whole
// number that would lose digits stays a json.Number: it can be passed on as it is, and
// counting with it is an error and not a wrong result.
func forExpr(v any) any {
	switch v := v.(type) {
	case json.Number:
		if tooLarge(string(v)) {
			return v
		}
		if digits, whole := wholeNumber(string(v)); whole {
			if n, err := strconv.Atoi(digits); err == nil {
				return n
			}
			f, _ := v.Float64()
			if canonicalFloat(f) != digits {
				return v
			}
		}
		f, _ := v.Float64()
		return f
	case []any:
		for i, x := range v {
			v[i] = forExpr(x)
		}
	case map[string]any:
		for k, x := range v {
			v[k] = forExpr(x)
		}
	}
	return v
}

func canonicalFloat(f float64) string {
	return canonicalNumber(strconv.FormatFloat(f, 'g', -1, 64))
}

// fromExpr turns the result of an expression into a JSON value, or says why it is none.
func fromExpr(v any) (any, error) {
	switch v := v.(type) {
	case nil, bool, json.Number:
		return v, nil
	case string:
		if strings.ContainsRune(v, 0) {
			return nil, errors.New(`gives a text with \u0000, which the database cannot store`)
		}
		if !utf8.ValidString(v) {
			return nil, errors.New("gives a text that is not valid UTF-8")
		}
		return v, nil
	case time.Time:
		b, err := v.MarshalText()
		if err != nil {
			return nil, errors.New("gives a time that RFC 3339 cannot write")
		}
		return string(b), nil
	case time.Duration:
		return nil, errors.New("gives a length of time, which JSON does not have; take a number from it, as in (a - b).Seconds()")
	}
	switch x := reflect.ValueOf(v); x.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return json.Number(strconv.FormatInt(x.Int(), 10)), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return json.Number(strconv.FormatUint(x.Uint(), 10)), nil
	case reflect.Float32, reflect.Float64:
		if f := x.Float(); math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, errors.New("gives a number that is not finite, such as a division by zero")
		}
		return json.Number(canonicalFloat(x.Float())), nil
	case reflect.Slice, reflect.Array:
		out := make([]any, x.Len())
		for i := range out {
			var err error
			if out[i], err = fromExpr(x.Index(i).Interface()); err != nil {
				return nil, err
			}
		}
		return out, nil
	case reflect.Map:
		out := make(map[string]any, x.Len())
		for k, value := range x.Seq2() {
			name, err := fromExpr(k.Interface())
			if err != nil {
				return nil, err
			}
			text, ok := name.(string)
			if !ok {
				return nil, errors.New("gives an object with a name that is not a text; use string(...) for the names")
			}
			if out[text], err = fromExpr(value.Interface()); err != nil {
				return nil, err
			}
		}
		return out, nil
	case reflect.Func:
		return nil, errors.New("gives a function and not a value; add brackets to call it")
	}
	return nil, fmt.Errorf("gives a %T, which is not a JSON value", v)
}
