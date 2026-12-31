package definition

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// The rules a problem can come from: reading the JSON, the schema, and the
// second-stage rules.
const (
	RuleJSON        = "json"
	RuleSchema      = "schema"
	RuleUnique      = "unique-ids"
	RuleNeeds       = "needs"
	RuleNode        = "node"
	RuleCredentials = "credentials"
	RuleFromAgent   = "from-agent"
	RuleRetry       = "retry"
	RuleExpression  = "expression"
	RuleApprovers   = "approvers"
	RuleSchedule    = "schedule"
	RuleWait        = "wait"
	RuleJSONSchema  = "json-schema"
	RuleRoute       = "route"
	RuleWebhook     = "webhook"
	RuleStorable    = "storable"
)

// Problem is one thing wrong with a definition.
type Problem struct {
	Path    string // the step, such as check_hosts/df; or "workflow", or "trigger nightly"
	Field   string // where in it, such as with.command; may be empty
	Rule    string
	Message string
}

func (p Problem) String() string {
	if p.Field == "" {
		return fmt.Sprintf("%s: %s: %s", p.Path, p.Rule, p.Message)
	}
	return fmt.Sprintf("%s: %s: %s: %s", p.Path, p.Rule, p.Field, p.Message)
}

// Problems is everything wrong with a definition, as one error.
type Problems []Problem

func (p Problems) Error() string {
	lines := make([]string, len(p))
	for i, x := range p {
		lines[i] = x.String()
	}
	return strings.Join(lines, "\n")
}

var idForm = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

const (
	workflowPath  = "workflow"
	onFailurePath = "@on_failure"
)

// locate turns the place of a value in the document into a step path and a field.
// A step without a usable id is named by its position, such as steps[2].
func locate(doc any, tokens []string) (path, field string) {
	var steps []string
	at, isStep := doc, false
	name := func(list string, i int) string {
		m, _ := at.(map[string]any)
		if id, _ := m["id"].(string); idForm.MatchString(id) {
			return id
		}
		return fmt.Sprintf("%s[%d]", list, i)
	}
	i := 0
	for i+1 < len(tokens) {
		m, _ := at.(map[string]any)
		list, _ := m[tokens[i]].([]any)
		n, err := strconv.Atoi(tokens[i+1])
		if list == nil || err != nil || n >= len(list) {
			break
		}
		top := len(steps) == 0
		at = list[n]
		switch key := tokens[i]; {
		case key == "triggers" && top:
			return "trigger " + name(key, n), fieldOf(tokens[i+2:])
		case key == "on_failure" && top:
			steps = append(steps, onFailurePath, name(key, n))
			isStep = true
		case key == "steps":
			steps = append(steps, name(key, n))
			isStep = true
		case key == "default" && isStep:
			steps = append(steps, "default", name(key, n))
		case key == "cases" && isStep:
			steps = append(steps, name(key, n))
			isStep = false
		default:
			return joined(steps), fieldOf(tokens[i:])
		}
		i += 2
	}
	return joined(steps), fieldOf(tokens[i:])
}

func joined(steps []string) string {
	if len(steps) == 0 {
		return workflowPath
	}
	return strings.Join(steps, "/")
}

func fieldOf(tokens []string) string {
	var b strings.Builder
	for _, t := range tokens {
		if _, err := strconv.Atoi(t); err == nil {
			fmt.Fprintf(&b, "[%s]", t)
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('.')
		}
		b.WriteString(t)
	}
	return b.String()
}

// lookup returns the value at a place in the document, or nil.
func lookup(doc any, tokens []string) any {
	for _, t := range tokens {
		switch v := doc.(type) {
		case map[string]any:
			doc = v[t]
		case []any:
			n, err := strconv.Atoi(t)
			if err != nil || n < 0 || n >= len(v) {
				return nil
			}
			doc = v[n]
		default:
			return nil
		}
	}
	return doc
}
