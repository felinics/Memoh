// Package spi defines neutral service-provider extension points for the OSS personal inbox
// and 4NF notification preference domain.
package spi

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"

	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
)

// MaxInboxTemplateParamsBytes bounds the serialized JSON size of persisted inbox template_params (32 KiB)
// to prevent memory/storage amplification during write-time encoding and read-time decoding.
const MaxInboxTemplateParamsBytes = 32 * 1024

var (
	// ErrInvalidTemplate indicates an inbox template specification is missing required metadata or callbacks.
	ErrInvalidTemplate = errors.New("notifications spi: invalid inbox template spec")
	// ErrInvalidTemplateParams indicates persisted or supplied inbox template parameters are not a valid JSON object.
	ErrInvalidTemplateParams = errors.New("notifications spi: invalid inbox template params")
	// ErrDuplicateTemplate indicates an inbox template ID has already been registered.
	ErrDuplicateTemplate = errors.New("notifications spi: inbox template already registered")
	// ErrInvalidCategory indicates a notification category specification has an invalid name or opt-out policy.
	ErrInvalidCategory = errors.New("notifications spi: invalid category spec")
	// ErrDuplicateCategory indicates a notification category has already been registered.
	ErrDuplicateCategory = errors.New("notifications spi: category already registered")
	// ErrInvalidChannel indicates a preference channel specification has an invalid channel identifier.
	ErrInvalidChannel = errors.New("notifications spi: invalid preference channel")
	// ErrDuplicateChannel indicates a preference channel has already been registered.
	ErrDuplicateChannel = errors.New("notifications spi: preference channel already registered")

	templateIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,127}$`)
)

// RenderedInboxItem holds localized plain-text output for a personal in-app inbox item.
type RenderedInboxItem struct {
	// Title is the rendered localized inbox headline.
	Title string
	// Body is the rendered localized plain-text inbox message body.
	Body string
}

// InboxTemplateSpec registers one open-set personal inbox template rendered at write time
// and optionally re-rendered at read time from persisted JSON object parameters.
type InboxTemplateSpec struct {
	// ID is the stable versioned inbox template identifier (for example inbox.security_alert.v1).
	ID string
	// Render produces localized plain-text inbox content for locale and a template payload.
	Render func(locale string, payload any) (RenderedInboxItem, error)
	// DecodeJSON optionally unmarshals persisted JSON object bytes into the typed payload expected by Render
	// for read-time re-rendering. When nil, DecodeParams decodes JSON object bytes into map[string]any,
	// matching dynamic InboxTemplatePack templates.
	DecodeJSON func(raw []byte) (any, error)
	// SamplePayload optionally supplies the sample payload used during startup smoke rendering.
	SamplePayload any
}

// InboxTemplateRegistry is an open-set, concurrency-safe registry of personal inbox templates keyed by ID.
type InboxTemplateRegistry struct {
	mu        sync.RWMutex
	templates map[string]InboxTemplateSpec
}

// PreferenceChannel declares one delivery channel registered in the 4NF preference system.
type PreferenceChannel struct {
	// Channel is the canonical lowercase channel identifier (for example "in_app").
	Channel notifpub.Channel
	// DefaultEnabled is the fallback enabled state when a category does not specify an explicit channel default.
	DefaultEnabled bool
}

// ChannelRegistry is an open-set, concurrency-safe registry of preference channels.
type ChannelRegistry struct {
	mu       sync.RWMutex
	channels map[notifpub.Channel]PreferenceChannel
}

// CategorySpec declares the authoritative opt-out policy and optional per-channel defaults for one category.
type CategorySpec struct {
	// Category is the canonical uppercase category identifier.
	Category notifpub.Category
	// OptOutPolicy declares whether recipients are required to receive this category or may configure it.
	OptOutPolicy notifpub.OptOutPolicy
	// DefaultChannels optionally overrides default enabled states for specific channels.
	// Omitted channels inherit PreferenceChannel.DefaultEnabled.
	DefaultChannels map[notifpub.Channel]bool
}

// CategoryRegistry is the single authoritative, concurrency-safe registry of notification categories
// and their opt-out policies.
type CategoryRegistry struct {
	mu         sync.RWMutex
	categories map[notifpub.Category]CategorySpec
}

// ValidTemplateID reports whether id matches the canonical inbox template identifier syntax
// enforced by public.notif_inbox_items (^[a-z0-9][a-z0-9._-]{1,127}$).
func ValidTemplateID(id string) bool {
	return templateIDPattern.MatchString(strings.TrimSpace(id))
}

// JSONDecoder constructs a typed InboxTemplateSpec.DecodeJSON callback that unmarshals
// persisted JSON object bytes into a value of type T using encoding/json/v2.
func JSONDecoder[T any]() func([]byte) (any, error) {
	return func(raw []byte) (any, error) {
		var dst T
		if err := json.Unmarshal(raw, &dst); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidTemplateParams, err)
		}
		return dst, nil
	}
}

// MarshalInboxParams serializes payload into canonical JSON object bytes suitable for persisting
// in public.notif_inbox_items.template_params, enforcing MaxInboxTemplateParamsBytes.
func MarshalInboxParams(payload any) ([]byte, error) {
	if payload == nil {
		return nil, fmt.Errorf("%w: nil payload", ErrInvalidTemplateParams)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidTemplateParams, err)
	}
	if len(raw) > MaxInboxTemplateParamsBytes {
		return nil, fmt.Errorf("%w: encoded payload exceeds %d bytes", ErrInvalidTemplateParams, MaxInboxTemplateParamsBytes)
	}
	v := jsontext.Value(raw)
	if !v.IsValid() || v.Kind() != '{' {
		return nil, fmt.Errorf("%w: encoded payload must be a JSON object", ErrInvalidTemplateParams)
	}
	return raw, nil
}

// DecodeParams validates that raw is a bounded JSON object and decodes it into the payload expected by s.Render.
// When s.DecodeJSON is nil, raw is unmarshaled into map[string]any.
func (s InboxTemplateSpec) DecodeParams(raw []byte) (any, error) {
	if len(raw) > MaxInboxTemplateParamsBytes {
		return nil, fmt.Errorf("%w: template params exceed %d bytes", ErrInvalidTemplateParams, MaxInboxTemplateParamsBytes)
	}
	v := jsontext.Value(raw)
	if !v.IsValid() || v.Kind() != '{' {
		return nil, fmt.Errorf("%w: template params must be a JSON object", ErrInvalidTemplateParams)
	}
	if s.DecodeJSON != nil {
		return s.DecodeJSON(raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidTemplateParams, err)
	}
	return out, nil
}

// RenderFromJSON decodes persisted JSON object bytes via DecodeParams and renders the template for locale.
func (s InboxTemplateSpec) RenderFromJSON(locale string, rawParams []byte) (RenderedInboxItem, error) {
	if s.Render == nil {
		return RenderedInboxItem{}, fmt.Errorf("%w: nil Render for %q", ErrInvalidTemplate, s.ID)
	}
	payload, err := s.DecodeParams(rawParams)
	if err != nil {
		return RenderedInboxItem{}, err
	}
	return s.Render(locale, payload)
}

// NewInboxTemplateRegistry constructs an InboxTemplateRegistry and registers any initial specs.
func NewInboxTemplateRegistry(specs ...InboxTemplateSpec) (*InboxTemplateRegistry, error) {
	reg := &InboxTemplateRegistry{templates: make(map[string]InboxTemplateSpec, len(specs))}
	for _, spec := range specs {
		if err := reg.Register(spec); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// Register validates and stores spec under its normalized template ID.
func (r *InboxTemplateRegistry) Register(spec InboxTemplateSpec) error {
	id := strings.TrimSpace(spec.ID)
	if !ValidTemplateID(id) {
		return fmt.Errorf("%w: invalid template ID %q", ErrInvalidTemplate, spec.ID)
	}
	if spec.Render == nil {
		return fmt.Errorf("%w: nil Render for %q", ErrInvalidTemplate, id)
	}
	spec.ID = id

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.templates[id]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateTemplate, id)
	}
	r.templates[id] = spec
	return nil
}

// MustRegister registers spec and panics if registration fails.
func (r *InboxTemplateRegistry) MustRegister(spec InboxTemplateSpec) {
	if err := r.Register(spec); err != nil {
		panic(err)
	}
}

// Lookup retrieves the InboxTemplateSpec registered under id.
func (r *InboxTemplateRegistry) Lookup(id string) (InboxTemplateSpec, bool) {
	if r == nil {
		return InboxTemplateSpec{}, false
	}
	r.mu.RLock()
	spec, ok := r.templates[strings.TrimSpace(id)]
	r.mu.RUnlock()
	return spec, ok
}

// List returns all registered InboxTemplateSpecs sorted by ID.
func (r *InboxTemplateRegistry) List() []InboxTemplateSpec {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	out := make([]InboxTemplateSpec, 0, len(r.templates))
	for _, spec := range r.templates {
		out = append(out, spec)
	}
	r.mu.RUnlock()

	slices.SortFunc(out, func(a, b InboxTemplateSpec) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

// NewChannelRegistry constructs a ChannelRegistry and registers any initial PreferenceChannels.
func NewChannelRegistry(channels ...PreferenceChannel) (*ChannelRegistry, error) {
	reg := &ChannelRegistry{channels: make(map[notifpub.Channel]PreferenceChannel, len(channels))}
	for _, ch := range channels {
		if err := reg.Register(ch); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// Register validates and stores ch under its normalized lowercase channel identifier.
func (r *ChannelRegistry) Register(ch PreferenceChannel) error {
	key := normalizeChannel(ch.Channel)
	if !key.Valid() {
		return fmt.Errorf("%w: %q", ErrInvalidChannel, ch.Channel)
	}
	ch.Channel = key

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.channels[key]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateChannel, key)
	}
	r.channels[key] = ch
	return nil
}

// MustRegister registers ch and panics if registration fails.
func (r *ChannelRegistry) MustRegister(ch PreferenceChannel) {
	if err := r.Register(ch); err != nil {
		panic(err)
	}
}

// Lookup retrieves the PreferenceChannel registered for channel.
func (r *ChannelRegistry) Lookup(channel notifpub.Channel) (PreferenceChannel, bool) {
	if r == nil {
		return PreferenceChannel{}, false
	}
	r.mu.RLock()
	ch, ok := r.channels[normalizeChannel(channel)]
	r.mu.RUnlock()
	return ch, ok
}

// Valid reports whether channel is registered in r.
func (r *ChannelRegistry) Valid(channel notifpub.Channel) bool {
	_, ok := r.Lookup(channel)
	return ok
}

// List returns all registered PreferenceChannels sorted by channel identifier.
func (r *ChannelRegistry) List() []PreferenceChannel {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	out := make([]PreferenceChannel, 0, len(r.channels))
	for _, ch := range r.channels {
		out = append(out, ch)
	}
	r.mu.RUnlock()

	slices.SortFunc(out, func(a, b PreferenceChannel) int {
		return cmp.Compare(a.Channel, b.Channel)
	})
	return out
}

// Channels returns the sorted list of registered channel identifiers.
func (r *ChannelRegistry) Channels() []notifpub.Channel {
	list := r.List()
	out := make([]notifpub.Channel, 0, len(list))
	for _, item := range list {
		out = append(out, item.Channel)
	}
	return out
}

// DefaultChannelEnabled resolves the default enabled state for ch on spec.
// Required categories always default to enabled across every channel.
func (s CategorySpec) DefaultChannelEnabled(ch PreferenceChannel) bool {
	if s.OptOutPolicy == notifpub.OptOutRequired {
		return true
	}
	if enabled, ok := s.DefaultChannels[normalizeChannel(ch.Channel)]; ok {
		return enabled
	}
	return ch.DefaultEnabled
}

// NewCategoryRegistry constructs a CategoryRegistry and registers any initial specs.
func NewCategoryRegistry(specs ...CategorySpec) (*CategoryRegistry, error) {
	reg := &CategoryRegistry{categories: make(map[notifpub.Category]CategorySpec, len(specs))}
	for _, spec := range specs {
		if err := reg.Register(spec); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// Register validates and stores spec under its canonical uppercase category identifier.
func (r *CategoryRegistry) Register(spec CategorySpec) error {
	cat := normalizeCategory(spec.Category)
	if !cat.Valid() {
		return fmt.Errorf("%w: invalid category %q", ErrInvalidCategory, spec.Category)
	}
	policy := spec.OptOutPolicy
	if policy == "" {
		policy = notifpub.OptOutConfigurable
	}
	if !policy.Valid() {
		return fmt.Errorf("%w: invalid opt-out policy %q for %q", ErrInvalidCategory, spec.OptOutPolicy, cat)
	}
	defaults := make(map[notifpub.Channel]bool, len(spec.DefaultChannels))
	for ch, enabled := range spec.DefaultChannels {
		normCh := normalizeChannel(ch)
		if !normCh.Valid() {
			return fmt.Errorf("%w: invalid default channel %q for %q", ErrInvalidCategory, ch, cat)
		}
		defaults[normCh] = enabled
	}
	spec.Category = cat
	spec.OptOutPolicy = policy
	spec.DefaultChannels = defaults

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.categories[cat]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateCategory, cat)
	}
	r.categories[cat] = spec
	return nil
}

// MustRegister registers spec and panics if registration fails.
func (r *CategoryRegistry) MustRegister(spec CategorySpec) {
	if err := r.Register(spec); err != nil {
		panic(err)
	}
}

// Lookup retrieves a cloned CategorySpec registered for category.
func (r *CategoryRegistry) Lookup(category notifpub.Category) (CategorySpec, bool) {
	if r == nil {
		return CategorySpec{}, false
	}
	r.mu.RLock()
	spec, ok := r.categories[normalizeCategory(category)]
	r.mu.RUnlock()
	if !ok {
		return CategorySpec{}, false
	}
	spec.DefaultChannels = maps.Clone(spec.DefaultChannels)
	return spec, true
}

// Valid reports whether category is registered in r.
func (r *CategoryRegistry) Valid(category notifpub.Category) bool {
	_, ok := r.Lookup(category)
	return ok
}

// IsRequired reports whether category is registered with OptOutRequired policy.
func (r *CategoryRegistry) IsRequired(category notifpub.Category) bool {
	spec, ok := r.Lookup(category)
	return ok && spec.OptOutPolicy == notifpub.OptOutRequired
}

// List returns cloned CategorySpecs sorted by category identifier.
func (r *CategoryRegistry) List() []CategorySpec {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	out := make([]CategorySpec, 0, len(r.categories))
	for _, spec := range r.categories {
		cp := spec
		cp.DefaultChannels = maps.Clone(spec.DefaultChannels)
		out = append(out, cp)
	}
	r.mu.RUnlock()

	slices.SortFunc(out, func(a, b CategorySpec) int {
		return cmp.Compare(a.Category, b.Category)
	})
	return out
}

func normalizeCategory(cat notifpub.Category) notifpub.Category {
	return notifpub.Category(strings.ToUpper(strings.TrimSpace(string(cat))))
}

func normalizeChannel(ch notifpub.Channel) notifpub.Channel {
	return notifpub.Channel(strings.ToLower(strings.TrimSpace(string(ch))))
}
