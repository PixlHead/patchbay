package definition

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// The validator of JSON Schemas cannot stop either, and a few bytes can keep it busy for hours.
// But it calls the function for the format of a value before it looks inside that value or into
// the other parts of a schema. So every part gets such a function here, which counts and ends the
// check when it is too much. The reasons are in "Finding 3" in docs/design/m5-triggers.md.
//
// The type, const and enum come before that function. Whoever leads to a part pays for them.

// The prices, in the units of a meter. They were set by measuring.
const (
	visitPrice  = 40 // for looking at a value with one part of a schema
	keyPrice    = 30 // for each field of an object
	numberPrice = 70 // for reading a number, besides its digits
	choicePrice = 3  // for each value of an enum
)

// checkMetered checks a value against a schema, or gives errTooMuchWork. Schema and anchored come
// from schemas.CompileParts. It changes them, so they must belong to the caller.
func (m *meter) checkMetered(schema *jsonschema.Schema, anchored []*jsonschema.Schema, v any) (err error) {
	c := &checking{meter: m, visit: visitPrice, parts: map[*jsonschema.Schema]*part{}}
	c.add(append(anchored, schema))
	for s, p := range c.parts {
		if d := s.DynamicRef; d != nil { // it leads to one of the parts with this name
			p.same = append(p.same, d.Ref)
			for other := range c.parts {
				if d.Anchor != "" && other.DynamicAnchor == d.Anchor {
					p.same = append(p.same, other)
				}
			}
		}
		if s.RecursiveRef != nil { // the same of an older draft, where it can lead to any part
			for other, q := range c.parts {
				if q.choices > 0 {
					p.same = append(p.same, other)
				}
			}
		}
	}
	// An error notes its whole place, and each part looks back at those before it that saw the
	// same value.
	c.visit += 2*depthOf(v) + c.longestChain()/4
	defer func() {
		if r := recover(); r == errTooMuchWork {
			err = errTooMuchWork
		} else if r != nil {
			panic(r)
		}
	}()
	return schema.Validate(v)
}

type checking struct {
	*meter
	visit       int
	unevaluated bool // some part has unevaluatedItems or unevaluatedProperties
	parts       map[*jsonschema.Schema]*part
}

// part is what the count has to know about one part of a schema.
type part struct {
	*jsonschema.Schema
	same     []*jsonschema.Schema // parts that look at the same value
	each     []*jsonschema.Schema // parts that look at every item of a list, or at every field
	integer  bool                 // it has to find out whether a number is whole
	choices  int                  // the price of comparing a value with const and enum
	numbers  int                  // how many numbers these have
	ofThose  int                  // the price of reading them, which happens for each number
	perText  int                  // for each element of a text
	patterns []pattern            // of patternProperties
}

type pattern struct {
	price int
	leads *jsonschema.Schema
}

// add takes in these parts and all that they lead to.
func (c *checking) add(todo []*jsonschema.Schema) {
	for len(todo) > 0 {
		s := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if s == nil || c.parts[s] != nil {
			continue
		}
		p := &part{Schema: s, perText: 3}
		c.parts[s] = p
		c.unevaluated = c.unevaluated || s.UnevaluatedItems != nil || s.UnevaluatedProperties != nil

		p.same = slices.Concat([]*jsonschema.Schema{s.Ref, s.RecursiveRef, s.Not, s.If, s.Then, s.Else}, s.AllOf, s.AnyOf, s.OneOf)
		for _, d := range s.DependentSchemas {
			p.same = append(p.same, d)
		}
		for _, d := range s.Dependencies { // of older drafts
			if d, ok := d.(*jsonschema.Schema); ok {
				p.same = append(p.same, d)
			}
		}
		p.each = []*jsonschema.Schema{s.Contains, s.Items2020, s.UnevaluatedItems, s.UnevaluatedProperties}
		for _, other := range []any{s.Items, s.AdditionalItems, s.AdditionalProperties} {
			if other, ok := other.(*jsonschema.Schema); ok {
				p.each = append(p.each, other)
			}
		}
		if s.Types != nil {
			types := s.Types.ToStrings()
			p.integer = slices.Contains(types, "integer") && !slices.Contains(types, "number")
		}
		if s.Const != nil {
			p.choice(*s.Const)
		}
		if s.Enum != nil {
			for _, v := range s.Enum.Values {
				p.choice(v)
			}
		}
		if s.Pattern != nil {
			p.perText += pricePerText(s.Pattern)
		}
		for re, leads := range s.PatternProperties {
			p.patterns = append(p.patterns, pattern{pricePerText(re), leads})
			todo = append(todo, leads)
		}
		c.count(p)

		p.same = slices.DeleteFunc(p.same, func(s *jsonschema.Schema) bool { return s == nil })
		p.each = slices.DeleteFunc(p.each, func(s *jsonschema.Schema) bool { return s == nil })
		todo = slices.Concat(todo, p.same, p.each, s.PrefixItems)
		if d := s.DynamicRef; d != nil {
			todo = append(todo, d.Ref)
		}
		if tuple, ok := s.Items.([]*jsonschema.Schema); ok { // of older drafts
			p.each, todo = append(p.each, tuple...), append(todo, tuple...)
		}
		if s.PropertyNames != nil {
			todo = append(todo, s.PropertyNames)
		}
		for _, field := range s.Properties {
			todo = append(todo, field)
		}
	}
}

// choice takes in a value of const or enum.
func (p *part) choice(v any) {
	p.choices += choicePrice
	switch v := v.(type) {
	case json.Number:
		p.numbers++
		p.ofThose += weightOf(v)
	case string:
		p.choices += len(v) / textUnit
	case []any, map[string]any:
		p.choices += 2 * weightOf(v)
	}
}

// pricePerText is the price of a pattern for each element of a text.
func pricePerText(re jsonschema.Regexp) int {
	size, err := patternSize(re.(*regexp.Regexp).String())
	if err != nil {
		return WorkLimit // it was compiled before, so this cannot happen
	}
	return matchPrice * size
}

// count puts the counter into a part.
func (c *checking) count(p *part) {
	counter := &jsonschema.Format{Validate: func(v any) error {
		c.pay(c.price(p, v))
		return nil
	}}
	if own := p.Format; own != nil { // only if a part names an older draft
		p.perText += 50
		if own.Name == "regex" { // which is compiled, and can be long though it is written short
			p.perText = WorkLimit / 1000
		}
		counted := counter.Validate
		counter = &jsonschema.Format{Name: own.Name, Validate: func(v any) error { _ = counted(v); return own.Validate(v) }}
	}
	p.Format = counter
}

func (c *checking) pay(n int) {
	if c.spend(n) != nil {
		panic(errTooMuchWork)
	}
}

// price is that of looking at a value with a part, without what the parts that it leads to do.
func (c *checking) price(p *part, v any) int {
	n := 0
	for _, s := range p.same {
		n += c.before(s, v)
	}
	switch v := v.(type) {
	case string:
		n += p.perText * (1 + len(v)/textUnit)
	case json.Number:
		if p.Minimum != nil || p.Maximum != nil || p.ExclusiveMinimum != nil || p.ExclusiveMaximum != nil {
			n += 2 * weightOf(v)
		}
		if p.MultipleOf != nil {
			n += 4 * weightOf(v)
		}
	case []any:
		if p.UniqueItems {
			times := 2
			if len(v) <= 20 { // each one is compared with each other
				times = len(v)
			}
			n += times * weightOf(v)
		}
		for i, x := range v {
			if i < len(p.PrefixItems) {
				n += c.before(p.PrefixItems[i], x)
			}
			for _, s := range p.each {
				n += c.before(s, x)
			}
			if n > WorkLimit {
				break
			}
		}
	case map[string]any:
		n += keyPrice * (len(p.Required) + len(p.Dependencies))
		for name, names := range p.DependentRequired {
			if _, has := v[name]; has {
				n += keyPrice * len(names)
			}
		}
		for name, x := range v {
			n += keyPrice + len(name)/textUnit
			if s := p.Properties[name]; s != nil {
				n += c.before(s, x)
			}
			if p.PropertyNames != nil {
				n += c.before(p.PropertyNames, name)
			}
			for _, re := range p.patterns {
				n += re.price*(1+len(name)/textUnit) + c.before(re.leads, x)
			}
			for _, s := range p.each {
				n += c.before(s, x)
			}
			if n > WorkLimit {
				break
			}
		}
	}
	return n
}

// before is the price of what a part does with a value before it counts.
func (c *checking) before(s *jsonschema.Schema, v any) int {
	p := c.parts[s]
	n := c.visit + p.choices
	switch v := v.(type) {
	case json.Number:
		if p.integer {
			n += weightOf(v)
		}
		if p.numbers > 0 {
			n += p.numbers*weightOf(v) + p.ofThose
		}
	case []any:
		if c.unevaluated {
			n += keyPrice * len(v)
		}
	case map[string]any:
		if c.unevaluated {
			n += keyPrice * len(v)
		}
	}
	return n
}

// weightOf is the price of reading a value once, for a comparison.
func weightOf(v any) int {
	n := 10
	switch v := v.(type) {
	case string:
		n += len(v) / textUnit
	case json.Number: // it becomes an exact fraction
		n = numberPrice + 2*len(v)
		if i := strings.IndexAny(string(v), "eE"); i >= 0 {
			power, _ := strconv.Atoi(string(v)[i+1:]) // of a number that fits in 64 bits
			n += max(power, -power) / 2
		}
	case []any:
		for _, x := range v {
			n += weightOf(x)
		}
	case map[string]any:
		for name, x := range v {
			n += keyPrice + len(name)/textUnit + weightOf(x)
		}
	}
	return n
}

func depthOf(v any) int {
	deepest := 0
	switch v := v.(type) {
	case []any:
		for _, x := range v {
			deepest = max(deepest, 1+depthOf(x))
		}
	case map[string]any:
		for _, x := range v {
			deepest = max(deepest, 1+depthOf(x))
		}
	}
	return deepest
}

// longestChain is how many parts can look at one value after each other, each because of the one
// before. A chain that comes back to its start is an error, which the validator reports.
func (c *checking) longestChain() int {
	lengths := map[*jsonschema.Schema]int{}
	var from func(*jsonschema.Schema) int
	from = func(s *jsonschema.Schema) int {
		n, known := lengths[s]
		if known {
			return n
		}
		lengths[s] = 0
		for _, next := range c.parts[s].same {
			n = max(n, from(next))
		}
		lengths[s] = n + 1
		return n + 1
	}
	longest := 0
	for s := range c.parts {
		longest = max(longest, from(s))
	}
	return longest
}
