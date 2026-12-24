package discord_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/nodes/discord"
	"github.com/PixlHead/patchbay/sdk/sdktest"
)

// The path of the made-up webhook. Nothing was ever behind it.
const (
	token = "made-up-token"
	path  = "/api/webhooks/1234567890/" + token
)

// fake starts a server in Discord's place and returns the webhook URL on it. It counts
// the requests, because the node must send a message once at most.
func fake(t *testing.T, answer http.HandlerFunc) (webhook string, requests *atomic.Int32) {
	t.Helper()
	requests = new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		answer(w, r)
	}))
	t.Cleanup(func() {
		server.CloseClientConnections() // or Close waits for a node that ignores its context
		server.Close()
	})
	return server.URL + path, requests
}

// send runs the node. sdktest looks for the whole URL in what comes out. This also looks
// for the token alone, which is enough to use the webhook, and in every cause of the error.
func send(ctx context.Context, t *testing.T, webhook string, params map[string]any) sdktest.Result {
	t.Helper()
	r := sdktest.Run(ctx, t, discord.Module(), "send_message", sdktest.Call{
		Params:      params,
		Credentials: map[string]map[string]string{"webhook": {"url": webhook}},
	})
	seen := string(r.Output) + r.Stdout + r.Stderr + r.Notes
	if r.Err != nil {
		for err := error(r.Err); err != nil; err = errors.Unwrap(err) {
			seen += fmt.Sprintf("\n%v %+v", err, err)
		}
	}
	if strings.Contains(seen, token) {
		t.Error("the token of the webhook came out of the node")
	}
	return r
}

func hello() map[string]any { return map[string]any{"content": "hello"} }

// wantError checks everything that the engine would store.
func wantError(t *testing.T, r sdktest.Result, code, message string, retryable bool) {
	t.Helper()
	if r.Err == nil {
		t.Fatalf("no error, but the output %s", r.Output)
	}
	if r.Err.Code != code || r.Err.Message != message || r.Err.Retryable != retryable {
		t.Errorf("got %+v, want %s, %q, retryable %v", r.Err, code, message, retryable)
	}
}

func TestSuccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]any
		body   string
	}{
		{"content only", map[string]any{"content": "disk <90%> & \"full\"\n"}, `{"content":"disk \u003c90%\u003e \u0026 \"full\"\n"}`},
		{"with a name", map[string]any{"content": "hello", "username": "Ops"}, `{"content":"hello","username":"Ops"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			webhook, requests := fake(t, func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != tc.body {
					t.Errorf("the body is %s, %v", body, err)
				}
				if r.Method != http.MethodPost || r.URL.String() != path+"?wait=true" || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("got %s %s with the type %q", r.Method, r.URL, r.Header.Get("Content-Type"))
				}
				io.WriteString(w, `{"id": "42", "type": 0, "content": "hello"}`)
			})
			r := send(t.Context(), t, webhook, tc.params)
			if r.Err != nil || string(r.Output) != `{"message_id":"42"}` || requests.Load() != 1 {
				t.Errorf("%s, %v after %d requests", r.Output, r.Err, requests.Load())
			}
		})
	}
}

func TestStatus(t *testing.T) {
	for _, tc := range []struct {
		status    int
		code      string
		retryable bool
	}{
		{429, "unavailable", true},
		{500, "unavailable", true},
		{503, "unavailable", true},
		{400, "rejected", false},
		{404, "rejected", false},
		{204, "rejected", false}, // what Discord answers without wait=true
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			webhook, requests := fake(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				if tc.status != 204 {
					io.WriteString(w, `{"id": "42", "message": "`+r.URL.String()+`"}`)
				}
			})
			r := send(t.Context(), t, webhook, hello())
			wantError(t, r, tc.code, fmt.Sprintf("Discord answered with status %d", tc.status), tc.retryable)
			if requests.Load() != 1 {
				t.Errorf("%d requests", requests.Load())
			}
		})
	}
}

// A followed redirect would become a GET, whose answer has an id as well.
func TestRedirect(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			webhook, requests := fake(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == path {
					http.Redirect(w, r, "/elsewhere", status)
					return
				}
				io.WriteString(w, `{"id": "1234567890", "name": "the webhook itself"}`)
			})
			r := send(t.Context(), t, webhook, hello())
			wantError(t, r, "rejected", fmt.Sprintf("Discord answered with status %d", status), false)
			if requests.Load() != 1 {
				t.Errorf("%d requests", requests.Load())
			}
		})
	}
}

func TestUnreadableAnswer(t *testing.T) {
	for name, answer := range map[string]string{
		"empty":         ``,
		"not JSON":      `<html>` + path,
		"wrong type":    `{"id": ["` + path + `"]}`,
		"no id":         `{"url": "` + path + `"}`,
		"cut off":       `{"id": "42`,
		"not an object": `"` + path + `"`,
	} {
		t.Run(name, func(t *testing.T) {
			webhook, _ := fake(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, answer) })
			r := send(t.Context(), t, webhook, hello())
			wantError(t, r, "bad_reply", "Discord accepted the message, but its answer could not be read", false)
		})
	}
}

// raw answers with bytes that net/http would not send, and closes the connection.
// %s stands for the webhook URL.
func raw(t *testing.T, answer string) string {
	t.Helper()
	webhook, _ := fake(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		io.WriteString(conn, strings.ReplaceAll(answer, "%s", "http://"+r.Host+r.URL.String()))
	})
	return webhook
}

// Go quotes what it could not read, and a server can send the URL back.
func TestServerRepeatsTheURL(t *testing.T) {
	const broken = "could not reach Discord: the connection broke, or the answer was not valid HTTP"
	for _, tc := range []struct {
		name, answer, code, message string
		retryable                   bool
	}{
		{"in the status line", "HTTP/1.1 400 %s\r\nContent-Length: 0\r\n\r\n", "rejected", "Discord answered with status 400", false},
		{"in place of HTTP", "%s\r\n\r\n", "unreachable", broken, true},
		{"in a malformed header", "HTTP/1.1 200 OK\r\nX-From: %s\x7f\r\n\r\n", "unreachable", broken, true},
		{"in a Location that is no URL", "HTTP/1.1 301 Moved\r\nLocation: http://[%s\r\nContent-Length: 0\r\n\r\n", "unreachable", broken, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantError(t, send(t.Context(), t, raw(t, tc.answer), hello()), tc.code, tc.message, tc.retryable)
		})
	}
}

func TestNoConnection(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		server := httptest.NewServer(nil)
		address := server.Listener.Addr().String()
		server.Close()
		r := send(t.Context(), t, "http://"+address+path, hello())
		wantError(t, r, "unreachable", "could not reach Discord: dial tcp "+address+": connect: connection refused", true)
		if !errors.Is(r.Err, syscall.ECONNREFUSED) {
			t.Errorf("the cause is lost: %v", r.Err)
		}
	})
	t.Run("closed without an answer", func(t *testing.T) {
		r := send(t.Context(), t, raw(t, ""), hello())
		wantError(t, r, "unreachable", "could not reach Discord: the connection broke, or the answer was not valid HTTP", true)
	})
	t.Run("unknown certificate", func(t *testing.T) {
		server := httptest.NewTLSServer(http.NotFoundHandler())
		t.Cleanup(server.Close)
		r := send(t.Context(), t, server.URL+path, hello())
		wantError(t, r, "unreachable", "could not reach Discord: tls: failed to verify certificate: x509: certificate signed by unknown authority", true)
	})
}

func TestBadURL(t *testing.T) {
	for name, webhook := range map[string]string{
		"not a URL":         "http://[" + path,
		"a control char":    "https://discord.invalid" + path + "\n",
		"a bad escape":      "https://discord.invalid" + path + "%zz",
		"no scheme":         "discord.invalid" + path,
		"another scheme":    "ftp://discord.invalid" + path,
		"no host":           "https://" + path,
		"the token alone":   token,
		"a token as scheme": token + ":" + path,
	} {
		t.Run(name, func(t *testing.T) {
			wantError(t, send(t.Context(), t, webhook, hello()), "bad_webhook", "the stored webhook URL is not valid", false)
		})
	}
}

// The server cancels the call while the node waits for it, and then never answers.
func TestCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	webhook, _ := fake(t, func(_ http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // or the server does not notice that the node hangs up
		cancel()
		<-r.Context().Done()
	})
	start := time.Now()
	r := send(ctx, t, webhook, hello())
	wantError(t, r, "unreachable", "could not reach Discord: context canceled", true)
	if !errors.Is(r.Err, context.Canceled) || time.Since(start) > 5*time.Second {
		t.Errorf("%v after %v", r.Err, time.Since(start))
	}
}

func TestTimeLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	webhook, _ := fake(t, func(_ http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	r := send(ctx, t, webhook, hello())
	wantError(t, r, "unreachable", "could not reach Discord: context deadline exceeded", true)
}
