package simlib

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	// DefaultMailpitListLimit is the default maximum number of messages fetched per Mailpit poll.
	DefaultMailpitListLimit = 200

	mailpitPollInterval = 150 * time.Millisecond
	mailpitHTTPTimeout  = 10 * time.Second
	mailpitMaxBodyBytes = 4 * 1024 * 1024
)

var (
	// OTPExplicitRegex matches the explicit verification code phrasing in OTP emails.
	OTPExplicitRegex = regexp.MustCompile(`Your verification code is:\s*([0-9]{6})`)
	// OTPDigitsRegex matches a fallback standalone 6-digit OTP code in email text.
	OTPDigitsRegex = regexp.MustCompile(`\b([0-9]{6})\b`)
)

// MailpitClient queries Mailpit's HTTP API for message listing, retrieval, HTML checks, and link checks.
type MailpitClient struct {
	baseURL          string
	http             *http.Client
	defaultListLimit int
}

// MailpitMessagesResponse models Mailpit's GET /api/v1/messages JSON payload.
type MailpitMessagesResponse struct {
	// Total is the total message count stored in Mailpit.
	Total int `json:"total"`
	// MessagesCount is the number of messages returned in this page.
	MessagesCount int `json:"messages_count"`
	// Messages contains the returned message summaries.
	Messages []MailpitMessageSummary `json:"messages"`
}

// MailpitMessageSummary models a single message entry in Mailpit's list response.
type MailpitMessageSummary struct {
	// ID is Mailpit's internal message identifier.
	ID string `json:"ID"`
	// MessageID is the RFC 5322 Message-ID header value.
	MessageID string `json:"MessageID"`
	// Subject is the email subject line.
	Subject string `json:"Subject"`
	// From is the sender address.
	From MailpitAddress `json:"From"`
	// To contains all primary recipient addresses.
	To []MailpitAddress `json:"To"`
	// Snippet is Mailpit's plain-text preview snippet.
	Snippet string `json:"Snippet"`
	// Size is the raw message size in bytes.
	Size int `json:"Size"`
	// Tags holds Mailpit message tags.
	Tags []string `json:"Tags"`
}

// MailpitAddress models an email name/address pair in Mailpit API responses.
type MailpitAddress struct {
	// Name is the optional display name.
	Name string `json:"Name"`
	// Address is the email address.
	Address string `json:"Address"`
}

// MailpitMessageDetail models Mailpit's GET /api/v1/message/{id} JSON payload.
type MailpitMessageDetail struct {
	// ID is Mailpit's internal message identifier.
	ID string `json:"ID"`
	// Subject is the email subject line.
	Subject string `json:"Subject"`
	// Text is the plain-text message body.
	Text string `json:"Text"`
	// HTML is the HTML message body.
	HTML string `json:"HTML"`
	// To contains all primary recipient addresses.
	To []MailpitAddress `json:"To"`
}

// MailpitHTMLCheckResponse models Mailpit's GET /api/v1/message/{id}/html-check JSON payload.
type MailpitHTMLCheckResponse struct {
	// Total holds the aggregate caniemail HTML support scores.
	Total MailpitHTMLCheckTotal `json:"Total"`
	// Warnings holds per-feature compatibility warnings.
	Warnings []MailpitHTMLCheckWarning `json:"Warnings"`
}

// MailpitHTMLCheckTotal holds aggregate caniemail HTML compatibility metrics.
type MailpitHTMLCheckTotal struct {
	// Nodes is the number of inspected DOM nodes.
	Nodes int `json:"Nodes"`
	// Tests is the number of compatibility tests evaluated.
	Tests int `json:"Tests"`
	// Supported is the overall percentage of supported email clients.
	Supported float64 `json:"Supported"`
	// Partial is the overall percentage of partially supported email clients.
	Partial float64 `json:"Partial"`
	// Unsupported is the overall percentage of unsupported email clients.
	Unsupported float64 `json:"Unsupported"`
}

// MailpitHTMLCheckWarning describes a single caniemail feature warning.
type MailpitHTMLCheckWarning struct {
	// Slug is the caniemail feature slug.
	Slug string `json:"Slug"`
	// Title is the feature display title.
	Title string `json:"Title"`
	// Description describes the compatibility caveat.
	Description string `json:"Description"`
	// Category classifies the feature (for example, html or css).
	Category string `json:"Category"`
	// URL links to the caniemail documentation page.
	URL string `json:"URL"`
	// Score holds the support breakdown for this feature.
	Score MailpitHTMLWarningScore `json:"Score"`
}

// MailpitHTMLWarningScore holds per-warning support percentages and occurrence count.
type MailpitHTMLWarningScore struct {
	// Found is the number of occurrences in the email HTML.
	Found int `json:"Found"`
	// Supported is the percentage of clients supporting the feature.
	Supported float64 `json:"Supported"`
	// Partial is the percentage of clients partially supporting the feature.
	Partial float64 `json:"Partial"`
	// Unsupported is the percentage of clients not supporting the feature.
	Unsupported float64 `json:"Unsupported"`
}

// MailpitLinkCheckResponse models Mailpit's GET /api/v1/message/{id}/link-check JSON payload.
type MailpitLinkCheckResponse struct {
	// Errors is the count of broken links discovered.
	Errors int `json:"Errors"`
	// Links contains per-link HTTP check results.
	Links []MailpitCheckedLink `json:"Links"`
}

// MailpitCheckedLink models a single link result in Mailpit's link-check response.
type MailpitCheckedLink struct {
	// URL is the checked link target.
	URL string `json:"URL"`
	// StatusCode is the HTTP status code returned when probing URL.
	StatusCode int `json:"StatusCode"`
	// Status is the HTTP status text returned when probing URL.
	Status string `json:"Status"`
}

// NewMailpitClient constructs a MailpitClient targeting baseURL with an optional HTTP client and default list limit.
func NewMailpitClient(baseURL string, client *http.Client, defaultListLimit int) *MailpitClient {
	if client == nil {
		client = &http.Client{Timeout: mailpitHTTPTimeout}
	}
	if defaultListLimit <= 0 {
		defaultListLimit = DefaultMailpitListLimit
	}
	return &MailpitClient{
		baseURL:          strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		http:             client,
		defaultListLimit: defaultListLimit,
	}
}

// ListMessages fetches up to limit recent messages from Mailpit.
func (c *MailpitClient) ListMessages(ctx context.Context, limit int) ([]MailpitMessageSummary, error) {
	if limit <= 0 {
		limit = c.defaultListLimit
	}
	var resp MailpitMessagesResponse
	endpoint := fmt.Sprintf("%s/api/v1/messages?limit=%d", c.baseURL, limit)
	if err := c.getJSON(ctx, endpoint, &resp); err != nil {
		return nil, err
	}
	return resp.Messages, nil
}

// GetMessage fetches full text and HTML details for Mailpit message id.
func (c *MailpitClient) GetMessage(ctx context.Context, id string) (MailpitMessageDetail, error) {
	var resp MailpitMessageDetail
	endpoint := fmt.Sprintf("%s/api/v1/message/%s", c.baseURL, url.PathEscape(id))
	if err := c.getJSON(ctx, endpoint, &resp); err != nil {
		return MailpitMessageDetail{}, err
	}
	return resp, nil
}

// HTMLCheck runs Mailpit's caniemail HTML support analysis for message id.
func (c *MailpitClient) HTMLCheck(ctx context.Context, id string) (MailpitHTMLCheckResponse, error) {
	var resp MailpitHTMLCheckResponse
	endpoint := fmt.Sprintf("%s/api/v1/message/%s/html-check", c.baseURL, url.PathEscape(id))
	if err := c.getJSON(ctx, endpoint, &resp); err != nil {
		return MailpitHTMLCheckResponse{}, err
	}
	return resp, nil
}

// LinkCheck runs Mailpit's outbound link check for message id.
func (c *MailpitClient) LinkCheck(ctx context.Context, id string) (MailpitLinkCheckResponse, error) {
	var resp MailpitLinkCheckResponse
	endpoint := fmt.Sprintf("%s/api/v1/message/%s/link-check", c.baseURL, url.PathEscape(id))
	if err := c.getJSON(ctx, endpoint, &resp); err != nil {
		return MailpitLinkCheckResponse{}, err
	}
	return resp, nil
}

// WaitForMessage polls Mailpit until match returns true for a message or timeout expires.
func (c *MailpitClient) WaitForMessage(
	ctx context.Context,
	timeout time.Duration,
	match func(MailpitMessageSummary) bool,
) (MailpitMessageSummary, error) {
	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(mailpitPollInterval)
	defer ticker.Stop()

	for {
		msgs, err := c.ListMessages(deadlineCtx, c.defaultListLimit)
		if err == nil {
			for _, m := range msgs {
				if match(m) {
					return m, nil
				}
			}
		}
		select {
		case <-deadlineCtx.Done():
			if err != nil {
				return MailpitMessageSummary{}, fmt.Errorf("mailpit wait failed: %w", err)
			}
			return MailpitMessageSummary{}, errors.New("mailpit: timed out waiting for matching message")
		case <-ticker.C:
		}
	}
}

// WaitForPattern polls Mailpit for an email sent to email (optionally skipping excludeMsgID)
// and extracts the first capture group matching primaryRe or fallbackRe from its plain-text body.
func (c *MailpitClient) WaitForPattern(
	ctx context.Context,
	email, excludeMsgID string,
	primaryRe, fallbackRe *regexp.Regexp,
	stepName string,
) (string, string, StepTrace, error) {
	start := time.Now()
	msg, err := c.WaitForMessage(ctx, OTPPollTimeout, func(m MailpitMessageSummary) bool {
		if excludeMsgID != "" && m.ID == excludeMsgID {
			return false
		}
		for _, recipient := range m.To {
			if strings.EqualFold(strings.TrimSpace(recipient.Address), email) {
				return true
			}
		}
		return false
	})
	if err != nil {
		return "", "", StepTrace{}, fmt.Errorf("%s for %s: %w", stepName, email, err)
	}
	detail, err := c.GetMessage(ctx, msg.ID)
	if err != nil {
		return "", "", StepTrace{}, fmt.Errorf("%s fetch %s: %w", stepName, msg.ID, err)
	}
	match, err := ExtractRegexCapture(detail.Text, primaryRe, fallbackRe)
	if err != nil {
		return "", "", StepTrace{}, fmt.Errorf("%s extract from %s: %w", stepName, msg.ID, err)
	}
	return match, msg.ID, StepTrace{
		Name:       stepName,
		DurationMS: time.Since(start).Milliseconds(),
		Note:       "mailpit_id=" + msg.ID,
	}, nil
}

func (c *MailpitClient) getJSON(ctx context.Context, endpoint string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("mailpit build request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("mailpit GET %s: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, mailpitMaxBodyBytes))
	if err != nil {
		return fmt.Errorf("mailpit read %s: %w", endpoint, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("mailpit GET %s: status %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("mailpit decode %s: %w", endpoint, err)
	}
	return nil
}

// ExtractOTPCode extracts a 6-digit verification code from an email plain-text body.
func ExtractOTPCode(body string) (string, error) {
	if code, err := ExtractRegexCapture(body, OTPExplicitRegex, OTPDigitsRegex); err == nil {
		return code, nil
	}
	return "", errors.New("devsim: could not extract 6-digit OTP code from email text body")
}

// ExtractRegexCapture returns capture group 1 from primaryRe or fallbackRe against body.
func ExtractRegexCapture(body string, primaryRe, fallbackRe *regexp.Regexp) (string, error) {
	if primaryRe != nil {
		if m := primaryRe.FindStringSubmatch(body); len(m) == 2 {
			return m[1], nil
		}
	}
	if fallbackRe != nil {
		if m := fallbackRe.FindStringSubmatch(body); len(m) == 2 {
			return m[1], nil
		}
	}
	return "", errors.New("expected pattern not found in email text body")
}
