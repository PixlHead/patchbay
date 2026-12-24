// Package discord provides the discord.send_message node.
package discord

import (
	"bytes"
	"context"
	"crypto/tls"
	_ "embed"
	"encoding/json"
	"errors"
	"net"
	"net/http"

	"github.com/PixlHead/patchbay/sdk"
)

//go:embed manifest.json
var manifest []byte

// Module returns the nodes of this package.
func Module() sdk.Module {
	return sdk.Module{
		Manifest: manifest,
		Nodes:    map[string]sdk.Node{"send_message": sdk.New(sendMessage)},
	}
}

type message struct {
	Content  string `json:"content"`
	Username string `json:"username,omitempty"`
}

type credentials struct {
	Webhook struct {
		URL sdk.Secret `json:"url"`
	} `json:"webhook"`
}

type sent struct {
	MessageID string `json:"message_id"`
}

// client does not follow redirects. After most of them Go sends a GET, which on a webhook
// describes the webhook: that has an id too, and would pass for a message that was sent.
// It would also give the URL to the new address, as the Referer.
var client = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// sendMessage posts one message. The webhook URL is the credential and the server knows
// it, so no error here quotes the URL or anything that the server sent.
func sendMessage(ctx context.Context, call sdk.Call[message, credentials]) (sent, error) {
	body, err := json.Marshal(call.Params)
	if err != nil {
		return sent{}, err
	}
	// With wait=true, Discord answers with the message it created.
	to := call.Credentials.Webhook.URL.Reveal() + "?wait=true"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to, bytes.NewReader(body))
	if err != nil || req.URL.Host == "" || req.URL.Scheme != "https" && req.URL.Scheme != "http" {
		return sent{}, sdk.Fail("bad_webhook", "the stored webhook URL is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return sent{}, sdk.Retry("unreachable", "could not reach Discord: %w", reason(err))
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
		return sent{}, sdk.Retry("unavailable", "Discord answered with status %d", resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return sent{}, sdk.Fail("rejected", "Discord answered with status %d", resp.StatusCode)
	}
	var reply struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil || reply.ID == "" {
		return sent{}, sdk.Fail("bad_reply", "Discord accepted the message, but its answer could not be read")
	}
	return sent{MessageID: reply.ID}, nil
}

// reason returns the part of a failed request's error that is safe to quote. Errors from
// the network, from checking the certificate and from the context say nothing about the
// path of the URL. The others can quote it, or quote the server.
func reason(err error) error {
	if e, ok := errors.AsType[*net.OpError](err); ok {
		return e
	}
	if e, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return e
	}
	for _, e := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, e) {
			return e
		}
	}
	return errors.New("the connection broke, or the answer was not valid HTTP")
}
