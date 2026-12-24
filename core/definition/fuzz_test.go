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
	f.Add(flow(wait("a")+`, {"id": "b", "type": "wait", "until": "2027-01-31T09:00:00Z"}`,
		`"input": {"type": "object", "properties": {"x": {"$ref": "#/$defs/y"}}, "$defs": {"y": {"pattern": "^a"}}},`,
		`"triggers": [{"id": "t", "type": "schedule", "cron": "*/5,7 1-2 29 feb sun-6/2", "timezone": "Europe/Berlin"}],`))
	f.Add(flow(`{"id": "a", "type": "node", "node": "test.get", "ui": {"x": 1}, "with": {"options": {"ui": [1e21, 1.0, -0, 0.1e-7, 12345678901234567890.5]}}}`))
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
			// What is saved gives the same hash when it is saved again.
			first, err := Store([]byte(doc))
			if err != nil {
				t.Fatal(err)
			}
			again, err := Store(first.Definition)
			if err != nil || again.SHA256 != first.SHA256 || again.Layout != nil {
				t.Errorf("%s became %s, error %v", first.Definition, again.Definition, err)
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
