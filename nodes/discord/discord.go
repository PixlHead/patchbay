// Package discord provides the discord.send_message node, and sends the engine's own pings.
package discord

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"net/http"
	"net/url"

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

// ping is a message in which @everyone and other mentions reach nobody.
type ping struct {
	Content         string   `json:"content"`
	AllowedMentions mentions `json:"allowed_mentions"`
}

type mentions struct {
	Parse []string `json:"parse"` // the kinds of mention that work. Empty, but not null
}

type credentials struct {
	Webhook struct {
		URL sdk.Secret `json:"url"`
	} `json:"webhook"`
}

type sent struct {
	MessageID string `json:"message_id"`
}

var errBadWebhook = sdk.Fail("bad_webhook", "the stored webhook URL is not valid")

func sendMessage(ctx context.Context, call sdk.Call[message, credentials]) (sent, error) {
	return post(ctx, call.Credentials.Webhook.URL, call.Params)
}

// Ping posts a text of the engine itself, which is no step of a workflow (D8). The text can
// quote anything, so nobody is mentioned. The error does not have the URL in it.
func Ping(ctx context.Context, webhook sdk.Secret, text string) error {
	_, err := post(ctx, webhook, ping{Content: text, AllowedMentions: mentions{Parse: []string{}}})
	return err
}

func post(ctx context.Context, webhook sdk.Secret, what any) (sent, error) {
	body, err := json.Marshal(what)
	if err != nil {
		return sent{}, err
	}
	to, ok := address(webhook)
	if !ok {
		return sent{}, errBadWebhook
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to, bytes.NewReader(body))
	if err != nil { // the error quotes the URL, which is the secret
		return sent{}, errBadWebhook
	}
	req.Header.Set("Content-Type", "application/json")
	// Not an http.Client: it puts the URL in its errors and follows redirects. After a
	// redirect it would send the URL on as the Referer, and could turn the POST into a
	// GET, which posts nothing.
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return sent{}, sdk.Retry("unreachable", "could not reach Discord: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
		return sent{}, sdk.Retry("unavailable", "Discord answered %s", resp.Status)
	case resp.StatusCode != http.StatusOK:
		return sent{}, sdk.Fail("rejected", "Discord answered %s", resp.Status)
	}
	var reply struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return sent{}, sdk.Fail("bad_reply", "could not read Discord's answer: %w", err)
	}
	if reply.ID == "" {
		return sent{}, sdk.Fail("bad_reply", "Discord's answer has no message id")
	}
	return sent{MessageID: reply.ID}, nil
}

// address returns the URL to post to, or false if the webhook's URL is not one that a
// request can go to. It gives no reason, because Go's errors quote the URL.
func address(webhook sdk.Secret) (string, bool) {
	u, err := url.Parse(webhook.Reveal())
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Hostname() == "" {
		return "", false
	}
	// The URL can have a query of its own, such as the thread to post in.
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", false
	}
	query.Set("wait", "true") // Discord then answers with the message it created
	u.RawQuery = query.Encode()
	return u.String(), true
}
