package templates_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/felinics/memoh/v2/server/domains/notifications/internal/templates"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
)

type packInboxPayload struct {
	Code string
}

func (packInboxPayload) InboxTemplateID() string { return "inbox.pack_alert.v1" }

func TestNewEngineBuiltinTemplatesAllLocalesAndSecurityAlertKinds(t *testing.T) {
	t.Parallel()

	eng, err := templates.NewEngine(templates.Options{AppName: "Memoh"})
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}

	kinds := []public.SecurityAlertKind{
		public.SecurityAlertEmailChangeCollision,
		public.SecurityAlertEmailChangeRequested,
		public.SecurityAlertEmailChanged,
		public.SecurityAlertOAuthLinked,
		public.SecurityAlertOAuthUnlinked,
		public.SecurityAlertPasskeyAdded,
		public.SecurityAlertPasskeyRemoved,
		public.SecurityAlertTOTPEnabled,
		public.SecurityAlertTOTPDisabled,
		public.SecurityAlertRecoveryCodeUsed,
		public.SecurityAlertRecoveryCodeRegenerated,
		public.SecurityAlertPasswordChanged,
		public.SecurityAlertPasswordReset,
		public.SecurityAlertPasskeyCloned,
		public.SecurityAlertMFAReset,
		public.SecurityAlertEmailAdminChanged,
		public.SecurityAlertTenantOwnershipTransferred,
	}

	for _, loc := range templates.AllLocales() {
		for _, kind := range kinds {
			resolved, rendered, renderErr := eng.RenderInbox(loc, public.SecurityAlertInboxPayload{
				AlertKind:      kind,
				Provider:       "GitHub",
				NewEmailMasked: "a***@example.com",
				OccurredAtUTC:  "2026-12-07 10:00:00 UTC",
			})
			if renderErr != nil {
				t.Fatalf("RenderInbox(%s, %s) failed: %v", loc, kind, renderErr)
			}
			if resolved != loc {
				t.Fatalf("resolved locale = %q, want %q", resolved, loc)
			}
			if strings.TrimSpace(rendered.Title) == "" || strings.TrimSpace(rendered.Body) == "" {
				t.Fatalf("empty output for (%s, %s): %+v", loc, kind, rendered)
			}
		}

		resolved, sysOut, sysErr := eng.RenderInbox(loc, public.SystemNoticeInboxPayload{
			Title: "Release v2.0",
			Body:  "All nodes upgraded cleanly.",
		})
		if sysErr != nil {
			t.Fatalf("RenderInbox(%s, system_notice) failed: %v", loc, sysErr)
		}
		if resolved != loc || sysOut.Title != "Release v2.0" || sysOut.Body != "All nodes upgraded cleanly." {
			t.Fatalf("unexpected system_notice output (%s): %+v", loc, sysOut)
		}
	}

	// Unknown security alert kind is rejected cleanly.
	if _, _, err := eng.RenderInbox(public.LocaleEnUS, public.SecurityAlertInboxPayload{
		AlertKind:     "unknown_kind",
		OccurredAtUTC: "2026-12-07 10:00:00 UTC",
	}); err == nil {
		t.Fatal("expected error for unknown SecurityAlertKind")
	}
}

func TestEngineSupportsTemplatePacksAndOverrides(t *testing.T) {
	t.Parallel()

	packFS := fstest.MapFS{
		"templates/inbox.pack_alert.v1.title.tmpl": {Data: []byte(`{{ t "pack.title" "App" .AppName "Code" .Code }}`)},
		"templates/inbox.pack_alert.v1.body.tmpl":  {Data: []byte(`{{ t "pack.body" "Code" .Code }}`)},
	}
	catalogFS := fstest.MapFS{
		"locales/en-US.json": {Data: []byte(`{"_meta":{"dir":"ltr"},"pack":{"title":"{App} Pack {Code}","body":"Body {Code}"}}`)},
		"locales/zh-CN.json": {Data: []byte(`{"_meta":{"dir":"ltr"},"pack":{"title":"{App} Pack-ZH {Code}","body":"Body-ZH {Code}"}}`)},
	}

	overrideDir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(overrideDir, public.TemplateInboxSystemNoticeV1+".title.tmpl"),
		[]byte(`[{{ .AppName }}] {{ .Title }}`),
		0o600,
	); err != nil {
		t.Fatalf("write override template: %v", err)
	}

	eng, err := templates.NewEngine(templates.Options{
		AppName:     "Acme",
		OverrideDir: overrideDir,
		TemplatePacks: []notifspi.InboxTemplatePack{{
			Name:           "acme-pack",
			TemplatesFS:    packFS,
			TemplatesDir:   "templates",
			TemplateIDs:    []string{"inbox.pack_alert.v1"},
			SamplePayloads: map[string]any{"inbox.pack_alert.v1": packInboxPayload{Code: "P9"}},
			CatalogFS:      catalogFS,
			CatalogDir:     "locales",
		}},
	})
	if err != nil {
		t.Fatalf("NewEngine with pack & override failed: %v", err)
	}

	_, sysOut, err := eng.RenderInbox(public.LocaleEnUS, public.SystemNoticeInboxPayload{
		Title: "Heads up",
		Body:  "Check dashboard",
	})
	if err != nil {
		t.Fatalf("RenderInbox(system_notice) failed: %v", err)
	}
	if sysOut.Title != "[Acme] Heads up" {
		t.Fatalf("override title = %q, want %q", sysOut.Title, "[Acme] Heads up")
	}

	_, packOut, err := eng.RenderInbox(public.LocaleZhCN, packInboxPayload{Code: "P9"})
	if err != nil {
		t.Fatalf("RenderInbox(pack) failed: %v", err)
	}
	if packOut.Title != "Acme Pack-ZH P9" || packOut.Body != "Body-ZH P9" {
		t.Fatalf("unexpected pack rendered output: %+v", packOut)
	}
}

func TestEngineRenderInboxFromJSON(t *testing.T) {
	t.Parallel()

	packFS := fstest.MapFS{
		"templates/inbox.dynamic_pack.v1.title.tmpl": {Data: []byte(`{{ t "dyn.title" "App" .AppName "Code" .Code }}`)},
		"templates/inbox.dynamic_pack.v1.body.tmpl":  {Data: []byte(`{{ t "dyn.body" "Code" .Code }}`)},
	}
	catalogFS := fstest.MapFS{
		"locales/en-US.json": {Data: []byte(`{"_meta":{"dir":"ltr"},"dyn":{"title":"{App} Dynamic {Code}","body":"Dynamic Body {Code}"}}`)},
		"locales/zh-CN.json": {Data: []byte(`{"_meta":{"dir":"ltr"},"dyn":{"title":"{App} Dynamic-ZH {Code}","body":"Dynamic Body-ZH {Code}"}}`)},
	}

	eng, err := templates.NewEngine(templates.Options{
		AppName: "Acme",
		TemplatePacks: []notifspi.InboxTemplatePack{{
			Name:           "dynamic-pack",
			TemplatesFS:    packFS,
			TemplatesDir:   "templates",
			TemplateIDs:    []string{"inbox.dynamic_pack.v1"},
			SamplePayloads: map[string]any{"inbox.dynamic_pack.v1": map[string]any{"Code": "D7"}},
			CatalogFS:      catalogFS,
			CatalogDir:     "locales",
		}},
	})
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}

	// 1. Built-in security alert decoded via typed JSONDecoder and rendered across locales.
	secParams, err := notifspi.MarshalInboxParams(public.SecurityAlertInboxPayload{
		AlertKind:     public.SecurityAlertPasskeyAdded,
		OccurredAtUTC: "2026-12-07T12:00:00Z",
	})
	if err != nil {
		t.Fatalf("MarshalInboxParams(security): %v", err)
	}
	locEn, outEn, err := eng.RenderInboxFromJSON(public.LocaleEnUS, public.TemplateInboxSecurityAlertV1, secParams)
	if err != nil || locEn != public.LocaleEnUS {
		t.Fatalf("RenderInboxFromJSON(en-US): loc=%q err=%v", locEn, err)
	}
	locJa, outJa, err := eng.RenderInboxFromJSON(public.LocaleJaJP, public.TemplateInboxSecurityAlertV1, secParams)
	if err != nil || locJa != public.LocaleJaJP {
		t.Fatalf("RenderInboxFromJSON(ja-JP): loc=%q err=%v", locJa, err)
	}
	if outEn.Title == "" || outJa.Title == "" || outEn.Title == outJa.Title {
		t.Fatalf("expected distinct en-US and ja-JP security alert titles: en=%+v ja=%+v", outEn, outJa)
	}

	// 2. Built-in system notice decoded via typed JSONDecoder.
	sysParams, err := notifspi.MarshalInboxParams(public.SystemNoticeInboxPayload{
		Title: "Maintenance",
		Body:  "Complete",
	})
	if err != nil {
		t.Fatalf("MarshalInboxParams(system): %v", err)
	}
	locSys, outSys, err := eng.RenderInboxFromJSON(public.LocaleZhCN, public.TemplateInboxSystemNoticeV1, sysParams)
	if err != nil || locSys != public.LocaleZhCN || outSys.Title != "Maintenance" || outSys.Body != "Complete" {
		t.Fatalf("RenderInboxFromJSON(system_notice): loc=%q out=%+v err=%v", locSys, outSys, err)
	}

	// 3. Dynamic InboxTemplatePack (nil DecodeJSON -> map[string]any) renders cleanly across locales.
	locDyn, outDyn, err := eng.RenderInboxFromJSON(public.LocaleZhCN, "inbox.dynamic_pack.v1", []byte(`{"Code":"D7"}`))
	if err != nil || locDyn != public.LocaleZhCN || outDyn.Title != "Acme Dynamic-ZH D7" || outDyn.Body != "Dynamic Body-ZH D7" {
		t.Fatalf("RenderInboxFromJSON(dynamic pack): loc=%q out=%+v err=%v", locDyn, outDyn, err)
	}

	// 4. Unregistered template ID and malformed/non-object JSON return errors.
	if _, _, err := eng.RenderInboxFromJSON(public.LocaleEnUS, "inbox.retired.v1", []byte(`{}`)); err == nil {
		t.Fatal("expected error for unregistered template ID")
	}
	if _, _, err := eng.RenderInboxFromJSON(public.LocaleEnUS, public.TemplateInboxSecurityAlertV1, []byte(`[]`)); err == nil {
		t.Fatal("expected error for non-object JSON params")
	}
	if _, _, err := eng.RenderInboxFromJSON(public.LocaleEnUS, public.TemplateInboxSecurityAlertV1, []byte(`{"alert_kind":"unknown"}`)); err == nil {
		t.Fatal("expected error for incompatible template params")
	}
}

func TestSanitizeAndDefangHelpers(t *testing.T) {
	t.Parallel()

	if got := templates.SanitizeLine("  Hello\r\nWorld\x00!  "); got != "HelloWorld!" {
		t.Fatalf("SanitizeLine = %q, want %q", got, "HelloWorld!")
	}
	if got := templates.DefangDisplayText("Visit https://evil.example/a and foo.bar"); strings.Contains(got, "https://") {
		t.Fatalf("DefangDisplayText did not neutralize scheme: %q", got)
	}
}

func TestNewEngineSmokeRenderFailsClosedOnExtensionErrors(t *testing.T) {
	t.Parallel()

	t.Run("missing pack sample payload", func(t *testing.T) {
		t.Parallel()
		_, err := templates.NewEngine(templates.Options{
			AppName: "Acme",
			TemplatePacks: []notifspi.InboxTemplatePack{{
				Name: "no-sample-pack",
				TemplatesFS: fstest.MapFS{
					"inbox.no_sample.v1.title.tmpl": {Data: []byte(`Title {{ .Code }}`)},
					"inbox.no_sample.v1.body.tmpl":  {Data: []byte(`Body {{ .Code }}`)},
				},
				TemplateIDs: []string{"inbox.no_sample.v1"},
			}},
		})
		if err == nil || !strings.Contains(err.Error(), "missing sample payload") {
			t.Fatalf("NewEngine() = %v, want missing sample payload error", err)
		}
	})

	t.Run("missing extra template sample payload", func(t *testing.T) {
		t.Parallel()
		_, err := templates.NewEngine(templates.Options{
			AppName: "Acme",
			ExtraTemplates: []notifspi.InboxTemplateSpec{{
				ID: "inbox.extra_no_sample.v1",
				Render: func(string, any) (notifspi.RenderedInboxItem, error) {
					return notifspi.RenderedInboxItem{Title: "Hi", Body: "Body"}, nil
				},
			}},
		})
		if err == nil || !strings.Contains(err.Error(), "missing smoke-render sample payload") {
			t.Fatalf("NewEngine() = %v, want missing smoke-render sample payload error", err)
		}
	})

	t.Run("broken placeholder in extension template", func(t *testing.T) {
		t.Parallel()
		_, err := templates.NewEngine(templates.Options{
			AppName: "Acme",
			TemplatePacks: []notifspi.InboxTemplatePack{{
				Name: "broken-placeholder-pack",
				TemplatesFS: fstest.MapFS{
					"inbox.broken.v1.title.tmpl": {Data: []byte(`Title {{ .MissingField }}`)},
					"inbox.broken.v1.body.tmpl":  {Data: []byte(`Body`)},
				},
				TemplateIDs:    []string{"inbox.broken.v1"},
				SamplePayloads: map[string]any{"inbox.broken.v1": map[string]any{"Code": "X1"}},
			}},
		})
		if err == nil || !strings.Contains(err.Error(), "smoke render") {
			t.Fatalf("NewEngine() = %v, want smoke render failure on missing placeholder", err)
		}
	})

	t.Run("broken filesystem override for extension template", func(t *testing.T) {
		t.Parallel()
		overrideDir := t.TempDir()
		if err := os.WriteFile(
			filepath.Join(overrideDir, "inbox.override_bad.v1.body.tmpl"),
			[]byte(`{{ .UndefinedOverrideVar }}`),
			0o600,
		); err != nil {
			t.Fatalf("write override: %v", err)
		}
		_, err := templates.NewEngine(templates.Options{
			AppName:     "Acme",
			OverrideDir: overrideDir,
			TemplatePacks: []notifspi.InboxTemplatePack{{
				Name: "override-pack",
				TemplatesFS: fstest.MapFS{
					"inbox.override_bad.v1.title.tmpl": {Data: []byte(`Title {{ .Code }}`)},
					"inbox.override_bad.v1.body.tmpl":  {Data: []byte(`Body {{ .Code }}`)},
				},
				TemplateIDs:    []string{"inbox.override_bad.v1"},
				SamplePayloads: map[string]any{"inbox.override_bad.v1": map[string]any{"Code": "OK"}},
			}},
		})
		if err == nil || !strings.Contains(err.Error(), "smoke render") {
			t.Fatalf("NewEngine() = %v, want smoke render failure on broken override", err)
		}
	})
}
