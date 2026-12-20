package simlib

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"
	"uuid"
)

const (
	// GalleryFromAddr is the SMTP envelope sender used for email gallery audits.
	GalleryFromAddr = "gallery@dev.memoh.local"
	// GalleryDefaultFromHeader is the default From header used by OSS email gallery audits.
	GalleryDefaultFromHeader = "Memoh Gallery <gallery@dev.memoh.local>"
	// GalleryToAddr is the SMTP recipient address used for email gallery audits.
	GalleryToAddr = "gallery@dev.memoh.local"
	// GalleryTenantName is the sample tenant display name used in rendered gallery payloads.
	GalleryTenantName = "Memoh Dev Tenant"
	// GalleryUnsubURL is the sample unsubscribe URL passed when rendering preview emails.
	GalleryUnsubURL = "http://127.0.0.1:18080/webhooks/v1/unsubscribe/devsim-gallery-token"
	// GalleryAuditWaitLimit is the per-message Mailpit polling timeout during gallery audits.
	GalleryAuditWaitLimit = 10 * time.Second
)

var (
	// ErrMissingSamplePayload is returned when a registered notification template lacks a devsim sample payload.
	ErrMissingSamplePayload = errors.New("devsim: missing sample payload for registered template")
	// ErrHTMLScoreBelowThreshold is returned when any audited email falls below min-html-score.
	ErrHTMLScoreBelowThreshold = errors.New("devsim: one or more email templates scored below min-html-score")

	// GalleryLocales lists all locales rendered for every notification template in gallery audits.
	GalleryLocales = []string{
		"en-US",
		"zh-CN",
		"zh-HK",
		"ja-JP",
	}
)

// RenderedEmailItem holds a rendered email preview ready for SMTP delivery and Mailpit HTML auditing.
type RenderedEmailItem struct {
	// TemplateID is the notification template identifier.
	TemplateID string
	// Locale is the BCP-47 locale rendered.
	Locale string
	// Subject is the rendered email subject.
	Subject string
	// TextBody is the rendered plain-text body.
	TextBody string
	// HTMLBody is the rendered HTML body.
	HTMLBody string
	// HTMLBytes is the byte size of HTMLBody.
	HTMLBytes int
}

// RenderedInboxItem holds a rendered inbox notification preview.
type RenderedInboxItem struct {
	// TemplateID is the notification template identifier.
	TemplateID string
	// Locale is the BCP-47 locale rendered.
	Locale string
	// Title is the rendered inbox title.
	Title string
	// TextBody is the rendered inbox plain-text body.
	TextBody string
}

// GalleryWarningSummary captures a condensed Mailpit caniemail HTML warning.
type GalleryWarningSummary struct {
	// Slug is the caniemail feature slug.
	Slug string `json:"slug"`
	// Title is the caniemail feature display title.
	Title string `json:"title"`
	// Category classifies the warning feature.
	Category string `json:"category"`
	// Supported is the percentage of supporting email clients.
	Supported float64 `json:"supported"`
	// Unsupported is the percentage of non-supporting email clients.
	Unsupported float64 `json:"unsupported"`
	// URL links to feature compatibility documentation.
	URL string `json:"url,omitzero"`
}

// GalleryEmailAuditResult records Mailpit HTML and optional link check scores for one rendered email.
type GalleryEmailAuditResult struct {
	// TemplateID is the audited notification template identifier.
	TemplateID string `json:"template_id"`
	// Locale is the audited locale.
	Locale string `json:"locale"`
	// MessageID is the Mailpit message identifier.
	MessageID string `json:"message_id"`
	// Subject is the rendered subject line.
	Subject string `json:"subject"`
	// HTMLBytes is the rendered HTML payload size in bytes.
	HTMLBytes int `json:"html_bytes"`
	// HTMLScore is the Mailpit caniemail supported percentage.
	HTMLScore float64 `json:"html_score"`
	// PartialScore is the Mailpit caniemail partially supported percentage.
	PartialScore float64 `json:"partial_score"`
	// UnsupportedScore is the Mailpit caniemail unsupported percentage.
	UnsupportedScore float64 `json:"unsupported_score"`
	// LinkCheckErrors is the broken link count when link checking is enabled.
	LinkCheckErrors int `json:"link_check_errors"`
	// LinkCount is the total number of checked links when link checking is enabled.
	LinkCount int `json:"link_count"`
	// Warnings lists per-feature caniemail warnings.
	Warnings []GalleryWarningSummary `json:"warnings,omitzero"`
	// Passed reports whether HTMLScore met or exceeded MinHTMLScore.
	Passed bool `json:"passed"`
}

// GalleryInboxResult summarizes a rendered inbox notification entry in the audit report.
type GalleryInboxResult struct {
	// TemplateID is the notification template identifier.
	TemplateID string `json:"template_id"`
	// Locale is the rendered locale.
	Locale string `json:"locale"`
	// Title is the rendered notification title.
	Title string `json:"title"`
}

// GalleryAuditReport summarizes a complete template rendering and Mailpit HTML compatibility audit.
type GalleryAuditReport struct {
	// RunID uniquely tags messages from one gallery audit run.
	RunID string `json:"run_id"`
	// MinHTMLScore is the required minimum Mailpit caniemail support score.
	MinHTMLScore float64 `json:"min_html_score"`
	// EmailCount is the total number of audited email renderings.
	EmailCount int `json:"email_count"`
	// InboxCount is the total number of rendered inbox previews.
	InboxCount int `json:"inbox_count"`
	// FailedCount is the number of emails scoring below MinHTMLScore.
	FailedCount int `json:"failed_count"`
	// Passed reports whether every audited email met MinHTMLScore.
	Passed bool `json:"passed"`
	// Emails holds per-email audit results.
	Emails []GalleryEmailAuditResult `json:"emails"`
	// Inbox holds rendered inbox preview summaries.
	Inbox []GalleryInboxResult `json:"inbox"`
}

// DeliverAndAuditGallery sends rendered emails via SMTP to Mailpit and runs HTML/link audits against every message.
func DeliverAndAuditGallery(
	ctx context.Context,
	mp *MailpitClient,
	smtpAddr, fromHeader string,
	emails []RenderedEmailItem,
	inboxItems []RenderedInboxItem,
	minHTMLScore float64,
	checkLinks bool,
) (GalleryAuditReport, error) {
	if fromHeader == "" {
		fromHeader = GalleryDefaultFromHeader
	}
	runID := "gal-" + strings.ReplaceAll(uuid.NewV4().String(), "-", "")[:10]
	for _, item := range emails {
		if err := DeliverGalleryEmailSMTP(smtpAddr, fromHeader, runID, item); err != nil {
			return GalleryAuditReport{}, fmt.Errorf("smtp deliver (%s, %s): %w", item.TemplateID, item.Locale, err)
		}
	}
	return AuditRenderedGallery(ctx, mp, runID, emails, inboxItems, minHTMLScore, checkLinks)
}

// AuditRenderedGallery polls Mailpit for each rendered email in runID and evaluates HTML/link quality scores.
func AuditRenderedGallery(
	ctx context.Context,
	mp *MailpitClient,
	runID string,
	emails []RenderedEmailItem,
	inboxItems []RenderedInboxItem,
	minHTMLScore float64,
	checkLinks bool,
) (GalleryAuditReport, error) {
	report := GalleryAuditReport{
		RunID:        runID,
		MinHTMLScore: minHTMLScore,
		EmailCount:   len(emails),
		InboxCount:   len(inboxItems),
		Passed:       true,
		Emails:       make([]GalleryEmailAuditResult, 0, len(emails)),
		Inbox:        make([]GalleryInboxResult, 0, len(inboxItems)),
	}
	for _, in := range inboxItems {
		report.Inbox = append(report.Inbox, GalleryInboxResult{
			TemplateID: in.TemplateID,
			Locale:     in.Locale,
			Title:      in.Title,
		})
	}
	for _, item := range emails {
		res, err := auditSingleEmail(ctx, mp, runID, item, minHTMLScore, checkLinks)
		if err != nil {
			return report, err
		}
		if !res.Passed {
			report.FailedCount++
			report.Passed = false
		}
		report.Emails = append(report.Emails, res)
	}
	if !report.Passed {
		return report, fmt.Errorf(
			"%w: %d/%d email(s) below %.1f (%s)",
			ErrHTMLScoreBelowThreshold,
			report.FailedCount,
			report.EmailCount,
			minHTMLScore,
			summarizeFailedGalleryEmails(report.Emails),
		)
	}
	return report, nil
}

func summarizeFailedGalleryEmails(results []GalleryEmailAuditResult) string {
	const maxListed = 5
	var parts []string
	totalFailed := 0
	for _, r := range results {
		if r.Passed {
			continue
		}
		totalFailed++
		if len(parts) >= maxListed {
			continue
		}
		slugs := topUnsupportedWarningSlugs(r.Warnings, 3)
		entry := fmt.Sprintf("%s[%s]=%.1f", r.TemplateID, r.Locale, r.HTMLScore)
		if len(slugs) > 0 {
			entry += " [" + strings.Join(slugs, ", ") + "]"
		}
		parts = append(parts, entry)
	}
	if totalFailed > maxListed {
		parts = append(parts, fmt.Sprintf("+%d more", totalFailed-maxListed))
	}
	return strings.Join(parts, "; ")
}

func topUnsupportedWarningSlugs(warnings []GalleryWarningSummary, limit int) []string {
	if len(warnings) == 0 || limit <= 0 {
		return nil
	}
	sorted := make([]GalleryWarningSummary, len(warnings))
	copy(sorted, warnings)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j].Unsupported > sorted[j-1].Unsupported; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	slugs := make([]string, 0, min(len(sorted), limit))
	for _, w := range sorted {
		if len(slugs) >= limit {
			break
		}
		s := strings.TrimSpace(w.Slug)
		if s == "" || (w.Unsupported <= 0 && len(slugs) > 0) {
			continue
		}
		slugs = append(slugs, s)
	}
	return slugs
}

func auditSingleEmail(
	ctx context.Context,
	mp *MailpitClient,
	runID string,
	item RenderedEmailItem,
	minHTMLScore float64,
	checkLinks bool,
) (GalleryEmailAuditResult, error) {
	marker := GallerySubjectMarker(runID, item.TemplateID, item.Locale)
	msg, err := mp.WaitForMessage(ctx, GalleryAuditWaitLimit, func(m MailpitMessageSummary) bool {
		return strings.Contains(m.Subject, marker)
	})
	if err != nil {
		return GalleryEmailAuditResult{}, fmt.Errorf("find mailpit message %s: %w", marker, err)
	}

	htmlRes, err := mp.HTMLCheck(ctx, msg.ID)
	if err != nil {
		return GalleryEmailAuditResult{}, fmt.Errorf("html-check (%s, %s): %w", item.TemplateID, item.Locale, err)
	}
	var linkRes MailpitLinkCheckResponse
	if checkLinks {
		linkRes, err = mp.LinkCheck(ctx, msg.ID)
		if err != nil {
			return GalleryEmailAuditResult{}, fmt.Errorf("link-check (%s, %s): %w", item.TemplateID, item.Locale, err)
		}
	}

	warnings := make([]GalleryWarningSummary, 0, len(htmlRes.Warnings))
	for _, w := range htmlRes.Warnings {
		warnings = append(warnings, GalleryWarningSummary{
			Slug:        w.Slug,
			Title:       w.Title,
			Category:    w.Category,
			Supported:   w.Score.Supported,
			Unsupported: w.Score.Unsupported,
			URL:         w.URL,
		})
	}
	return GalleryEmailAuditResult{
		TemplateID:       item.TemplateID,
		Locale:           item.Locale,
		MessageID:        msg.ID,
		Subject:          item.Subject,
		HTMLBytes:        item.HTMLBytes,
		HTMLScore:        htmlRes.Total.Supported,
		PartialScore:     htmlRes.Total.Partial,
		UnsupportedScore: htmlRes.Total.Unsupported,
		LinkCheckErrors:  linkRes.Errors,
		LinkCount:        len(linkRes.Links),
		Warnings:         warnings,
		Passed:           htmlRes.Total.Supported >= minHTMLScore,
	}, nil
}

// GallerySubjectMarker formats the deterministic subject tag used to match delivered gallery emails in Mailpit.
func GallerySubjectMarker(runID, templateID, locale string) string {
	return fmt.Sprintf("[%s][%s][%s]", runID, templateID, locale)
}

// DeliverGalleryEmailSMTP builds a multipart MIME message and delivers it via unauthenticated local SMTP.
func DeliverGalleryEmailSMTP(smtpAddr, fromHeader, runID string, item RenderedEmailItem) error {
	raw, err := BuildMultipartGalleryMessage(fromHeader, runID, item)
	if err != nil {
		return err
	}
	return smtp.SendMail(smtpAddr, nil, GalleryFromAddr, []string{GalleryToAddr}, raw)
}

// BuildMultipartGalleryMessage encodes a rendered gallery email as a multipart/alternative MIME document.
func BuildMultipartGalleryMessage(fromHeader, runID string, item RenderedEmailItem) ([]byte, error) {
	if fromHeader == "" {
		fromHeader = GalleryDefaultFromHeader
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	marker := GallerySubjectMarker(runID, item.TemplateID, item.Locale)
	encodedSubject := mime.QEncoding.Encode("utf-8", marker+" "+item.Subject)

	var msg bytes.Buffer
	fmt.Fprintf(&msg, "From: %s\r\n", fromHeader)
	fmt.Fprintf(&msg, "To: %s\r\n", GalleryToAddr)
	fmt.Fprintf(&msg, "Subject: %s\r\n", encodedSubject)
	fmt.Fprintf(&msg, "X-Tags: devsim,email-gallery,%s,%s\r\n", item.TemplateID, item.Locale)
	fmt.Fprintf(&msg, "X-Memoh-Gallery-Run: %s\r\n", runID)
	fmt.Fprintf(&msg, "MIME-Version: 1.0\r\n")
	fmt.Fprintf(&msg, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", mw.Boundary())

	if err := writeQPPart(mw, "text/plain; charset=UTF-8", item.TextBody); err != nil {
		return nil, err
	}
	if err := writeQPPart(mw, "text/html; charset=UTF-8", item.HTMLBody); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	msg.Write(body.Bytes())
	return msg.Bytes(), nil
}

func writeQPPart(mw *multipart.Writer, contentType, content string) error {
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Type", contentType)
	hdr.Set("Content-Transfer-Encoding", "quoted-printable")
	part, err := mw.CreatePart(hdr)
	if err != nil {
		return err
	}
	qp := quotedprintable.NewWriter(part)
	if _, err := qp.Write([]byte(content)); err != nil {
		return err
	}
	return qp.Close()
}
