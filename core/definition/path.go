package definition

import (
	"slices"
	"strings"
)

// StepsOf returns the steps of a scope, found by the scope's path as a run stores it, such
// as check_hosts[2] or escalate/still_full. It returns nil if there is no such scope.
func (w *Workflow) StepsOf(scope string) []Step {
	steps, rest := w.Steps, scope
	if first, inside, _ := strings.Cut(scope, "/"); first == onFailurePath {
		steps, rest = w.OnFailure, inside
	}
	for rest != "" {
		var opener string
		opener, rest, _ = strings.Cut(rest, "/")
		id, _, numbered := strings.Cut(opener, "[")
		s, found := stepIn(steps, id)
		switch {
		case !found:
			return nil
		case s.Type == SwitchStep && !numbered:
			var branch string
			branch, rest, _ = strings.Cut(rest, "/")
			steps = s.branch(branch)
		case (s.Type == ForeachStep || s.Type == LoopStep) && numbered:
			steps = s.Steps
		default: // nothing in the definition says what is in the scope of an agent
			return nil
		}
	}
	return steps
}

// StepAt returns the step at a path as a run stores it, such as check_hosts[2]/df.
func (w *Workflow) StepAt(path string) (Step, bool) {
	scope, id := "", path
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		scope, id = path[:i], path[i+1:]
	}
	return stepIn(w.StepsOf(scope), id)
}

func stepIn(steps []Step, id string) (Step, bool) {
	i := slices.IndexFunc(steps, func(s Step) bool { return s.ID == id })
	if i < 0 {
		return Step{}, false
	}
	return steps[i], true
}

// defaultBranch is the name of a switch's default in paths. No case can have it as its id.
const defaultBranch = "default"

func (s Step) branch(name string) []Step {
	if name == defaultBranch {
		return s.Default
	}
	i := slices.IndexFunc(s.Cases, func(c Case) bool { return c.ID == name })
	if i < 0 {
		return nil
	}
	return s.Cases[i].Steps
}
