package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/PixlHead/patchbay/core/credentials"
	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/sdk"
)

// auth checks who sends a call.
type auth struct {
	reason  string // why a call is refused that accepts returns false for
	early   bool   // it needs no body
	accepts func(body []byte) bool
	filter  *credentials.Filter // takes the secret out of what the caller sent. Nil if there is none
}

// auth reads what the trigger asks for. An error means that nobody can be let in.
func (c *call) auth() (*auth, error) {
	a := c.hook.Trigger.Auth
	switch {
	case a != nil && a.Type == definition.NoAuth:
		return &auth{early: true, accepts: func([]byte) bool { return true }}, nil
	case a != nil && a.Type == definition.Bearer, a != nil && a.Type == definition.HMAC && c.req.Method != http.MethodGet:
	default: // a save refuses this, so it was saved before that or by another build
		return nil, &rejection{reason: cannotStart, detail: "auth: this version of the engine cannot tell who calls. Save the workflow again"}
	}
	var secret sdk.Secret
	var filter *credentials.Filter
	if err := c.database(func(ctx context.Context) (err error) {
		secret, filter, err = c.store.WebhookSecret(ctx, a.Credential)
		return err
	}); err != nil {
		return nil, faultOf(err)
	}
	sent := only(c.req.Header, a.Header)
	if a.Type == definition.Bearer {
		if strings.EqualFold(a.Header, definition.BearerHeader) {
			sent = afterBearer(sent)
		}
		return &auth{reason: badToken, early: true, filter: filter, accepts: func([]byte) bool { return sameToken(sent, secret) }}, nil
	}
	return &auth{reason: badSignature, filter: filter, accepts: func(body []byte) bool { return signed(body, sent, secret) }}, nil
}

// only returns the value of a header, or nothing if the call has several: whoever checks one of
// them could mean another.
func only(h http.Header, name string) string {
	if v := h.Values(name); len(v) == 1 {
		return v[0]
	}
	return ""
}

func afterBearer(value string) string {
	scheme, token, _ := strings.Cut(value, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimLeft(token, " ")
}

// sameToken takes the same time for every token, also for one of another length.
func sameToken(sent string, secret sdk.Secret) bool {
	a, b := sha256.Sum256([]byte(sent)), sha256.Sum256([]byte(secret.Reveal()))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// signed checks the HMAC-SHA256 of the body, in hex, with or without sha256= in front.
func signed(body []byte, signature string, secret sdk.Secret) bool {
	sent, err := hex.DecodeString(strings.TrimPrefix(signature, "sha256="))
	if err != nil {
		return false
	}
	h := hmac.New(sha256.New, []byte(secret.Reveal()))
	h.Write(body)
	return hmac.Equal(sent, h.Sum(nil))
}

func (a *auth) holdsSecret(s string) bool { return a.filter != nil && a.filter.Text(s) != s }
