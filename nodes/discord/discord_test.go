package discord_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/nodes/discord"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/PixlHead/patchbay/sdk/sdktest"
)

// The path of a webhook URL, with a made-up token. The token alone is enough to post.
const (
	token = "not-a-real-token"
	path  = "/api/webhooks/123/" + token
)

// send runs the node. sdktest looks for the whole URL in what comes back, and this also
// looks for the token, because an error can quote a part of the URL.
func send(ctx context.Context, t *testing.T, webhook string, params map[string]any) sdktest.Result {
	t.Helper()
	r := sdktest.Run(ctx, t, discord.Module(), "send_message", sdktest.Call{
		Params:      params,
		Credentials: map[string]map[string]string{"webhook": {"url": webhook}},
	})
	message := ""
	if r.Err != nil {
		message = r.Err.Message
	}
	if strings.Contains(message+string(r.Output)+r.Stdout+r.Stderr+r.Notes, token) {
		t.Error("the token of the webhook came out of the node")
	}
	return r
}

// serve starts a fake Discord and returns the webhook's URL on it.
func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL + path
}

func wantError(t *testing.T, r sdktest.Result, code string, retryable bool, message string) {
	t.Helper()
	if r.Err == nil {
		t.Fatalf("no error, and the output %s", r.Output)
	}
	if r.Err.Code != code || r.Err.Retryable != retryable || !strings.Contains(r.Err.Message, message) {
		t.Errorf("got %+v, want the code %s, retryable %v and %q", *r.Err, code, retryable, message)
	}
}

var hello = map[string]any{"content": "hello"}

func TestSuccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]any
		body   string
	}{
		{"content only", map[string]any{"content": "Disk <90%> & \"full\" ✓"}, `{"content":"Disk \u003c90%\u003e \u0026 \"full\" ✓"}`},
		{"with a name", map[string]any{"content": "hello", "username": "Patchbay"}, `{"content":"hello","username":"Patchbay"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			webhook := serve(t, func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				requests = append(requests, r.Method+" "+r.URL.String()+" "+r.Header.Get("Content-Type")+" "+string(body))
				io.WriteString(w, `{"id":"1122334455667788990","type":0,"content":"hello"}`)
			})
			r := send(t.Context(), t, webhook, tc.params)
			if r.Err != nil || string(r.Output) != `{"message_id":"1122334455667788990"}` {
				t.Errorf("%s, %v", r.Output, r.Err)
			}
			if want := "POST " + path + "?wait=true application/json " + tc.body; len(requests) != 1 || requests[0] != want {
				t.Errorf("the server got %q, want one request %q", requests, want)
			}
		})
	}
}

// A ping can quote a message that somebody else wrote, so its mentions are switched off.
func TestPing(t *testing.T) {
	answer, body := http.StatusOK, ""
	webhook := serve(t, func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		body = r.Method + " " + r.URL.String() + " " + string(b)
		w.WriteHeader(answer)
		io.WriteString(w, `{"id":"1"}`)
	})
	var secret sdk.Secret
	if err := secret.UnmarshalText([]byte(webhook)); err != nil {
		t.Fatal(err)
	}
	if err := discord.Ping(t.Context(), secret, "hello @everyone"); err != nil {
		t.Error(err)
	}
	if want := "POST " + path + `?wait=true {"content":"hello @everyone","allowed_mentions":{"parse":[]}}`; body != want {
		t.Errorf("the server got %s, want %s", body, want)
	}
	answer = http.StatusNotFound
	if err := discord.Ping(t.Context(), secret, "hello"); err == nil || err.Error() != "Discord answered 404 Not Found" {
		t.Errorf("error %v", err)
	}
	if err := discord.Ping(t.Context(), sdk.Secret{}, "hello"); err == nil || err.Error() != "the stored webhook URL is not valid" {
		t.Errorf("error %v", err)
	}
}

func TestRefused(t *testing.T) {
	for _, tc := range []struct {
		status    int
		code      string
		retryable bool
		message   string
	}{
		{429, "unavailable", true, "Discord answered 429 Too Many Requests"},
		{500, "unavailable", true, "Discord answered 500 Internal Server Error"},
		{503, "unavailable", true, "Discord answered 503 Service Unavailable"},
		{404, "rejected", false, "Discord answered 404 Not Found"},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			requests := 0
			webhook := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				requests++
				w.WriteHeader(tc.status)
				io.WriteString(w, `{"message":"no","code":10015}`)
			})
			wantError(t, send(t.Context(), t, webhook, hello), tc.code, tc.retryable, tc.message)
			if requests != 1 {
				t.Errorf("the node made %d requests: trying again is up to the engine", requests)
			}
		})
	}
}

// A redirect is refused. Following it would send the webhook's URL to the new address,
// as the Referer, and a 301 would post nothing and still look like a success. A
// Location that cannot be read would put the URL in the error.
func TestRedirect(t *testing.T) {
	for _, tc := range []struct{ name, location string }{
		{"readable", "/elsewhere"},
		{"unreadable", path + "%zz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			webhook := serve(t, func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				if r.URL.Path == path {
					w.Header().Set("Location", tc.location)
					w.WriteHeader(http.StatusMovedPermanently)
					return
				}
				io.WriteString(w, `{"id":"123"}`)
			})
			wantError(t, send(t.Context(), t, webhook, hello), "rejected", false, "Discord answered 301 Moved Permanently")
			if len(requests) != 1 {
				t.Errorf("the server got %q, want only the first", requests)
			}
		})
	}
}

// The message may have been posted, so none of these is retryable.
func TestUnreadableAnswer(t *testing.T) {
	for _, tc := range []struct{ name, answer string }{
		{"not JSON", "<html>hello</html>"},
		{"empty", ""},
		{"cut off", `{"id":"11223`},
		{"an id of the wrong type", `{"id":123}`},
		{"no id", `{}`},
		{"an empty id", `{"id":""}`},
		{"null", `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			webhook := serve(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, tc.answer) })
			wantError(t, send(t.Context(), t, webhook, hello), "bad_reply", false, "Discord's answer")
		})
	}
}

// The webhook's own query is kept, and wait is always true.
func TestQuery(t *testing.T) {
	for own, want := range map[string]string{
		"":                        "wait=true",
		"?":                       "wait=true",
		"?thread_id=5":            "thread_id=5&wait=true",
		"?wait=false&thread_id=5": "thread_id=5&wait=true",
	} {
		t.Run(own, func(t *testing.T) {
			var got string
			webhook := serve(t, func(w http.ResponseWriter, r *http.Request) {
				got = r.URL.RawQuery
				io.WriteString(w, `{"id":"123"}`)
			})
			if r := send(t.Context(), t, webhook+own, hello); r.Err != nil || got != want {
				t.Errorf("the server got the query %q, want %q, error %v", got, want, r.Err)
			}
		})
	}
}

func TestNoConnection(t *testing.T) {
	s := httptest.NewServer(http.NotFoundHandler())
	// Nothing listens on its port once it is closed.
	s.Close()
	for _, scheme := range []string{"http:", "https:"} { // Discord's own URLs have https
		webhook := scheme + strings.TrimPrefix(s.URL, "http:") + path
		wantError(t, send(t.Context(), t, webhook, hello), "unreachable", true, "could not reach Discord: ")
	}

	webhook := serve(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	wantError(t, send(t.Context(), t, webhook, hello), "unreachable", true, "could not reach Discord: ")
}

// The hosts cannot exist, so that a node that wrongly sends reaches nobody.
func TestBadURL(t *testing.T) {
	for _, tc := range []struct{ name, webhook string }{
		{"a space in the host", "https://discord .invalid" + path},
		{"a line break", "https://discord.invalid" + path + "\n"},
		{"a bad port", "https://discord.invalid:port" + path},
		{"a bad query", "https://discord.invalid" + path + "?thread_id=%zz"},
		// Go accepts these as URLs, but no request can go to them.
		{"no scheme", "discord.invalid" + path},
		{"another scheme", "ftp://discord.invalid" + path},
		{"no host", "https://" + path},
		{"only a port", "https://:443" + path},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantError(t, send(t.Context(), t, tc.webhook, hello), "bad_webhook", false, "the stored webhook URL is not valid")
		})
	}
}

// The server never finishes its answer, so the node returns only because of the cancel.
func TestCancelled(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		retryable  bool
		headers    bool // whether the server gets as far as sending these
	}{
		{"before the answer", "unreachable", true, false},
		{"during the answer", "bad_reply", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			webhook := serve(t, func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body) // the server notices a lost client only after this
				if tc.headers {
					io.WriteString(w, `{"id":`)
					w.(http.Flusher).Flush()
				}
				time.AfterFunc(50*time.Millisecond, cancel)
				select {
				case <-r.Context().Done():
				case <-t.Context().Done(): // the node ignored the cancel, and the test has failed
				}
			})
			start := time.Now()
			r := send(ctx, t, webhook, hello)
			wantError(t, r, tc.code, tc.retryable, "context canceled")
			if !errors.Is(r.Err, context.Canceled) {
				t.Errorf("the cause is lost: %v", r.Err)
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("the node took %v", took)
			}
		})
	}
}
