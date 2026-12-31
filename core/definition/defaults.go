package definition

import (
	"strings"
	"time"
)

// or sets a value that was left out. Where zero is a value someone can write, the
// field is a pointer instead.
func or[T comparable](v *T, fallback T) {
	var zero T
	if *v == zero {
		*v = fallback
	}
}

// DefaultPriority is that of a workflow that names none.
const DefaultPriority = 50

func (w *Workflow) setDefaults() {
	or(&w.Priority, new(DefaultPriority))
	if w.Concurrency != nil {
		or(&w.Concurrency.OnLimit, "queue")
	}
	w.Defaults.Retry.setDefaults()
	for i := range w.Triggers {
		w.Triggers[i].setDefaults()
	}
	setStepDefaults(w.Steps)
	setStepDefaults(w.OnFailure)
}

func (t *Trigger) setDefaults() {
	or(&t.Enabled, new(true))
	if t.Type == Schedule {
		or(&t.Timezone, "UTC")
	} else {
		or(&t.Method, "POST")
		or(&t.Respond, "ack")
		if a := t.Auth; a != nil {
			switch a.Type {
			case HMAC:
				or(&a.Header, signatureHeader)
			case Bearer:
				or(&a.Header, BearerHeader)
			}
		}
	}
}

func (r *Retry) setDefaults() {
	if r == nil {
		return
	}
	or(&r.Backoff, "exponential")
	or(&r.InitialDelay, Duration(5*time.Second))
	or(&r.MaxDelay, Duration(5*time.Minute))
	or(&r.Factor, 2)
	or(&r.Jitter, new(true))
}

func setStepDefaults(steps []Step) {
	for i := range steps {
		s := &steps[i]
		or(&s.OnError, "fail")
		s.Retry.setDefaults()
		switch s.Type {
		case ForeachStep:
			or(&s.As, "item")
			or(&s.Concurrency, 1)
			or(&s.MaxItems, 1000)
			or(&s.OnItemError, "fail")
		case LoopStep, AgentStep:
			or(&s.OnExhausted, "fail")
		case ApprovalStep:
			if s.Approvers == nil {
				s.Approvers = []string{"admin"}
			}
		}
		for j := range s.Tools {
			or(&s.Tools[j].Name, strings.ReplaceAll(s.Tools[j].Node, ".", "_"))
		}
		setStepDefaults(s.Steps)
		for j := range s.Cases {
			setStepDefaults(s.Cases[j].Steps)
		}
		setStepDefaults(s.Default)
	}
}
