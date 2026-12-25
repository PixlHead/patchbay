package ssh_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	node "github.com/PixlHead/patchbay/nodes/ssh"
	"github.com/PixlHead/patchbay/sdk/sdktest"
)

const limit = 256 << 10 // of each stream

type output struct {
	ExitCode  int    `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

func call(s *server, command string, credential map[string]string) sdktest.Call {
	return sdktest.Call{
		Params:      map[string]any{"host": s.host, "port": s.port, "user": "ops", "command": command},
		Credentials: map[string]map[string]string{"key": credential},
	}
}

func exec(ctx context.Context, t *testing.T, c sdktest.Call) sdktest.Result {
	t.Helper()
	return sdktest.Run(ctx, t, node.Module(), "exec", c)
}

// ready starts a server that is in known_hosts and allows the login, and returns a call
// that works.
func ready(t *testing.T, run func(*process)) (*server, sdktest.Call) {
	t.Helper()
	me, key := newLogin(t, ""), newKey(t)
	s := start(t, options{hostKeys: []ssh.Signer{key}, allow: me.public, run: run})
	return s, call(s, "df -P /", map[string]string{"private_key": me.pem, "known_hosts": s.known(key.PublicKey())})
}

func succeeded(t *testing.T, r sdktest.Result) output {
	t.Helper()
	if r.Err != nil {
		t.Fatalf("%s: %v", r.Err.Code, r.Err)
	}
	var o output
	if err := json.Unmarshal(r.Output, &o); err != nil {
		t.Fatal(err)
	}
	return o
}

func failed(t *testing.T, r sdktest.Result, code string, retryable bool, message string) {
	t.Helper()
	if r.Err == nil {
		t.Fatalf("no error, but the output %.200s", r.Output)
	}
	if r.Err.Code != code || r.Err.Retryable != retryable || !strings.Contains(r.Err.Message, message) {
		t.Errorf("got %s, retryable %v: %s", r.Err.Code, r.Err.Retryable, r.Err.Message)
	}
}

func TestExec(t *testing.T) {
	_, c := ready(t, func(p *process) {
		in, _ := io.ReadAll(p) // ends at once, because the node sends no input
		fmt.Fprintf(p, "%s ran %s with %d bytes\n", p.User, p.Command, len(in))
		fmt.Fprint(p.Stderr(), "a warning\n")
		p.exit(0)
	})
	r := exec(t.Context(), t, c)
	succeeded(t, r)
	if want := `{"exit_code":0,"stdout":"ops ran df -P / with 0 bytes\n","stderr":"a warning\n","truncated":false}`; string(r.Output) != want {
		t.Errorf("the output is %s", r.Output)
	}
	if r.Stdout != "ops ran df -P / with 0 bytes\n" || r.Stderr != "a warning\n" || r.Notes != "" {
		t.Errorf("the log has %q, %q and %q", r.Stdout, r.Stderr, r.Notes)
	}
}

// A command that fails is a result, not an error.
func TestExitCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(*process)
		code int
		note string
	}{
		{"failure", func(p *process) { p.exit(3) }, 3, ""},
		{"highest", func(p *process) { p.exit(255) }, 255, ""},
		{"signal", func(p *process) { p.killed("KILL") }, 137, "the command was ended by the signal KILL\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := ready(t, func(p *process) {
				fmt.Fprint(p, "partial")
				tc.end(p)
			})
			r := exec(t.Context(), t, c)
			if o := succeeded(t, r); o != (output{ExitCode: tc.code, Stdout: "partial"}) || r.Notes != tc.note {
				t.Errorf("%+v, and the note %q", o, r.Notes)
			}
		})
	}
}

func TestHostKeys(t *testing.T) {
	ed, other := newKey(t), newKey(t)
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ec := signer(t, private)
	long, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rs := signer(t, long)
	authority := newKey(t)
	// certified is the server's ECDSA key, signed by an authority with an Ed25519 key.
	certified := func(host string) ssh.Signer {
		cert := &ssh.Certificate{Key: ec.PublicKey(), CertType: ssh.HostCert, ValidPrincipals: []string{host}, ValidBefore: ssh.CertTimeInfinity}
		if err := cert.SignCert(rand.Reader, authority); err != nil {
			t.Fatal(err)
		}
		s, err := ssh.NewCertSigner(cert, ec)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	line := func(key ssh.PublicKey) func(*server) string {
		return func(s *server) string { return s.known(key) }
	}

	for _, tc := range []struct {
		name    string
		server  []ssh.Signer
		known   func(*server) string
		code    string // empty when the server is accepted
		message string
	}{
		{"listed", []ssh.Signer{ed}, line(ed.PublicKey()), "", ""},
		{"one of two keys", []ssh.Signer{ec, ed}, line(ed.PublicKey()), "", ""},
		{"the other of two keys", []ssh.Signer{ec, ed}, line(ec.PublicKey()), "", ""},
		{"RSA", []ssh.Signer{ec, rs}, line(rs.PublicKey()), "", ""},
		{"after comments and a bad line", []ssh.Signer{ed}, func(s *server) string {
			return "# servers\r\n\r\nnonsense\r\n" + strings.TrimSpace(s.known(ed.PublicKey())) + " a comment\r\n"
		}, "", ""},
		{"hashed name", []ssh.Signer{ed}, func(s *server) string {
			_, key, _ := strings.Cut(s.known(ed.PublicKey()), " ")
			return knownhosts.HashHostname(knownhosts.Normalize(s.addr())) + " " + key
		}, "", ""},
		{"authority", []ssh.Signer{certified("127.0.0.1")}, func(s *server) string {
			return "@cert-authority " + s.known(authority.PublicKey())
		}, "", ""},

		{"not listed", []ssh.Signer{ed}, func(*server) string {
			return knownhosts.Line([]string{"other.internal"}, ed.PublicKey())
		}, "unknown_host", "known_hosts has no key for [127.0.0.1]:"},
		{"listed with another port", []ssh.Signer{ed}, func(*server) string {
			return knownhosts.Line([]string{"127.0.0.1"}, ed.PublicKey())
		}, "unknown_host", "known_hosts has no key for [127.0.0.1]:"},
		{"empty", []ssh.Signer{ed}, func(*server) string { return "# nothing yet\n" }, "unknown_host", ""},
		{"unreadable", []ssh.Signer{ed}, func(*server) string { return "nonsense" }, "bad_known_hosts", "the stored known_hosts cannot be read"},
		{"another key", []ssh.Signer{other}, line(ed.PublicKey()), "host_key_mismatch", ssh.FingerprintSHA256(other.PublicKey())},
		{"another kind of key", []ssh.Signer{ec}, line(ed.PublicKey()), "host_key_mismatch", "no key of a type that known_hosts lists"},
		{"revoked", []ssh.Signer{ed}, func(s *server) string {
			return s.known(ed.PublicKey()) + "@revoked " + s.known(ed.PublicKey())
		}, "host_key_mismatch", "revoked"},
		{"signed for another host", []ssh.Signer{certified("other.internal")}, func(s *server) string {
			return "@cert-authority " + s.known(authority.PublicKey())
		}, "host_key_mismatch", ""},
		{"signed by another authority", []ssh.Signer{certified("127.0.0.1")}, func(s *server) string {
			return "@cert-authority " + s.known(other.PublicKey())
		}, "host_key_mismatch", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			me := newLogin(t, "")
			s := start(t, options{hostKeys: tc.server, allow: me.public, run: func(p *process) { p.exit(0) }})
			r := exec(t.Context(), t, call(s, "true", map[string]string{"private_key": me.pem, "known_hosts": tc.known(s)}))
			if tc.code == "" {
				succeeded(t, r)
				return
			}
			failed(t, r, tc.code, false, tc.message)
			if n := s.logins.Load(); n != 0 {
				t.Errorf("the node tried to log in %d times", n)
			}
			if n := s.connections.Load(); tc.code != "host_key_mismatch" && n != 0 {
				t.Errorf("the node connected %d times", n)
			}
		})
	}
}

// known_hosts goes through a temporary file, which must not stay behind.
func TestNoFileIsLeft(t *testing.T) {
	folder := t.TempDir()
	t.Setenv("TMPDIR", folder)
	s, c := ready(t, func(p *process) { p.exit(0) })
	succeeded(t, exec(t.Context(), t, c))
	c.Credentials["key"]["known_hosts"] = "nonsense"
	failed(t, exec(t.Context(), t, c), "bad_known_hosts", false, "")
	if left, err := os.ReadDir(folder); err != nil || len(left) != 0 {
		t.Errorf("left behind: %v, %v", left, err)
	}
	t.Setenv("TMPDIR", folder+"/missing")
	c.Credentials["key"]["known_hosts"] = s.known(newKey(t).PublicKey())
	failed(t, exec(t.Context(), t, c), "no_temp_file", false, "temporary file")
}

func TestTruncated(t *testing.T) {
	for _, tc := range []struct {
		name           string
		stdout, stderr int
		truncated      bool
	}{
		{"at the limit", limit, limit, false},
		{"stdout over it", limit + 1, 5, true},
		{"stderr over it", 5, limit + 1, true},
		{"both far over it", 3 << 20, 3 << 20, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No two places look the same, so that a gap would show.
			text := func(n int) string {
				var b strings.Builder
				for b.Len() < n {
					fmt.Fprintf(&b, "%d\n", b.Len())
				}
				return b.String()[:n]
			}
			stdout, stderr := text(tc.stdout), text(tc.stderr)
			_, c := ready(t, func(p *process) {
				var both sync.WaitGroup
				both.Go(func() { io.WriteString(p, stdout) })
				both.Go(func() { io.WriteString(p.Stderr(), stderr) })
				both.Wait()
				p.exit(4) // only reached when all of it was read
			})
			r := exec(t.Context(), t, c)
			o := succeeded(t, r)
			if o.Stdout != stdout[:min(limit, tc.stdout)] || o.Stderr != stderr[:min(limit, tc.stderr)] {
				t.Errorf("kept %d and %d bytes, or the wrong ones", len(o.Stdout), len(o.Stderr))
			}
			if o.Truncated != tc.truncated || o.ExitCode != 4 {
				t.Errorf("truncated is %v and the exit code %d", o.Truncated, o.ExitCode)
			}
			if r.Stdout != stdout || r.Stderr != stderr {
				t.Errorf("the log has %d and %d bytes, or the wrong ones", len(r.Stdout), len(r.Stderr))
			}
		})
	}
}

// What JSON has to escape makes the output much longer. It still has to fit.
func TestBinaryOutput(t *testing.T) {
	for _, b := range []byte{0x00, 0xff} {
		_, c := ready(t, func(p *process) {
			p.Write(bytes.Repeat([]byte{b}, limit))
			p.Stderr().Write(bytes.Repeat([]byte{b}, limit))
			p.exit(0)
		})
		o := succeeded(t, exec(t.Context(), t, c))
		if n := len([]rune(o.Stdout)); n != limit || o.Truncated {
			t.Errorf("%#x: %d characters, truncated %v", b, n, o.Truncated)
		}
	}
}

func TestPrivateKeys(t *testing.T) {
	const passphrase = "correct horse"
	open, locked := newLogin(t, ""), newLogin(t, passphrase)
	host := newKey(t)
	for _, tc := range []struct {
		name            string
		allow           ssh.PublicKey
		pem, passphrase string
		code, message   string
	}{
		{"with its passphrase", locked.public, locked.pem, passphrase, "", ""},
		{"with a passphrase it does not need", open.public, open.pem, passphrase, "", ""},
		{"without its passphrase", locked.public, locked.pem, "", "bad_key", "needs a passphrase"},
		{"with a wrong passphrase", locked.public, locked.pem, "wrong horse", "bad_key", "does not open the private key"},
		{"unreadable", open.public, "not a private key", "", "bad_key", "cannot be read"},
		{"not allowed", locked.public, open.pem, "", "auth_failed", "did not accept the user and key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := start(t, options{hostKeys: []ssh.Signer{host}, allow: tc.allow, run: func(p *process) { p.exit(0) }})
			r := exec(t.Context(), t, call(s, "true", map[string]string{
				"private_key": tc.pem, "passphrase": tc.passphrase, "known_hosts": s.known(host.PublicKey()),
			}))
			if tc.code == "" {
				succeeded(t, r)
				return
			}
			failed(t, r, tc.code, false, tc.message)
		})
	}
}

func TestConnectionErrors(t *testing.T) {
	t.Run("refused command", func(t *testing.T) {
		_, c := ready(t, nil)
		failed(t, exec(t.Context(), t, c), "rejected", false, "refused to run the command")
	})
	t.Run("lost while the command runs", func(t *testing.T) {
		_, c := ready(t, func(p *process) {
			fmt.Fprint(p, "so far")
			p.conn.Close()
		})
		r := exec(t.Context(), t, c)
		failed(t, r, "connection_lost", true, "ended early")
	})
	t.Run("no exit code", func(t *testing.T) {
		_, c := ready(t, func(*process) {})
		failed(t, exec(t.Context(), t, c), "connection_lost", true, "ended early")
	})

	// other makes a call to something that is no SSH server.
	other := func(t *testing.T, handle func(net.Conn)) (*server, sdktest.Call) {
		s := &server{}
		s.listen(t, handle)
		return s, call(s, "true", map[string]string{"private_key": newLogin(t, "").pem, "known_hosts": s.known(newKey(t).PublicKey())})
	}
	t.Run("closed at once", func(t *testing.T) {
		_, c := other(t, func(net.Conn) {})
		failed(t, exec(t.Context(), t, c), "connection_lost", true, "ended early")
	})
	t.Run("not an SSH server", func(t *testing.T) {
		_, c := other(t, func(conn net.Conn) {
			fmt.Fprint(conn, strings.Repeat("HTTP/1.1 400 Bad Request\r\n", 5000))
			io.Copy(io.Discard, conn)
		})
		failed(t, exec(t.Context(), t, c), "handshake_failed", false, "could not agree")
	})
	t.Run("nobody listens", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		s := &server{host: "127.0.0.1", port: l.Addr().(*net.TCPAddr).Port}
		l.Close()
		c := call(s, "true", map[string]string{"private_key": newLogin(t, "").pem, "known_hosts": s.known(newKey(t).PublicKey())})
		failed(t, exec(t.Context(), t, c), "unreachable", true, "could not connect")
	})
	t.Run("bad hosts", func(t *testing.T) {
		for _, host := range []string{"", "a]b"} {
			c := sdktest.Call{
				Params: map[string]any{"host": host, "user": "ops", "command": "true"},
				Credentials: map[string]map[string]string{"key": {
					"private_key": newLogin(t, "").pem, "known_hosts": knownhosts.Line([]string{"*"}, newKey(t).PublicKey()),
				}},
			}
			failed(t, exec(t.Context(), t, c), "bad_host", false, "")
		}
	})
}

// ended checks that the node gave up because of its context, and soon.
func ended(t *testing.T, r sdktest.Result, cause error, since time.Time) {
	t.Helper()
	if r.Err == nil || !errors.Is(r.Err, cause) {
		t.Errorf("the output %s and the error %v", r.Output, r.Err)
	}
	if took := time.Since(since); took > 5*time.Second {
		t.Errorf("it took %v", took)
	}
}

func TestContextEnds(t *testing.T) {
	t.Run("while the command runs", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var end time.Time
		signals := make(chan string, 10)
		_, c := ready(t, func(p *process) {
			end = time.Now()
			cancel()
			for s := range p.Signals { // until the connection is closed
				signals <- s
			}
			close(signals)
		})
		ended(t, exec(ctx, t, c), context.Canceled, end)
		if s := <-signals; s != "TERM" {
			t.Errorf("the command was sent the signal %q", s)
		}
	})
	t.Run("and the command obeys the signal", func(t *testing.T) {
		// Its exit code must not pass for a result.
		ctx, cancel := context.WithCancel(t.Context())
		_, c := ready(t, func(p *process) {
			cancel()
			<-p.Signals
			p.exit(0)
		})
		ended(t, exec(ctx, t, c), context.Canceled, time.Now())
	})
	t.Run("while output pours in", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		_, c := ready(t, func(p *process) {
			for {
				if _, err := p.Write(make([]byte, 32<<10)); err != nil {
					return
				}
			}
		})
		ended(t, exec(ctx, t, c), context.DeadlineExceeded, time.Now())
	})
	t.Run("in the handshake", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		s := &server{}
		s.listen(t, func(conn net.Conn) {
			conn.Read(make([]byte, 1)) // the node has connected and begun
			cancel()
			io.Copy(io.Discard, conn) // never answers
		})
		c := call(s, "true", map[string]string{"private_key": newLogin(t, "").pem, "known_hosts": s.known(newKey(t).PublicKey())})
		ended(t, exec(ctx, t, c), context.Canceled, time.Now())
	})
	t.Run("before the start", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		s, c := ready(t, func(p *process) { p.exit(0) })
		ended(t, exec(ctx, t, c), context.Canceled, time.Now())
		if n := s.logins.Load(); n != 0 {
			t.Errorf("the node logged in %d times", n)
		}
	})
}

// One node serves many steps at once.
func TestConcurrent(t *testing.T) {
	s, c := ready(t, func(p *process) {
		fmt.Fprint(p, p.Command)
		p.exit(0)
	})
	var all sync.WaitGroup
	for i := range 20 {
		all.Go(func() {
			command := fmt.Sprintf("echo %d", i)
			r := exec(t.Context(), t, call(s, command, c.Credentials["key"]))
			if want := fmt.Sprintf(`{"exit_code":0,"stdout":%q,"stderr":"","truncated":false}`, command); r.Err != nil || string(r.Output) != want {
				t.Errorf("%s: %s, %v", command, r.Output, r.Err)
			}
		})
	}
	all.Wait()
}
