// Package ssh provides the ssh.exec node.
package ssh

import (
	"context"
	_ "embed"
	"errors"
	"io"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/PixlHead/patchbay/sdk"
)

//go:embed manifest.json
var manifest []byte

// Module returns the nodes of this package.
func Module() sdk.Module {
	return sdk.Module{
		Manifest: manifest,
		Nodes:    map[string]sdk.Node{"exec": sdk.New(exec)},
	}
}

type command struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	User    string `json:"user"`
	Command string `json:"command"`
}

type credentials struct {
	Key struct {
		PrivateKey sdk.Secret `json:"private_key"`
		Passphrase sdk.Secret `json:"passphrase"`
		KnownHosts sdk.Secret `json:"known_hosts"`
	} `json:"key"`
}

type result struct {
	ExitCode  int    `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

const (
	// maxStream is how much of stdout, and of stderr, the output keeps. The log gets
	// everything, and the engine limits that by itself.
	maxStream = 256 << 10

	// goodbye is how long it may take to tell the server to stop the command.
	goodbye = time.Second
)

func exec(ctx context.Context, call sdk.Call[command, credentials]) (result, error) {
	p, key := call.Params, call.Credentials.Key
	if p.Host == "" { // package net would take it for this machine
		return result{}, sdk.Fail("bad_host", "the host is empty")
	}
	addr := net.JoinHostPort(p.Host, strconv.Itoa(p.Port))
	signer, err := readKey(key.PrivateKey, key.Passphrase)
	if err != nil {
		return result{}, err
	}
	check, algorithms, err := hostKeys(key.KnownHosts, addr)
	if err != nil {
		return result{}, err
	}

	conn, err := new(net.Dialer).DialContext(ctx, "tcp", addr)
	if err != nil {
		return result{}, sdk.Retry("unreachable", "could not connect: %w", err)
	}
	defer conn.Close()

	// Everything below ends when the connection is closed, and so when the context ends.
	var running atomic.Pointer[ssh.Session]
	stop := context.AfterFunc(ctx, func() {
		defer conn.Close()
		defer func() {
			if p := recover(); p != nil { // it would end the whole worker
				call.Log.Printf("panic while stopping the command: %v", p)
			}
		}()
		// Without a signal the command would run on, not knowing that nobody listens.
		// The server may ignore it, as OpenSSH does when the user is root. The deadline
		// frees a write that is stuck.
		if session := running.Load(); session != nil {
			conn.SetDeadline(time.Now().Add(goodbye))
			session.Signal(ssh.SIGTERM)
		}
	})
	defer stop()

	var trusted atomic.Bool
	client, err := connect(conn, addr, &ssh.ClientConfig{
		User:              p.User,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyAlgorithms: algorithms,
		HostKeyCallback: func(addr string, remote net.Addr, key ssh.PublicKey) error {
			if err := check(addr, remote, key); err != nil {
				return sdk.Fail("host_key_mismatch", "%s showed the key %s, which known_hosts does not accept for it: %w",
					addr, ssh.FingerprintSHA256(key), err)
			}
			trusted.Store(true)
			return nil
		},
	})
	if err != nil {
		return result{}, handshakeError(ctx, err, trusted.Load())
	}

	session, err := client.NewSession()
	if err != nil {
		if _, refused := errors.AsType[*ssh.OpenChannelError](err); refused {
			return result{}, sdk.Fail("rejected", "the server refused to open a session: %w", err)
		}
		return result{}, lost(ctx, err)
	}
	stdout, stderr := &head{log: call.Log.Stdout}, &head{log: call.Log.Stderr}
	session.Stdout, session.Stderr = stdout, stderr
	running.Store(session)
	if err := session.Start(p.Command); err != nil {
		if ctx.Err() != nil || disconnected(err) {
			return result{}, lost(ctx, err)
		}
		return result{}, sdk.Fail("rejected", "the server refused to run the command")
	}
	err = session.Wait()
	exit, exited := errors.AsType[*ssh.ExitError](err)
	if err != nil && !exited {
		return result{}, lost(ctx, err)
	}
	if !stop() {
		// The command was told to stop, so how it ended says nothing about its work.
		return result{}, ctx.Err()
	}

	r := result{Stdout: string(stdout.kept), Stderr: string(stderr.kept), Truncated: stdout.cut || stderr.cut}
	if exited {
		r.ExitCode = exit.ExitStatus() // 128 and the signal's number after a signal, as in a shell
		if exit.Signal() != "" {
			call.Log.Printf("the command was ended by the signal %s", exit.Signal())
		}
	}
	return r, nil
}

func connect(conn net.Conn, addr string, config *ssh.ClientConfig) (*ssh.Client, error) {
	c, channels, requests, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		return nil, err
	}
	return ssh.NewClient(c, channels, requests), nil
}

// handshakeError says why there is no session. trusted is whether the server's key was
// accepted, after which only the login can fail.
func handshakeError(ctx context.Context, err error, trusted bool) error {
	if ctx.Err() != nil || disconnected(err) {
		return lost(ctx, err)
	}
	if refused, ok := errors.AsType[*sdk.Error](err); ok { // from the host key callback
		return refused
	}
	if none, ok := errors.AsType[*ssh.AlgorithmNegotiationError](err); ok && none.What == "host key" {
		return sdk.Fail("host_key_mismatch", "the server has no key of a type that known_hosts lists for it: %w", err)
	}
	if trusted {
		return sdk.Fail("auth_failed", "the server did not accept the user and key: %w", err)
	}
	return sdk.Fail("handshake_failed", "could not agree on a connection: %w", err)
}

// lost is the error for a connection that ended too early. When the context ended it,
// that is the reason.
func lost(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return sdk.Retry("connection_lost", "the connection ended early: %w", err)
}

// disconnected reports whether err comes from the network and not from the server.
func disconnected(err error) bool {
	_, network := errors.AsType[net.Error](err)
	return network || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// head keeps the start of a stream, and passes all of it on to the log. It never fails,
// because the command would then block or lose its output.
type head struct {
	log  io.Writer
	kept []byte
	cut  bool
}

func (h *head) Write(p []byte) (int, error) {
	h.log.Write(p)
	n := min(len(p), maxStream-len(h.kept))
	h.kept = append(h.kept, p[:n]...)
	h.cut = h.cut || n < len(p)
	return len(p), nil
}
