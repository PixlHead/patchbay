package ssh_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// server is a real SSH server on this machine that runs a Go function for each command.
type server struct {
	host string
	port int

	connections atomic.Int32 // that reached the server
	logins      atomic.Int32 // that got as far as asking for a login
	open        sync.WaitGroup
}

// options are what a test can change. The zero value works.
type options struct {
	hostKeys []ssh.Signer // one new Ed25519 key when empty
	allow    ssh.PublicKey
	run      func(*process)
}

// process is one command on the server.
type process struct {
	ssh.Channel
	User, Command string
	Signals       chan string // closed when the client is gone
	conn          net.Conn
}

func (p *process) exit(code uint32) {
	p.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{code}))
}

func (p *process) killed(signal string) {
	p.SendRequest("exit-signal", false, ssh.Marshal(struct {
		Signal         string
		Core           bool
		Message, Order string
	}{Signal: signal}))
}

func newKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return signer(t, private)
}

func signer(t *testing.T, private any) ssh.Signer {
	t.Helper()
	s, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// login is a user's key: what the server allows, and what the credential holds.
type login struct {
	public ssh.PublicKey
	pem    string
}

func newLogin(t *testing.T, passphrase string) login {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var block *pem.Block
	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(private, "")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(private, "", []byte(passphrase))
	}
	if err != nil {
		t.Fatal(err)
	}
	return login{signer(t, private).PublicKey(), string(pem.EncodeToMemory(block))}
}

func start(t *testing.T, o options) *server {
	t.Helper()
	if len(o.hostKeys) == 0 {
		o.hostKeys = []ssh.Signer{newKey(t)}
	}
	s := &server{}
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			s.logins.Add(1)
			if o.allow == nil || string(key.Marshal()) != string(o.allow.Marshal()) {
				return nil, errors.New("not allowed")
			}
			return nil, nil
		},
	}
	for _, key := range o.hostKeys {
		config.AddHostKey(key)
	}
	s.listen(t, func(conn net.Conn) { s.serve(conn, config, o.run) })
	return s
}

// listen hands each connection to a function. The test waits for all of them at its end,
// so a connection that the node leaves open makes it hang.
func (s *server) listen(t *testing.T, handle func(net.Conn)) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().(*net.TCPAddr)
	s.host, s.port = addr.IP.String(), addr.Port
	s.open.Go(func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			s.connections.Add(1)
			s.open.Go(func() {
				defer conn.Close()
				handle(conn)
			})
		}
	})
	t.Cleanup(func() {
		l.Close()
		s.open.Wait()
	})
}

func (s *server) serve(conn net.Conn, config *ssh.ServerConfig, run func(*process)) {
	c, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for offered := range channels {
		channel, requests, err := offered.Accept()
		if err != nil {
			return
		}
		p := &process{Channel: channel, User: c.User(), Signals: make(chan string, 10), conn: conn}
		s.open.Go(func() {
			defer close(p.Signals)
			for r := range requests {
				var text struct{ Value string }
				switch r.Type {
				case "exec":
					ssh.Unmarshal(r.Payload, &text)
					if run == nil {
						r.Reply(false, nil)
						continue
					}
					p.Command = text.Value
					r.Reply(true, nil)
					s.open.Go(func() {
						defer channel.Close()
						run(p)
					})
				case "signal":
					ssh.Unmarshal(r.Payload, &text)
					p.Signals <- text.Value
				}
			}
		})
	}
}

func (s *server) addr() string { return net.JoinHostPort(s.host, strconv.Itoa(s.port)) }

// known is the line of known_hosts that lists a key for this server.
func (s *server) known(key ssh.PublicKey) string {
	return knownhosts.Line([]string{s.addr()}, key) + "\n"
}
