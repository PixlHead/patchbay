package definition

import (
	"errors"
	"testing"
)

// Whatever is sent, Load answers with a workflow or with problems that name their
// place and rule. It never panics.
func FuzzLoad(f *testing.F) {
	for _, name := range []string{"minimal", "disk-cleanup"} {
		b, err := specExample(name)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(b))
	}
	f.Add(flow(wait("a", `"if": "${steps.a.output}"`), `"output": ["${$env}", "${steps[1]}", "${let x = 1; x}"],`))
	f.Add(flow(wait("a", `"needs": ["b"]`) + "," + wait("b")))
	c, err := loadNodes()
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, doc string) {
		w, err := Load([]byte(doc), c)
		if err == nil {
			if w == nil {
				t.Error("neither a workflow nor an error")
			}
			return
		}
		problems, ok := errors.AsType[Problems](err)
		if !ok || len(problems) == 0 {
			t.Fatalf("a %T: %v", err, err)
		}
		for _, p := range problems {
			if p.Path == "" || p.Rule == "" || p.Message == "" {
				t.Errorf("%+v", p)
			}
		}
	})
}
