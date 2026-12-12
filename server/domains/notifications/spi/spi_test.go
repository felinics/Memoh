package spi_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
)

func TestInboxTemplateCategoryAndChannelRegistries(t *testing.T) {
	t.Parallel()

	tplReg, err := notifspi.NewInboxTemplateRegistry(
		notifspi.InboxTemplateSpec{
			ID: "inbox.demo.v1",
			Render: func(_ string, payload any) (notifspi.RenderedInboxItem, error) {
				body, ok := payload.(string)
				if !ok {
					return notifspi.RenderedInboxItem{}, errors.New("invalid inbox payload")
				}
				return notifspi.RenderedInboxItem{Title: "Demo", Body: body}, nil
			},
		},
	)
	if err != nil {
		t.Fatalf("NewInboxTemplateRegistry failed: %v", err)
	}
	if dupErr := tplReg.Register(notifspi.InboxTemplateSpec{
		ID:     "inbox.demo.v1",
		Render: func(string, any) (notifspi.RenderedInboxItem, error) { return notifspi.RenderedInboxItem{}, nil },
	}); !errors.Is(dupErr, notifspi.ErrDuplicateTemplate) {
		t.Fatalf("expected ErrDuplicateTemplate, got %v", dupErr)
	}
	spec, ok := tplReg.Lookup("inbox.demo.v1")
	if !ok {
		t.Fatal("expected inbox.demo.v1 to be registered")
	}
	rendered, err := spec.Render("en-US", "hello")
	if err != nil || rendered.Title != "Demo" || rendered.Body != "hello" {
		t.Fatalf("Render = (%+v, %v)", rendered, err)
	}
	if specs := tplReg.List(); len(specs) != 1 || specs[0].ID != "inbox.demo.v1" {
		t.Fatalf("List() = %+v", specs)
	}

	chReg, err := notifspi.NewChannelRegistry(
		notifspi.PreferenceChannel{Channel: notifpub.ChannelInApp, DefaultEnabled: true},
		notifspi.PreferenceChannel{
			Channel:        "digest",
			DefaultEnabled: false,
		},
	)
	if err != nil {
		t.Fatalf("NewChannelRegistry failed: %v", err)
	}
	if dupErr := chReg.Register(notifspi.PreferenceChannel{Channel: "DIGEST"}); !errors.Is(dupErr, notifspi.ErrDuplicateChannel) {
		t.Fatalf("expected ErrDuplicateChannel, got %v", dupErr)
	}
	if !slices.Equal(chReg.Channels(), []notifpub.Channel{"digest", notifpub.ChannelInApp}) {
		t.Fatalf("Channels() = %v", chReg.Channels())
	}
	digestCh, ok := chReg.Lookup("digest")
	if !ok {
		t.Fatal("expected digest channel to be registered")
	}

	catReg, err := notifspi.NewCategoryRegistry(
		notifspi.CategorySpec{Category: notifpub.CategorySecurity, OptOutPolicy: notifpub.OptOutRequired},
		notifspi.CategorySpec{
			Category:        "custom_alerts",
			OptOutPolicy:    notifpub.OptOutConfigurable,
			DefaultChannels: map[notifpub.Channel]bool{notifpub.ChannelInApp: true, "digest": false},
		},
	)
	if err != nil {
		t.Fatalf("NewCategoryRegistry failed: %v", err)
	}
	if !catReg.IsRequired(notifpub.CategorySecurity) || catReg.IsRequired("CUSTOM_ALERTS") {
		t.Fatal("unexpected IsRequired results")
	}
	secSpec, _ := catReg.Lookup(notifpub.CategorySecurity)
	if !secSpec.DefaultChannelEnabled(digestCh) {
		t.Fatal("required categories must always default to enabled across channels")
	}
	customSpec, _ := catReg.Lookup("custom_alerts")
	if customSpec.DefaultChannelEnabled(digestCh) {
		t.Fatal("expected custom_alerts digest default to be false")
	}
}

func TestInboxTemplatePackValidateAndMergeExtensions(t *testing.T) {
	t.Parallel()

	pack := notifspi.InboxTemplatePack{
		Name:           "ext-inbox-pack",
		TemplatesFS:    fstest.MapFS{"inbox.ext.v1.title.tmpl": {Data: []byte("Hi")}, "inbox.ext.v1.body.tmpl": {Data: []byte("Body")}},
		TemplatesDir:   ".",
		TemplateIDs:    []string{"inbox.ext.v1"},
		SamplePayloads: map[string]any{"inbox.ext.v1": map[string]any{"code": "A1"}},
		CatalogFS:      fstest.MapFS{"locales/en-US.json": {Data: []byte(`{"ext.title":"Hi"}`)}},
		CatalogDir:     "locales",
	}
	if err := pack.Validate(); err != nil {
		t.Fatalf("Validate valid pack failed: %v", err)
	}
	if err := (notifspi.InboxTemplatePack{Name: "missing-fs"}).Validate(); !errors.Is(err, notifspi.ErrInvalidInboxTemplatePack) {
		t.Fatalf("expected ErrInvalidInboxTemplatePack for nil FS, got %v", err)
	}
	if err := (notifspi.InboxTemplatePack{
		Name:        "catalog-only-with-ids",
		CatalogFS:   fstest.MapFS{"locales/en-US.json": {Data: []byte(`{"k":"v"}`)}},
		TemplateIDs: []string{"inbox.missing.v1"},
	}).Validate(); !errors.Is(err, notifspi.ErrInvalidInboxTemplatePack) {
		t.Fatalf("expected ErrInvalidInboxTemplatePack when TemplateIDs declared without TemplatesFS, got %v", err)
	}
	if err := (notifspi.InboxTemplatePack{
		Name:        "missing-sample-payload",
		TemplatesFS: fstest.MapFS{"inbox.ext.v1.title.tmpl": {Data: []byte("Hi")}, "inbox.ext.v1.body.tmpl": {Data: []byte("Body")}},
		TemplateIDs: []string{"inbox.ext.v1"},
	}).Validate(); !errors.Is(err, notifspi.ErrInvalidInboxTemplatePack) {
		t.Fatalf("expected ErrInvalidInboxTemplatePack when SamplePayloads omits declared template, got %v", err)
	}
	if err := (notifspi.InboxTemplatePack{
		Name:           "orphan-sample-payload",
		TemplatesFS:    fstest.MapFS{"inbox.ext.v1.title.tmpl": {Data: []byte("Hi")}, "inbox.ext.v1.body.tmpl": {Data: []byte("Body")}},
		TemplateIDs:    []string{"inbox.ext.v1"},
		SamplePayloads: map[string]any{"inbox.ext.v1": map[string]any{}, "inbox.orphan.v1": map[string]any{}},
	}).Validate(); !errors.Is(err, notifspi.ErrInvalidInboxTemplatePack) {
		t.Fatalf("expected ErrInvalidInboxTemplatePack for orphan SamplePayloads key, got %v", err)
	}

	ext := notifspi.MergeExtensions(
		notifspi.Extension{
			InboxTemplatePacks: []notifspi.InboxTemplatePack{pack},
			ExtraChannels:      []notifspi.PreferenceChannel{{Channel: "digest", DefaultEnabled: true}},
		},
		notifspi.Extension{
			ExtraCategories: []notifspi.CategorySpec{{Category: "EXT_NOTICE", OptOutPolicy: notifpub.OptOutConfigurable}},
		},
	)
	if len(ext.InboxTemplatePacks) != 1 || len(ext.ExtraCategories) != 1 || len(ext.ExtraChannels) != 1 {
		t.Fatalf("unexpected merged extension: %+v", ext)
	}
}

func TestInboxTemplateSpecRenderFromJSONAndParams(t *testing.T) {
	t.Parallel()

	type typedPayload struct {
		Code string `json:"code"`
		Qty  int    `json:"qty"`
	}

	if !notifspi.ValidTemplateID("inbox.security_alert.v1") || !notifspi.ValidTemplateID("a1") {
		t.Fatal("expected canonical template IDs to be valid")
	}
	for _, bad := range []string{"", " ", "a", "Inbox.Upper.v1", ".leading-dot", "has space"} {
		if notifspi.ValidTemplateID(bad) {
			t.Fatalf("expected template ID %q to be rejected", bad)
		}
	}

	typedSpec := notifspi.InboxTemplateSpec{
		ID:         "inbox.typed_demo.v1",
		DecodeJSON: notifspi.JSONDecoder[typedPayload](),
		Render: func(locale string, payload any) (notifspi.RenderedInboxItem, error) {
			p, ok := payload.(typedPayload)
			if !ok {
				return notifspi.RenderedInboxItem{}, errors.New("unexpected payload type")
			}
			return notifspi.RenderedInboxItem{Title: locale + ":" + p.Code, Body: "ok"}, nil
		},
	}

	raw, err := notifspi.MarshalInboxParams(typedPayload{Code: "SEC-7", Qty: 2})
	if err != nil {
		t.Fatalf("MarshalInboxParams(typedPayload) failed: %v", err)
	}
	rendered, err := typedSpec.RenderFromJSON("zh-CN", raw)
	if err != nil || rendered.Title != "zh-CN:SEC-7" || rendered.Body != "ok" {
		t.Fatalf("typed RenderFromJSON = (%+v, %v)", rendered, err)
	}

	// Dynamic pack specs omit DecodeJSON and receive map[string]any from JSON object bytes.
	dynamicSpec := notifspi.InboxTemplateSpec{
		ID: "inbox.dynamic_demo.v1",
		Render: func(locale string, payload any) (notifspi.RenderedInboxItem, error) {
			m, ok := payload.(map[string]any)
			if !ok {
				return notifspi.RenderedInboxItem{}, errors.New("expected map[string]any")
			}
			code, _ := m["code"].(string)
			return notifspi.RenderedInboxItem{Title: locale + ":" + code, Body: "dynamic"}, nil
		},
	}
	dynRendered, err := dynamicSpec.RenderFromJSON("ja-JP", raw)
	if err != nil || dynRendered.Title != "ja-JP:SEC-7" || dynRendered.Body != "dynamic" {
		t.Fatalf("dynamic RenderFromJSON = (%+v, %v)", dynRendered, err)
	}

	// Non-object JSON and invalid bytes must fail with ErrInvalidTemplateParams.
	for _, badJSON := range [][]byte{nil, []byte(""), []byte("null"), []byte("[]"), []byte(`"str"`), []byte("123"), []byte("{bad")} {
		if _, decErr := dynamicSpec.DecodeParams(badJSON); !errors.Is(decErr, notifspi.ErrInvalidTemplateParams) {
			t.Fatalf("DecodeParams(%q) err = %v, want ErrInvalidTemplateParams", string(badJSON), decErr)
		}
	}
	for _, badPayload := range []any{nil, "plain-string", []int{1, 2}, 42} {
		if _, encErr := notifspi.MarshalInboxParams(badPayload); !errors.Is(encErr, notifspi.ErrInvalidTemplateParams) {
			t.Fatalf("MarshalInboxParams(%#v) err = %v, want ErrInvalidTemplateParams", badPayload, encErr)
		}
	}
	oversized := map[string]string{"blob": strings.Repeat("x", notifspi.MaxInboxTemplateParamsBytes)}
	if _, encErr := notifspi.MarshalInboxParams(oversized); !errors.Is(encErr, notifspi.ErrInvalidTemplateParams) {
		t.Fatalf("MarshalInboxParams(oversized) err = %v, want ErrInvalidTemplateParams", encErr)
	}
	oversizedRaw := []byte(`{"blob":"` + strings.Repeat("x", notifspi.MaxInboxTemplateParamsBytes) + `"}`)
	if _, decErr := dynamicSpec.DecodeParams(oversizedRaw); !errors.Is(decErr, notifspi.ErrInvalidTemplateParams) {
		t.Fatalf("DecodeParams(oversized) err = %v, want ErrInvalidTemplateParams", decErr)
	}
	if _, regErr := notifspi.NewInboxTemplateRegistry(notifspi.InboxTemplateSpec{
		ID:     "Invalid.Upper",
		Render: func(string, any) (notifspi.RenderedInboxItem, error) { return notifspi.RenderedInboxItem{}, nil },
	}); !errors.Is(regErr, notifspi.ErrInvalidTemplate) {
		t.Fatalf("expected ErrInvalidTemplate for uppercase ID, got %v", regErr)
	}
}
