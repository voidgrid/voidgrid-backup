// Package notify sends a run's outcome to whichever channels are
// configured: Notifarr, a Discord webhook, and/or email. Every channel is
// independent and optional; a channel with Enabled false, or a nil Config,
// is silently skipped. Sending is best-effort: a failure on one channel
// never stops the others, and callers are expected to log Results rather
// than treat them as fatal to whatever triggered the notification.
package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/smtp"
	neturl "net/url"
	"strings"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

// Config holds every channel's settings. All three are independently
// optional; leave a pointer nil (or Enabled false) to turn that channel off.
type Config struct {
	Notifarr *NotifarrConfig `json:"notifarr,omitempty"`
	Discord  *DiscordConfig  `json:"discord,omitempty"`
	Email    *EmailConfig    `json:"email,omitempty"`
	// URL, if set, is this server's own base URL (e.g.
	// https://backup.example.com), used to link back to the job page from
	// a notification. Empty omits the link.
	URL string `json:"url,omitempty"`
}

// NotifarrConfig sends through Notifarr's passthrough integration:
// https://notifiarr.wiki/pages/integrations/passthrough/
type NotifarrConfig struct {
	Enabled bool   `json:"enabled"`
	APIKey  string `json:"api_key"`
	// ChannelID is the Discord channel Notifarr delivers to; required by
	// Notifarr's own API.
	ChannelID int64 `json:"channel_id"`
	// Color is a 6-digit hex code for the Discord embed, e.g. "b3261e".
	// Empty uses Notifarr's own default.
	Color string `json:"color,omitempty"`
}

// DiscordConfig posts straight to a Discord webhook, no Notifarr involved.
type DiscordConfig struct {
	Enabled    bool   `json:"enabled"`
	WebhookURL string `json:"webhook_url"`
}

// EmailConfig sends over SMTP.
type EmailConfig struct {
	Enabled bool   `json:"enabled"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
	// ImplicitTLS: connect with TLS from the start (port 465), instead of
	// starting plaintext and upgrading with STARTTLS if the server offers
	// it (the usual case on 587, and the default here).
	ImplicitTLS bool     `json:"implicit_tls,omitempty"`
	Username    string   `json:"username,omitempty"`
	Password    string   `json:"password,omitempty"`
	From        string   `json:"from"`
	To          []string `json:"to"`
}

func (c *NotifarrConfig) enabled() bool { return c != nil && c.Enabled }
func (c *DiscordConfig) enabled() bool  { return c != nil && c.Enabled }
func (c *EmailConfig) enabled() bool    { return c != nil && c.Enabled }

// Enabled reports whether any channel is configured and on.
func (c Config) Enabled() bool {
	return c.Notifarr.enabled() || c.Discord.enabled() || c.Email.enabled()
}

// Event is what a run's outcome looks like to a notification channel.
type Event struct {
	Job     string // job name, or the repository or storage account
	Kind    string // "backup", "check", "restore"
	Status  string // catalog.RunSuccess, RunPartial or RunFailed; "warning" or "critical" for storage
	Summary string
	Error   string
	JobID   string // for building the link back, if Config.URL is set
}

// Result is one channel's outcome, for callers (like a "send test
// notification" button) that want to report per-channel success/failure.
type Result struct {
	Channel string
	Err     error
	Detail  string // what the service answered, if it said anything
}

func (r Result) String() string {
	if r.Err != nil {
		return r.Channel + ": " + r.Err.Error()
	}
	if r.Detail != "" {
		return r.Channel + ": ok (the service answered: " + r.Detail + ")"
	}
	return r.Channel + ": ok"
}

// httpClient and notifarrURL are swappable in tests.
var httpClient = &http.Client{Timeout: 15 * time.Second}

const defaultNotifarrURL = "https://notifiarr.com/api/v1/notification/passthrough/"

var notifarrURL = defaultNotifarrURL

// Send delivers ev to every enabled channel and returns one Result per
// channel attempted (none, if nothing is enabled).
func Send(ctx context.Context, cfg Config, ev Event) []Result {
	var out []Result
	if cfg.Notifarr.enabled() {
		d, err := sendNotifarr(ctx, cfg, ev)
		out = append(out, Result{Channel: "Notifarr", Err: err, Detail: d})
	}
	if cfg.Discord.enabled() {
		d, err := sendDiscord(ctx, cfg, ev)
		out = append(out, Result{Channel: "Discord", Err: err, Detail: d})
	}
	if cfg.Email.enabled() {
		out = append(out, Result{Channel: "Email", Err: sendEmail(ctx, cfg.Email, cfg, ev)})
	}
	return out
}

func (ev Event) title() string {
	return fmt.Sprintf("%s %s: %s", ev.Job, ev.Kind, ev.Status)
}

func (ev Event) body(cfg Config) string {
	var b strings.Builder
	if ev.Summary != "" {
		b.WriteString(ev.Summary)
	}
	if ev.Error != "" {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(ev.Error)
	}
	if cfg.URL != "" && ev.JobID != "" {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(strings.TrimRight(cfg.URL, "/") + "/jobs/" + ev.JobID)
	}
	return b.String()
}

// postJSON posts body and returns what the service answered (at most
// maxReply bytes of it), which is the only evidence of what it did with the
// message. The URL is never put in an error: for Notifarr it holds the API key
// and for Discord the webhook's token.
func postJSON(ctx context.Context, url string, body any) (string, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return "", errors.Unwrap(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/plain")
	resp, err := httpClient.Do(req)
	if err != nil {
		var ue *neturl.Error
		if errors.As(err, &ue) {
			err = ue.Err // the same error without the URL
		}
		return "", err
	}
	defer tidy.Close(resp.Body)
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, maxReply)) // a short read only shortens the evidence
	detail := strings.TrimSpace(string(reply))
	if resp.StatusCode >= 300 {
		if detail != "" {
			return detail, fmt.Errorf("%s: %s", resp.Status, detail)
		}
		return "", errors.New(resp.Status)
	}
	return detail, nil
}

// headerValue is s as the value of a mail header: on one line. A job name is
// part of the subject, and a line break in it would otherwise end the subject
// and start a header, or the body, of the operator's choosing.
func headerValue(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '\r' || r == '\n' }), " ")
}

// emailTimeout bounds one email, from connecting to the server's last answer.
// A variable so that tests can shorten it.
var emailTimeout = 30 * time.Second

// maxReply bounds how much of a service's answer is kept.
const maxReply = 512

// sendNotifarr posts to Notifarr's passthrough endpoint. Schema per
// https://notifiarr.wiki/pages/integrations/passthrough/.
func sendNotifarr(ctx context.Context, cfg Config, ev Event) (string, error) {
	n := cfg.Notifarr
	payload := map[string]any{
		"notification": map[string]any{
			"name":  "voidgrid-backup",
			"event": ev.Job + "-" + ev.Kind,
		},
		"discord": map[string]any{
			"color": n.Color,
			"ids":   map[string]any{"channel": n.ChannelID},
			"text": map[string]any{
				"title":       ev.title(),
				"description": ev.body(cfg),
			},
		},
	}
	return postJSON(ctx, notifarrURL+n.APIKey, payload)
}

// sendDiscord posts a plain Discord webhook message, no Notifarr involved.
func sendDiscord(ctx context.Context, cfg Config, ev Event) (string, error) {
	const (
		colorRed    = 0xb3261e // failed
		colorYellow = 0xe0c050 // partial
		colorGreen  = 0x2e7d32 // success, for a run started by hand
	)
	color := colorYellow
	switch ev.Status {
	case "failed", "critical":
		color = colorRed
	case "success":
		color = colorGreen
	}
	payload := map[string]any{
		"embeds": []map[string]any{{
			"title":       ev.title(),
			"description": ev.body(cfg),
			"color":       color,
		}},
	}
	return postJSON(ctx, cfg.Discord.WebhookURL, payload)
}

// sendEmail sends a plain-text message over SMTP: implicit TLS or
// opportunistic STARTTLS, then AUTH PLAIN if a username is configured.
//
// The whole exchange has emailTimeout, or until ctx ends if that is sooner: a
// mail server that accepts the connection and then says nothing must not hold
// up the run that is waiting to report.
func sendEmail(ctx context.Context, c *EmailConfig, cfg Config, ev Event) error {
	ctx, cancel := context.WithTimeout(ctx, emailTimeout)
	defer cancel()
	addr := net.JoinHostPort(c.Host, fmt.Sprint(c.Port))
	var conn net.Conn
	var err error
	if c.ImplicitTLS {
		d := tls.Dialer{Config: &tls.Config{ServerName: c.Host}}
		conn, err = d.DialContext(ctx, "tcp", addr)
	} else {
		var d net.Dialer
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	// When the time is up, or ctx ends, every read and write that is waiting or
	// follows fails at once, STARTTLS included: it is the same connection
	// underneath.
	stop := context.AfterFunc(ctx, func() {
		if err := conn.SetDeadline(time.Now()); err != nil {
			tidy.Close(conn) // closing it ends the exchange just the same
		}
	})
	defer stop()
	client, err := smtp.NewClient(conn, c.Host)
	if err != nil {
		tidy.Close(conn) // NewClient has usually closed it already; a second close fails quietly
		return fmt.Errorf("smtp handshake: %w", err)
	}
	// A successful Quit closes the connection itself, so Close is only for the
	// paths that do not get that far; closing after Quit would always fail.
	quit := false
	defer func() {
		if !quit {
			tidy.CloseWarn("smtp connection", client)
		}
	}()

	if !c.ImplicitTLS {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(&tls.Config{ServerName: c.Host}); err != nil {
				return fmt.Errorf("starttls: %w", err)
			}
		}
	}
	if c.Username != "" {
		if ok, _ := client.Extension("AUTH"); ok {
			if err := client.Auth(smtp.PlainAuth("", c.Username, c.Password, c.Host)); err != nil {
				return fmt.Errorf("auth: %w", err)
			}
		}
	}
	if err := client.Mail(c.From); err != nil {
		return fmt.Errorf("mail from: %w", err)
	}
	for _, to := range c.To {
		if err := client.Rcpt(to); err != nil {
			return fmt.Errorf("rcpt %s: %w", to, err)
		}
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("data: %w", err)
	}
	msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n",
		headerValue(c.From), headerValue(strings.Join(c.To, ", ")), headerValue(ev.title()), ev.body(cfg))
	if _, err := w.Write([]byte(msg)); err != nil {
		tidy.Close(w)
		return fmt.Errorf("write body: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("close body: %w", err)
	}
	if err := client.Quit(); err != nil {
		return fmt.Errorf("quit: %w", err)
	}
	quit = true
	return nil
}
