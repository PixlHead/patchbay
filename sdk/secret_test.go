package sdk_test

import (
	"bytes"
	cryptorand "crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/sdk"
)

// rand makes a value that is in no file.
func rand() string { return cryptorand.Text() }

func TestSecretNeverShows(t *testing.T) {
	value := rand()
	var s sdk.Secret
	if err := json.Unmarshal([]byte(`"`+value+`"`), &s); err != nil {
		t.Fatal(err)
	}
	if s.Reveal() != value {
		t.Fatal("Reveal returns another value")
	}
	type inner struct {
		Open   sdk.Secret `json:"open"`
		closed sdk.Secret
	}
	holder := inner{s, s}

	shown := map[string]string{"String": s.String(), "Fail": sdk.Fail("x", "%v", s).Error()}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%T", "%20.3s"} {
		shown[verb] = fmt.Sprintf(verb, s)
		shown[verb+" of a pointer"] = fmt.Sprintf(verb, &s)
		shown[verb+" of a struct"] = fmt.Sprintf(verb, holder)
		shown[verb+" of a pointer to a struct"] = fmt.Sprintf(verb, &holder)
		shown[verb+" of a list"] = fmt.Sprintf(verb, []any{s, holder})
	}
	b1, err1 := json.Marshal(holder)
	b2, err2 := jsonv2.Marshal(holder)
	if err := errors.Join(err1, err2); err != nil || string(b1) != `{"open":"[secret]"}` {
		t.Errorf("as JSON: %s, %v", b1, err)
	}
	shown["JSON"], shown["JSON v2"] = string(b1), string(b2)
	var logged bytes.Buffer
	slog.New(slog.NewTextHandler(&logged, nil)).Info("x", "s", s, "holder", holder)
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "s", s, "holder", holder)
	shown["slog"] = logged.String()

	for how, text := range shown {
		if strings.Contains(text, value) || strings.Contains(strings.ToLower(text), fmt.Sprintf("%x", value)) {
			t.Errorf("%s shows the value", how)
		}
	}
	if got := fmt.Sprintf("%v %q %x", s, s, s); got != "[secret] [secret] [secret]" {
		t.Errorf("printed as %s", got)
	}
	if (sdk.Secret{}).Reveal() != "" {
		t.Error("the zero value is not empty")
	}
}

func TestSecretIsText(t *testing.T) {
	var s sdk.Secret
	if err := json.Unmarshal([]byte(`12`), &s); err == nil {
		t.Error("a number was accepted")
	}
}
