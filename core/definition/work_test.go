package definition

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/sdk"
	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/builtin"
)

// large holds data of the size that one step's output may have.
func large(t testing.TB) *Resolver {
	t.Helper()
	var objects, lists, texts []any
	for i := range 20_000 {
		objects = append(objects, map[string]any{"id": i, "name": fmt.Sprint("host-", i), "tags": []any{"a", "b", i}})
		lists = append(lists, []any{i})
	}
	for i := range 200 {
		texts = append(texts, strings.Repeat("x", 20_000)+fmt.Sprint(i))
	}
	names := map[string]any{} // enough of them that each look-up reads the whole name
	for i := range 20 {
		names[fmt.Sprint("name-", i)] = i
	}
	input, err := json.Marshal(map[string]any{
		"names": names, "named": map[string]any{strings.Repeat("n", 1<<20): 1},
		"objects": objects, "lists": lists, "texts": texts, "text": strings.Repeat("a", 4<<20-20),
		"log": strings.Repeat("2026-12-25T10:00:00 host-7 INFO request served in 12 ms\n", 70_000),
	})
	if err != nil {
		t.Fatal(err)
	}
	f := facts()
	f.Input = input
	// Postgres gives a number back with all its digits.
	f.Steps["counts"] = StepFacts{Status: "success", Output: []byte(`{"n": 1` + strings.Repeat("0", 131_000) + `}`)}
	return resolver(t, f)
}

// Each of these would run for seconds or for ever, or fill the memory.
func TestTooMuchWork(t *testing.T) {
	t.Parallel()
	r := large(t)
	for _, source := range []string{
		"let a = 1..900; count(a, count(a, count(a, false) > 0) > 0)",
		"count(1..900000, count([], true) > 0)",
		"reduce(1..40, [#acc, #acc], 1)",
		"reduce(1..40, ({'a': #acc, 'b': #acc}), 1)",
		"reduce(1..20000, [#acc], 1)", // not much work, but Postgres would refuse it
		"uniq(input.lists)", "uniq(input.objects)",
		"input.text matches '((a?){30}){30}b'",
		"input.text matches ('((a?){30}){30}' + input.text[:1])",
		"count(1..900000, 'a' matches ('(a?){900}' + string(#)))",
		"count(1..20000, # in input.objects)",
		"count(1..900000, input.objects == input.objects)",
		"count(1..900000, input.text != input.text[1:])",
		"count(1..900000, input.text < input.text)",
		"count(1..900000, input.text contains 'b')",
		"count(1..900000, input.log startsWith input.log)",
		"count(1..900000, (input.text + 'x') endsWith 'b')",
		"count(1..900000, len(input.text) == 0)",
		"count(1..900000, upper(input.text) == '')",
		"count(1..900000, trim(input.text) == '')",
		"count(1..900000, indexOf(input.text, 'b') == 0)",
		"count(1..900000, replace(input.text, 'b', 'c') == '')",
		"count(1..900000, split(input.text, 'b') == [])",
		"count(1..900000, now().Format(input.text) == '')",
		"count(1..100000, now(timezone('Europe/Berlin')).Hour() == 25)", // each one reads a file
		"map(filter(1..400000, # > 0), len(input.text))",
		"'a' matches input.text",
		"let p = '[' + input.text[:200000] + ']'; count(1..20, 'b' matches p)", // long to read, and small after that
		"let a = 1..100000; count(1..1000, max(a) == 1)",
		"let a = 1..100000; count(1..1000, median(a) == 1)",
		"let a = 1..100000; count(1..10000, sum(a) == 1)",
		"count(1..1000, sortBy(input.objects, .name)[0] == '')",
		"count(1..1000, len(groupBy(input.objects, .name)) == 0)",
		"count(1..1000, len(map(filter(input.objects, .id > 5), .name)) == 0)",
		// Texts used as names. Without a price, 15,000 rounds of these take 3 to 12 seconds.
		"len(groupBy(1..2000, input.text[#:]))", "len(sortBy(1..2000, input.text[#:]))",
		"count(1..2000, input.text in input.names)", "count(1..2000, input.text in ['a', 'b'])",
		"count(1..2000, input.names[input.text] == 1)", "count(1..2000, input.names?.[input.text] == 1)", "count(1..2000, get(input.names, input.text) == 1)",
		"count(1..2000, len({(input.text): 1}) == 0)", "count(1..2000, len(fromPairs([[input.text, 1]])) == 0)",
		"count(1..2000, len(merge(input.named, {'a': 1})) == 0)",
		"count(1..100000, input.names['" + strings.Repeat("n", 16_000) + "'] == 1)", "count(1..100000, len({'" + strings.Repeat("n", 16_000) + "': 1}) == 0)",
		// Numbers with so many digits that they stay texts.
		"len(groupBy(1..100000, steps.counts.output.n))", "map(1..8000, steps.counts.output.n)",
	} {
		_, err := r.ForStep().Value("x", "${"+source+"}")
		e, ok := errors.AsType[*sdk.Error](err)
		if !ok || e.Code != "bad_expression" || e.Retryable || e.Message != "x: takes too much work, in ${"+source+"}" {
			t.Errorf("%.200s: %.300v", source, err)
		}
	}
}

// What a workflow may well want to do with that much data is allowed.
func TestAllowedWork(t *testing.T) {
	t.Parallel()
	r := large(t)
	for _, source := range []string{
		"map(filter(input.objects, .id % 2 == 0 && .name != 'host-7'), .name)",
		"filter(input.objects[:500], let o = #; any(input.objects[:500], .id == o.id))",
		"uniq(map(input.objects, .name))", "uniq(input.objects[:100])", "sortBy(input.objects, .name)", "groupBy(input.objects, .name)",
		"filter(split(input.log, '\\n'), # contains 'ERROR')", "filter(split(input.log, '\\n'), # matches '^\\\\S+ host-\\\\d+ ERROR')",
		"input.log matches 'ERROR|FATAL'", "len(upper(input.text))", "input.objects", "input.text",
		"reduce(1..4000, [#acc], 1)",
		"count(1..100000, len(input.objects) == 0)", // a list knows its length
		"count(1..10000, input.objects == nil)",
		"fromPairs(map(input.objects, [.name, .id]))", "len(merge(input.names, fromPairs(map(input.objects, [.name, #]))))",
		"count(input.objects, .name in input.names || input.names[.name] == 1)", "input.names[input.text]", "map(input.objects, ({(.name): .id}))",
	} {
		if _, err := r.ForStep().Value("x", "${"+source+"}"); err != nil {
			t.Errorf("%.200v", err)
		}
	}
}

// The limit is for all expressions of one step together, and the next step starts anew.
func TestWorkIsForEachStep(t *testing.T) {
	const third = "${count(1..400000, # % 7 == 3 && # % 5 == 2 && # > 5 || # < 9)}"
	step := resolver(t, facts()).ForStep()
	if _, err := step.Value("x", third); err != nil {
		t.Fatal(err)
	}
	first := step.work.used
	if first < WorkLimit/4 || first > WorkLimit/2 {
		t.Fatalf("the test wants something between a quarter and a half of the limit, not %d", first)
	}
	if _, err := step.ForStep().Condition("if", strings.Replace(third, ")}", ") > 1}", 1)); err != nil {
		t.Errorf("another step: %v", err)
	}
	with := map[string]any{"a": third, "b": third, "c": third, "d": third}
	_, err := step.Value("with", with)
	if err == nil || !strings.Contains(err.Error(), "takes too much work") {
		t.Errorf("five times in one step: %v", err)
	}
	if _, err := step.Value("x", "${count(1..2, true)}"); err == nil {
		t.Error("a step that is over the limit may go on")
	}
	step = step.ForStep()
	if _, err := step.Value("x", "${reduce(1..40, [#acc, #acc], 1)}"); err == nil || step.work.used != WorkLimit {
		t.Errorf("one that is refused at once leaves %d, error %v", WorkLimit-step.work.used, err)
	}
	again := step.ForStep()
	if _, err := again.Value("x", third); err != nil || again.work.used != first {
		t.Errorf("counted %d and then %d, error %v", first, again.work.used, err)
	}
}

// A function without a price could be used without limit. After an update of Expr, set one.
func TestEveryFunctionHasAPrice(t *testing.T) {
	for _, name := range builtin.Names {
		if _, ok := prices[name]; !ok {
			t.Errorf("%s has no price in work.go", name)
		}
	}
	if len(prices) != len(builtin.Names) {
		t.Errorf("%d prices for %d functions", len(prices), len(builtin.Names))
	}
}

// unmetered evaluates with Expr as it is.
func unmetered(r *Resolver, source string) (any, error) {
	program, err := expr.Compile(source, expr.Env(r.reach.env()), expr.DisableBuiltin("$env"), nowIs(r.now))
	if err != nil {
		return nil, err
	}
	return expr.Run(program, r.env)
}

// Counting changes no result and no message.
func TestCountingChangesNothing(t *testing.T) {
	r := resolver(t, facts())
	for _, source := range []string{
		"input.n + 1", "input.host + '!'", "input.half + input.n", "'a' + 'b'", "now() + duration('1h')", "now() - run.started_at < duration('2h')",
		"input.n < input.half", "input.host >= 'a'", "input.list == [1, 'x', nil]", "input.list != input.list", "input.none == nil", "input.missing?.x == 5", "(input.missing?.x ?? 7) == 7",
		"steps.done.output.code in [1, 2, 3]", "input.host in ['a.example', 'b']", "'b' in input.object", "1 in input.list", "input.list in [[1, 'x', nil]]", "input.host in steps.done",
		"input.host matches '^a\\\\.'", "input.host matches ('^' + 'a')", "input.none matches 'a'", "input.host matches input.none", "input.host contains '.'", "input.host startsWith 'a.'", "input.host endsWith input.host",
		"input.n matches ('a' + input.host)", "input.host matches ('(' + input.host)",
		"uniq([1, 1.0, '1', nil, nil, true, [1], [1.0], {'a': 1}, {'a': 1}])", "uniq(input.ports)", "uniq(5)", "uniq(input.none)", "len(uniq([1..3, 1..3])[0])",
		"filter(input.ports, # == '80')", "filter(input.ports, # == '80')[0]", "find(input.ports, # startsWith '8')", "len(filter(1..9, # % 2 == 0))", "map(filter(1..9, # > 3), # * 2)", "filter(1..9, # > 3)[-1]",
		"count(1..9, # > 3) > 2", "count(1..9, # > 3) > 0", "sum(1..9, # * 2)", "sum(1..100)", "sum(map(1..9, # + 1))", "reduce(1..9, #acc + #, 0)", "reduce(1..3, #acc + #index)", "all(1..9, # > 0) && all(1..9, # < 5)",
		"one(1..3, # == 2)", "none(1..3, # == 2)", "findLast(1..9, # < 4)", "findIndex(1..9, # == 4)", "findLastIndex(1..9, # < 4)", "groupBy(1..5, # % 2 == 0 ? 'even' : 'odd').even",
		"sortBy(input.ports, #, 'desc')", "map(1..3, let x = #; map(1..x, # + x))", "any(input.list, # == nil)", "map(input.list, #)", "map(5, #)",
		"sort([3, 1, 2])", "sort(['b', 'a'], 'desc')", "max(1, [2, 3])", "min([3, 1.5])", "mean([1, 2])", "median(1..4)", "join(input.ports, '-')", "flatten([1, [2, [3]]])", "string(input.list)", "toJSON({'a': [1]})", "fromJSON('{\"a\": [1]}').a",
		"split('a b', ' ')", "split('a b c', ' ', 2)", "replace('aa', 'a', 'b', 1)", "upper(input.host)", "trim(' x ')", "trim('xax', 'x')", "indexOf('ab', 'b')", "repeat('ab', 2)", "len(input.host)", "len(input.list)", "len(5)", "int('5')", "int('x')", "float('1.5')",
		"date('2026-12-25').Year()", "now().Format('2006')", "now(timezone('Asia/Tokyo')).Hour()", "duration('90s').Minutes()", "concat([1], [2])", "reverse([1, 2])", "first(input.list)", "take(input.list, 2)", "get(input.object, 'a')",
		"fromPairs([['a', 1]])", "merge({'a': 1}, {'b': 2})", "keys({'a': 1})", "values({'a': 1})", "toBase64('a')", "fromBase64('YQ==')", "input.host[0:3]", "input.object['a']", "input.object[input.none ?? 'b']", "input.object[input.host]", "{(input.host): 1}", "{(input.host): 1}[input.host]",
		"input.object['" + strings.Repeat("n", 100) + "']", "{'" + strings.Repeat("n", 100) + "': 1}", "input.list[input.n - 5]", "input.list[input.host]", "input.n[input.host]", "{(input.n): 1}", "input.n in input.object",
		"input.host not in input.object", "groupBy(input.ports, #)", "groupBy(input.list, #)", "sortBy(input.list, #)", "get(input.list, 1)", "get(input.object, input.host)", "fromPairs([[1, 2]])", "merge(input.object, input.object)", "if input.yes { 1 } else { 2 }",
		"input.list + 1", "input.large + 1", "input.none.x", "input.list[9]", "1 < 'a'", "'a' - 1", "input.host * 2", "[1] contains 2", "input.host matches '('", "upper(5)", "nope(1)", "sort(1)",
	} {
		want, wantErr := unmetered(r, source)
		got, err := r.ForStep().eval("x", source)
		if wantErr != nil {
			// matches has a message of its own, because Expr's is about Go.
			if message := exprMessage(wantErr); err == nil || !strings.HasPrefix(err.Error(), "x: "+message) && !strings.Contains(message, "interface conversion") {
				t.Errorf("%s: %v, and Expr says %s", source, err, message)
			}
		} else if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %#v, %v, and Expr gives %#v", source, got, err, want)
		}
	}
}

// uniq is the only function that the engine writes again.
func TestUniq(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewPCG(1, 2))
	values := []any{0, 1, 2, 1.0, 1.5, int64(1), int64(7), uint8(2), "a", "b", "", nil, true, false, json.Number("1"), began, moment, moment.UTC(), moment.Sub(began), int(moment.Sub(began)),
		[]any{}, []any{1}, []any{1.0}, []int{1}, []any{"a", nil}, map[string]any{}, map[string]any{"a": 1}, map[string]any{"a": 1.0}, 1 << 60, float64(1 << 60), 1<<60 + 1}
	r := resolver(t, facts())
	for range 3000 {
		list := make([]any, random.IntN(40))
		for i := range list {
			list[i] = values[random.IntN(len(values))]
		}
		r.env["input"] = list
		want, err := unmetered(r, "uniq(input)")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := new(meter).uniq(list); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%#v: %#v, %v, and Expr gives %#v", list, got, err, want)
		}
	}
}
