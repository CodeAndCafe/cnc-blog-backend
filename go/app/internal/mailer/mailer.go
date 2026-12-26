// Package mailer implements transactional email delivery via the Resend HTTP API
// using pure Go net/http (CGO_ENABLED=0 compatible) with localized HTML/text templates.
package mailer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
)

const (
	defaultSendTimeout = 10 * time.Second
	maxErrorBodyBytes  = 2048
)

// ErrNotConfigured is returned when sending is attempted without RESEND_API_KEY configured.
var ErrNotConfigured = errors.New("resend mailer is not configured")

// EmailMessage describes an outbound transactional email sent through Resend.
type EmailMessage struct {
	To             []string
	Subject        string
	HTML           string
	Text           string
	ReplyTo        string
	IdempotencyKey string
	Tags           []EmailTag
}

// EmailTag is a Resend metadata tag (ASCII letters, digits, underscores, dashes).
type EmailTag struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// SendResult captures the Resend email ID returned on successful dispatch.
type SendResult struct {
	ID string `json:"id"`
}

// Client sends transactional emails via Resend's REST API.
type Client struct {
	cfg        config.ResendConfig
	httpClient *http.Client
}

// NewClient constructs a Resend mailer client. Returns nil if cfg is nil or APIKey is blank.
func NewClient(cfg *config.ResendConfig) *Client {
	if cfg == nil || strings.TrimSpace(cfg.APIKey) == "" {
		return nil
	}
	c := *cfg
	if strings.TrimSpace(c.BaseURL) == "" {
		c.BaseURL = config.DefaultResendBaseURL
	}
	if strings.TrimSpace(c.From) == "" {
		c.From = config.DefaultResendFrom
	}
	return &Client{
		cfg: c,
		httpClient: &http.Client{
			Timeout: defaultSendTimeout,
		},
	}
}

// NewClientWithHTTPClient builds a Resend mailer client using a custom *http.Client (for tests).
func NewClientWithHTTPClient(cfg config.ResendConfig, httpClient *http.Client) *Client {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		cfg.BaseURL = config.DefaultResendBaseURL
	}
	if strings.TrimSpace(cfg.From) == "" {
		cfg.From = config.DefaultResendFrom
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultSendTimeout}
	}
	return &Client{
		cfg:        cfg,
		httpClient: httpClient,
	}
}

// Enabled reports whether this mailer client is initialized and ready to send via Resend.
func (c *Client) Enabled() bool {
	return c != nil && strings.TrimSpace(c.cfg.APIKey) != ""
}

// From returns the configured default sender header.
func (c *Client) From() string {
	if c == nil {
		return ""
	}
	return c.cfg.From
}

type resendSendPayload struct {
	From    string     `json:"from"`
	To      []string   `json:"to"`
	Subject string     `json:"subject"`
	HTML    string     `json:"html,omitempty"`
	Text    string     `json:"text,omitempty"`
	ReplyTo string     `json:"reply_to,omitempty"`
	Tags    []EmailTag `json:"tags,omitempty"`
}

type resendErrorResponse struct {
	StatusCode int    `json:"statusCode"`
	Name       string `json:"name"`
	Message    string `json:"message"`
}

// Send dispatches msg via POST {BaseURL}/emails. Never logs or embeds API credentials in errors.
func (c *Client) Send(ctx context.Context, msg EmailMessage) (*SendResult, error) {
	if !c.Enabled() {
		return nil, ErrNotConfigured
	}

	recipients := make([]string, 0, len(msg.To))
	for _, raw := range msg.To {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			recipients = append(recipients, trimmed)
		}
	}
	if len(recipients) == 0 {
		return nil, errors.New("resend email requires at least one recipient")
	}
	subject := strings.TrimSpace(msg.Subject)
	if subject == "" {
		return nil, errors.New("resend email subject is required")
	}
	if strings.TrimSpace(msg.HTML) == "" && strings.TrimSpace(msg.Text) == "" {
		return nil, errors.New("resend email requires html or text content")
	}

	replyTo := strings.TrimSpace(msg.ReplyTo)
	if replyTo == "" {
		replyTo = strings.TrimSpace(c.cfg.ReplyTo)
	}

	payload := resendSendPayload{
		From:    c.cfg.From,
		To:      recipients,
		Subject: subject,
		HTML:    msg.HTML,
		Text:    msg.Text,
		ReplyTo: replyTo,
		Tags:    msg.Tags,
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal resend payload: %w", err)
	}

	endpoint := strings.TrimRight(c.cfg.BaseURL, "/") + "/emails"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("failed to build resend request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "cnc-blog-api/1.0")
	if key := strings.TrimSpace(msg.IdempotencyKey); key != "" {
		req.Header.Set("Idempotency-Key", key)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("resend request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if readErr != nil {
		return nil, fmt.Errorf("failed to read resend response: %w", readErr)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr resendErrorResponse
		if json.Unmarshal(respBody, &apiErr) == nil && apiErr.Message != "" {
			return nil, fmt.Errorf("resend api error (%d %s): %s", resp.StatusCode, apiErr.Name, apiErr.Message)
		}
		snippet := strings.TrimSpace(string(respBody))
		if len(snippet) > maxErrorBodyBytes {
			snippet = snippet[:maxErrorBodyBytes]
		}
		return nil, fmt.Errorf("resend api error (%d): %s", resp.StatusCode, snippet)
	}

	var result SendResult
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to decode resend response: %w", err)
	}
	return &result, nil
}
