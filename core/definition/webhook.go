package definition

import (
	"regexp"
	"strings"
)

// headerForm is what the name of a header can be. A call can never have any other.
var headerForm = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")

// checkWebhook checks what would refuse every call, or let in too many.
func (c *checker) checkWebhook(path string, t Trigger) {
	if t.Auth.Type == HMAC && t.Method == "GET" {
		c.add(path, "auth.type", RuleWebhook, "%s cannot be used with GET: there is no body to sign, so anyone could change the query", HMAC)
	}
	header := func(field, name string) {
		if name != "" && !headerForm.MatchString(name) {
			c.add(path, field, RuleWebhook, "%q cannot be the name of a header", name)
		}
	}
	header("auth.header", t.Auth.Header)
	header("dedupe_header", t.DedupeHeader)
	if t.Auth.Type == Bearer && strings.EqualFold(t.DedupeHeader, t.Auth.Header) {
		c.add(path, "dedupe_header", RuleWebhook, "%s holds the token, which would be stored as the delivery id", t.DedupeHeader)
	}
}
