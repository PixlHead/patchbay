package sdk

import (
	"fmt"
	"io"
	"reflect"
)

const hidden = "[secret]"

var secretType = reflect.TypeFor[Secret]()

// Secret is one value of a credential. Printing it, logging it or writing it as JSON
// gives "[secret]". The zero value is a field that the credential does not have.
//
// It is still on its author to keep the value out of messages: once revealed it is an
// ordinary string, and an error from another package may quote it.
type Secret struct {
	// A function, because package fmt prints what an unexported field holds without
	// asking its type, and of a function it can only print the address.
	reveal func() string
}

// Reveal returns the value.
func (s Secret) Reveal() string {
	if s.reveal == nil {
		return ""
	}
	return s.reveal()
}

// Format writes [secret] for every verb of package fmt.
func (Secret) Format(f fmt.State, _ rune) { io.WriteString(f, hidden) }

// String returns [secret].
func (Secret) String() string { return hidden }

// MarshalText returns [secret]. JSON and the handlers of log/slog use it.
func (Secret) MarshalText() ([]byte, error) { return []byte(hidden), nil }

// UnmarshalText sets the value.
func (s *Secret) UnmarshalText(b []byte) error {
	value := string(b)
	s.reveal = func() string { return value }
	return nil
}
