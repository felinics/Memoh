package wire

import (
	"encoding/json/jsontext"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
)

const (
	modelsDevKeyModels       = "models"
	modelsDevKeyName         = "name"
	modelsDevKeyLimit        = "limit"
	modelsDevKeyContext      = "context"
	modelsDevKeyInput        = "input"
	modelsDevKeyOutput       = "output"
	modelsDevKeyCapabilities = "capabilities"
	modelsDevKeyTools        = "tools"
	modelsDevKeyReasoning    = "reasoning"
	modelsDevKeySupported    = "supported"
	modelsDevKeyEffort       = "effort"
	modelsDevKeyDefault      = "default"
	modelsDevKeyType         = "type"
	modelsDevKeyValue        = "value"
	modelsDevKeyModalities   = "modalities"
	modelsDevImageModality   = "image"
	modelsDevImagePrefix     = "image/"
	modelsDevVendorOpenAI    = "openai"
	modelsDevVendorGoogle    = "google"
	modelsDevVendorDeepSeek  = "deepseek"
	modelsDevVendorAnthropic = "anthropic"
)

var officialReferenceVendors = map[string]struct{}{
	modelsDevVendorOpenAI:    {},
	modelsDevVendorGoogle:    {},
	modelsDevVendorDeepSeek:  {},
	modelsDevVendorAnthropic: {},
}

type fullReferenceDecoder struct {
	dec             *jsontext.Decoder
	wanted          map[string]struct{}
	seenVendors     map[string]struct{}
	officialSeen    map[string]struct{}
	officialBuckets map[string]*referenceSlugBucket
	fallbackBuckets map[string]*referenceSlugBucket
	fallbackFailed  bool
}

type parsedReferenceRow struct {
	displayName       *string
	contextWindow     *int64
	inputTokenLimit   *int64
	maxOutputTokens   *int64
	supportsTools     *bool
	supportsReasoning *bool
	supportsVision    *bool
	effortLevels      *[]string
	defaultEffort     *string
}

type vendorReferenceRow struct {
	vendor string
	row    parsedReferenceRow
}

type referenceSlugBucket struct {
	failed  bool
	entries []vendorReferenceRow
}

// Schema errors inside one wanted row invalidate only that slug after
// consuming its value. Syntax and I/O errors escape to fail the whole fetch.
type referenceRowParser struct {
	dec               *jsontext.Decoder
	valid             bool
	displayName       *string
	contextWindow     *int64
	inputTokenLimit   *int64
	maxOutputTokens   *int64
	supportsTools     *bool
	supportsReasoning *bool
	supportsVision    *bool
	effortLevels      *[]string
	defaultEffort     *string
}

type reasoningDefaultState struct {
	defType         string
	rawVal          string
	hasType         bool
	hasStringVal    bool
	hasNonStringVal bool
}

func decodeModelsDevV2(r io.Reader, wanted map[string]struct{}, source string) (domain.ReferenceResult, error) {
	// Allow duplicate names in the lexer so scoped checks can isolate
	// single-row and fallback-vendor errors instead of aborting the whole read.
	dec := jsontext.NewDecoder(r, jsontext.AllowDuplicateNames(true))
	start, err := dec.ReadToken()
	if err != nil || start.Kind() != '{' {
		return nil, errors.New("expected reference catalog object")
	}
	var result domain.ReferenceResult
	if source != "" {
		result, err = decodeSingleVendorCatalog(dec, wanted, source)
	} else {
		result, err = decodeFullReferenceCatalog(dec, wanted)
	}
	if err != nil {
		return nil, err
	}
	if _, err = dec.ReadToken(); err != nil {
		return nil, err
	}
	if _, err = dec.ReadToken(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("unexpected trailing reference catalog document")
		}
		return nil, err
	}
	return result, nil
}

func decodeFullReferenceCatalog(dec *jsontext.Decoder, wanted map[string]struct{}) (domain.ReferenceResult, error) {
	state := fullReferenceDecoder{
		dec:             dec,
		wanted:          wanted,
		seenVendors:     make(map[string]struct{}),
		officialSeen:    make(map[string]struct{}, len(officialReferenceVendors)),
		officialBuckets: make(map[string]*referenceSlugBucket),
		fallbackBuckets: make(map[string]*referenceSlugBucket),
	}
	for dec.PeekKind() != '}' {
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		if err = state.readVendor(tok.String()); err != nil {
			return nil, err
		}
	}
	if len(state.officialSeen) != len(officialReferenceVendors) {
		return nil, errors.New("missing official reference vendor")
	}
	return resolveReferenceBuckets(wanted, state.officialBuckets, state.fallbackBuckets, state.fallbackFailed), nil
}

func (d *fullReferenceDecoder) readVendor(vendor string) error {
	if _, isOfficial := officialReferenceVendors[vendor]; isOfficial {
		if _, dup := d.seenVendors[vendor]; dup {
			return errors.New("duplicate official reference vendor")
		}
		d.seenVendors[vendor] = struct{}{}
		d.officialSeen[vendor] = struct{}{}
		return readStrictVendor(d.dec, vendor, d.wanted, d.officialBuckets)
	}
	if _, dup := d.seenVendors[vendor]; dup || d.fallbackFailed {
		d.fallbackFailed = true
		return d.dec.SkipValue()
	}
	d.seenVendors[vendor] = struct{}{}
	ok, err := readFallbackVendor(d.dec, vendor, d.wanted, d.fallbackBuckets)
	if err != nil {
		return err
	}
	if !ok {
		d.fallbackFailed = true
	}
	return nil
}

func decodeSingleVendorCatalog(
	dec *jsontext.Decoder,
	wanted map[string]struct{},
	source string,
) (domain.ReferenceResult, error) {
	seenSource := false
	buckets := make(map[string]*referenceSlugBucket)
	for dec.PeekKind() != '}' {
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		vendor := tok.String()
		if vendor != source {
			if err = dec.SkipValue(); err != nil {
				return nil, err
			}
			continue
		}
		if seenSource {
			return nil, errors.New("duplicate selected reference vendor")
		}
		seenSource = true
		if err = readStrictVendor(dec, vendor, wanted, buckets); err != nil {
			return nil, err
		}
	}
	return resolveReferenceBuckets(wanted, buckets, nil, false), nil
}

func readStrictVendor(
	dec *jsontext.Decoder,
	vendor string,
	wanted map[string]struct{},
	buckets map[string]*referenceSlugBucket,
) error {
	if dec.PeekKind() != '{' {
		return errors.New("expected reference vendor object")
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	seenFields := make(map[string]struct{})
	modelsSeen := false
	for dec.PeekKind() != '}' {
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		field := tok.String()
		if _, dup := seenFields[field]; dup {
			return errors.New("duplicate field in reference vendor")
		}
		seenFields[field] = struct{}{}
		if field == modelsDevKeyModels {
			modelsSeen = true
			if err = readVendorModels(dec, vendor, wanted, buckets); err != nil {
				return err
			}
			continue
		}
		if err = dec.SkipValue(); err != nil {
			return err
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	if !modelsSeen {
		return errors.New("missing models object in reference vendor")
	}
	return nil
}

func readFallbackVendor(
	dec *jsontext.Decoder,
	vendor string,
	wanted map[string]struct{},
	buckets map[string]*referenceSlugBucket,
) (bool, error) {
	if dec.PeekKind() != '{' {
		return false, dec.SkipValue()
	}
	if _, err := dec.ReadToken(); err != nil {
		return false, err
	}
	seenFields := make(map[string]struct{})
	staged := make(map[string]*referenceSlugBucket)
	valid, modelsSeen := true, false
	for dec.PeekKind() != '}' {
		tok, err := dec.ReadToken()
		if err != nil {
			return false, err
		}
		field := tok.String()
		if _, dup := seenFields[field]; dup {
			valid = false
		}
		seenFields[field] = struct{}{}
		if err = readFallbackVendorField(dec, vendor, field, wanted, staged, &valid, &modelsSeen); err != nil {
			return false, err
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return false, err
	}
	if !valid || !modelsSeen {
		return false, nil
	}
	for id, vendorBucket := range staged {
		getOrCreateBucket(buckets, id).mergeFrom(vendorBucket)
	}
	return true, nil
}

func readFallbackVendorField(
	dec *jsontext.Decoder,
	vendor, field string,
	wanted map[string]struct{},
	staged map[string]*referenceSlugBucket,
	valid, modelsSeen *bool,
) error {
	if field != modelsDevKeyModels {
		return dec.SkipValue()
	}
	if *modelsSeen || dec.PeekKind() != '{' {
		*valid = false
		return dec.SkipValue()
	}
	*modelsSeen = true
	return readVendorModels(dec, vendor, wanted, staged)
}

func readVendorModels(
	dec *jsontext.Decoder,
	vendor string,
	wanted map[string]struct{},
	buckets map[string]*referenceSlugBucket,
) error {
	if dec.PeekKind() != '{' {
		return errors.New("expected reference models object")
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	seenWanted := make(map[string]struct{})
	for dec.PeekKind() != '}' {
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		id := tok.String()
		if _, need := wanted[id]; !need {
			if err = dec.SkipValue(); err != nil {
				return err
			}
			continue
		}
		bucket := getOrCreateBucket(buckets, id)
		if _, dup := seenWanted[id]; dup {
			bucket.markFailed()
			if err = dec.SkipValue(); err != nil {
				return err
			}
			continue
		}
		seenWanted[id] = struct{}{}
		row, ok, rowErr := parseReferenceRow(dec)
		if rowErr != nil {
			return rowErr
		}
		if !ok {
			bucket.markFailed()
		} else {
			bucket.add(vendor, row)
		}
	}
	_, err := dec.ReadToken()
	return err
}

func resolveReferenceBuckets(
	wanted map[string]struct{},
	officialBuckets, fallbackBuckets map[string]*referenceSlugBucket,
	fallbackFailed bool,
) domain.ReferenceResult {
	result := make(domain.ReferenceResult)
	for id := range wanted {
		if bucket, ok := officialBuckets[id]; ok {
			result[id] = bucket.resolve()
			continue
		}
		if fallbackFailed {
			result[id] = nil
			continue
		}
		if bucket, ok := fallbackBuckets[id]; ok {
			result[id] = bucket.resolve()
		}
	}
	return result
}

func getOrCreateBucket(buckets map[string]*referenceSlugBucket, id string) *referenceSlugBucket {
	bucket, ok := buckets[id]
	if !ok {
		bucket = new(referenceSlugBucket)
		buckets[id] = bucket
	}
	return bucket
}

func (b *referenceSlugBucket) markFailed() {
	b.failed = true
}

func (b *referenceSlugBucket) add(vendor string, row parsedReferenceRow) {
	if !b.failed {
		b.entries = append(b.entries, vendorReferenceRow{vendor: vendor, row: row})
	}
}

func (b *referenceSlugBucket) mergeFrom(other *referenceSlugBucket) {
	if other.failed {
		b.failed = true
	} else if !b.failed {
		b.entries = append(b.entries, other.entries...)
	}
}

func (b *referenceSlugBucket) resolve() *domain.ReferenceFields {
	if b.failed {
		return nil
	}
	ctxWin := mergeEqualField(b.entries, func(r parsedReferenceRow) *int64 { return r.contextWindow })
	inputLim := mergeEqualField(b.entries, func(r parsedReferenceRow) *int64 { return r.inputTokenLimit })
	maxOut := mergeEqualField(b.entries, func(r parsedReferenceRow) *int64 { return r.maxOutputTokens })
	if ctxWin != nil {
		if inputLim != nil && *inputLim > *ctxWin {
			inputLim = nil
		}
		if maxOut != nil && *maxOut > *ctxWin {
			maxOut = nil
		}
	}
	efforts := b.mergeEfforts()
	defaultEffort := mergeEqualField(b.entries, func(r parsedReferenceRow) *string { return r.defaultEffort })
	if defaultEffort != nil && (efforts == nil || !slices.Contains(*efforts, *defaultEffort)) {
		defaultEffort = nil
	}
	return &domain.ReferenceFields{
		DisplayName:       mergeEqualField(b.entries, func(r parsedReferenceRow) *string { return r.displayName }),
		ContextWindow:     ctxWin,
		InputTokenLimit:   inputLim,
		MaxOutputTokens:   maxOut,
		SupportsTools:     mergeEqualField(b.entries, func(r parsedReferenceRow) *bool { return r.supportsTools }),
		SupportsReasoning: mergeEqualField(b.entries, func(r parsedReferenceRow) *bool { return r.supportsReasoning }),
		SupportsVision:    mergeEqualField(b.entries, func(r parsedReferenceRow) *bool { return r.supportsVision }),
		EffortLevels:      efforts,
		DefaultEffort:     defaultEffort,
	}
}

func (b *referenceSlugBucket) mergeEfforts() *[]string {
	var bestVendor string
	var bestOrder []string
	var agreedSet map[string]struct{}
	hasAgreed := false
	for _, entry := range b.entries {
		if entry.row.effortLevels == nil {
			continue
		}
		levels := *entry.row.effortLevels
		currentSet := stringSet(levels)
		if !hasAgreed {
			hasAgreed = true
			agreedSet = currentSet
			bestVendor = entry.vendor
			bestOrder = levels
			continue
		}
		if !equalStringSets(agreedSet, currentSet) {
			return nil
		}
		if entry.vendor < bestVendor {
			bestVendor = entry.vendor
			bestOrder = levels
		}
	}
	if !hasAgreed {
		return nil
	}
	out := slices.Clone(bestOrder)
	if out == nil {
		out = []string{}
	}
	return &out
}

func mergeEqualField[T comparable](entries []vendorReferenceRow, get func(parsedReferenceRow) *T) *T {
	var agreed *T
	for _, entry := range entries {
		val := get(entry.row)
		if val == nil {
			continue
		}
		if agreed == nil {
			agreed = new(*val)
			continue
		}
		if *agreed != *val {
			return nil
		}
	}
	return agreed
}

func stringSet(values []string) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for _, v := range values {
		out[v] = struct{}{}
	}
	return out
}

func equalStringSets(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func parseReferenceRow(dec *jsontext.Decoder) (parsedReferenceRow, bool, error) {
	p := referenceRowParser{dec: dec, valid: true}
	if err := p.readObject(p.readRowField); err != nil {
		return parsedReferenceRow{}, false, err
	}
	if !p.valid {
		return parsedReferenceRow{}, false, nil
	}
	return parsedReferenceRow{
		displayName:       p.displayName,
		contextWindow:     p.contextWindow,
		inputTokenLimit:   p.inputTokenLimit,
		maxOutputTokens:   p.maxOutputTokens,
		supportsTools:     p.supportsTools,
		supportsReasoning: p.supportsReasoning,
		supportsVision:    p.supportsVision,
		effortLevels:      p.effortLevels,
		defaultEffort:     p.defaultEffort,
	}, true, nil
}

func (p *referenceRowParser) readRowField(key string) error {
	switch key {
	case modelsDevKeyName:
		return p.readName()
	case modelsDevKeyLimit:
		return p.readLimits()
	case modelsDevKeyCapabilities:
		return p.readCapabilities()
	case modelsDevKeyModalities:
		return p.readModalities()
	default:
		return p.dec.SkipValue()
	}
}

func (p *referenceRowParser) readObject(visit func(key string) error) error {
	if p.dec.PeekKind() != '{' {
		p.valid = false
		return p.dec.SkipValue()
	}
	if _, err := p.dec.ReadToken(); err != nil {
		return err
	}
	seen := make(map[string]struct{})
	for p.dec.PeekKind() != '}' {
		tok, err := p.dec.ReadToken()
		if err != nil {
			return err
		}
		key := tok.String()
		if _, dup := seen[key]; dup {
			p.valid = false
		}
		seen[key] = struct{}{}
		if err = visit(key); err != nil {
			return err
		}
	}
	_, err := p.dec.ReadToken()
	return err
}

func (p *referenceRowParser) readName() error {
	if p.dec.PeekKind() != '"' {
		p.valid = false
		return p.dec.SkipValue()
	}
	tok, err := p.dec.ReadToken()
	if err != nil {
		return err
	}
	if name, valErr := domain.ValidateDisplayName(tok.String()); valErr == nil {
		p.displayName = new(name)
	}
	return nil
}

func (p *referenceRowParser) readLimits() error {
	return p.readObject(func(key string) error {
		switch key {
		case modelsDevKeyContext:
			return p.readPositiveInt64(true, &p.contextWindow)
		case modelsDevKeyInput:
			return p.readPositiveInt64(true, &p.inputTokenLimit)
		case modelsDevKeyOutput:
			return p.readPositiveInt64(false, &p.maxOutputTokens)
		default:
			return p.dec.SkipValue()
		}
	})
}

func (p *referenceRowParser) readPositiveInt64(isWindow bool, dst **int64) error {
	val, ok, err := decodePositiveInt64(p.dec, isWindow)
	if err != nil {
		return err
	}
	if !ok {
		p.valid = false
		return nil
	}
	*dst = new(val)
	return nil
}

func (p *referenceRowParser) readBool(dst **bool) error {
	kind := p.dec.PeekKind()
	if kind != 't' && kind != 'f' {
		p.valid = false
		return p.dec.SkipValue()
	}
	tok, err := p.dec.ReadToken()
	if err != nil {
		return err
	}
	*dst = new(tok.Bool())
	return nil
}

func (p *referenceRowParser) readCapabilities() error {
	return p.readObject(func(key string) error {
		switch key {
		case modelsDevKeyTools:
			return p.readToolsCapability()
		case modelsDevKeyReasoning:
			return p.readReasoningCapability()
		default:
			return p.dec.SkipValue()
		}
	})
}

func (p *referenceRowParser) readToolsCapability() error {
	var supported *bool
	if err := p.readObject(func(key string) error {
		if key == modelsDevKeySupported {
			return p.readBool(&supported)
		}
		return p.dec.SkipValue()
	}); err != nil {
		return err
	}
	if supported == nil {
		p.valid = false
		return nil
	}
	p.supportsTools = supported
	return nil
}

func (p *referenceRowParser) readReasoningCapability() error {
	var supported *bool
	var levels *[]string
	var defEffort string
	var hasDefEffort bool
	if err := p.readObject(func(key string) error {
		switch key {
		case modelsDevKeySupported:
			return p.readBool(&supported)
		case modelsDevKeyEffort:
			return p.readEffortLevels(&levels)
		case modelsDevKeyDefault:
			var defErr error
			defEffort, hasDefEffort, defErr = p.readReasoningDefault()
			return defErr
		default:
			return p.dec.SkipValue()
		}
	}); err != nil {
		return err
	}
	if supported == nil {
		p.valid = false
		return nil
	}
	if !*supported {
		if levels != nil || hasDefEffort {
			p.valid = false
		}
		p.supportsReasoning = supported
		return nil
	}
	p.supportsReasoning = supported
	p.effortLevels = levels
	if hasDefEffort {
		p.defaultEffort = new(defEffort)
	}
	return nil
}

func (p *referenceRowParser) readEffortLevels(dst **[]string) error {
	if p.dec.PeekKind() != '[' {
		p.valid = false
		return p.dec.SkipValue()
	}
	if _, err := p.dec.ReadToken(); err != nil {
		return err
	}
	levels := []string{}
	seen := make(map[string]struct{})
	for p.dec.PeekKind() != ']' {
		if p.dec.PeekKind() != '"' {
			p.valid = false
			if err := p.dec.SkipValue(); err != nil {
				return err
			}
			continue
		}
		tok, err := p.dec.ReadToken()
		if err != nil {
			return err
		}
		raw := tok.String()
		if strings.TrimSpace(raw) == "" {
			p.valid = false
			continue
		}
		if _, dup := seen[raw]; !dup {
			seen[raw] = struct{}{}
			levels = append(levels, raw)
		}
	}
	if _, err := p.dec.ReadToken(); err != nil {
		return err
	}
	*dst = &levels
	return nil
}

func (p *referenceRowParser) readReasoningDefault() (string, bool, error) {
	if p.dec.PeekKind() == 'n' {
		_, err := p.dec.ReadToken()
		return "", false, err
	}
	var state reasoningDefaultState
	if err := p.readObject(func(key string) error {
		return p.readReasoningDefaultField(key, &state)
	}); err != nil {
		return "", false, err
	}
	if !state.hasType {
		p.valid = false
		return "", false, nil
	}
	if state.defType != modelsDevKeyEffort {
		return "", false, nil
	}
	if !state.hasStringVal || state.hasNonStringVal || strings.TrimSpace(state.rawVal) == "" {
		p.valid = false
		return "", false, nil
	}
	return state.rawVal, true, nil
}

func (p *referenceRowParser) readReasoningDefaultField(key string, state *reasoningDefaultState) error {
	switch key {
	case modelsDevKeyType:
		if p.dec.PeekKind() != '"' {
			p.valid = false
			return p.dec.SkipValue()
		}
		tok, err := p.dec.ReadToken()
		if err != nil {
			return err
		}
		state.defType, state.hasType = tok.String(), true
		return nil
	case modelsDevKeyValue:
		if p.dec.PeekKind() == '"' {
			tok, err := p.dec.ReadToken()
			if err != nil {
				return err
			}
			state.rawVal, state.hasStringVal = tok.String(), true
			return nil
		}
		state.hasNonStringVal = true
		return p.dec.SkipValue()
	default:
		return p.dec.SkipValue()
	}
}

func (p *referenceRowParser) readModalities() error {
	return p.readObject(func(key string) error {
		if key == modelsDevKeyInput {
			return p.readInputModalities()
		}
		return p.dec.SkipValue()
	})
}

func (p *referenceRowParser) readInputModalities() error {
	if p.dec.PeekKind() != '[' {
		p.valid = false
		return p.dec.SkipValue()
	}
	if _, err := p.dec.ReadToken(); err != nil {
		return err
	}
	hasImage := false
	for p.dec.PeekKind() != ']' {
		if p.dec.PeekKind() != '"' {
			p.valid = false
			if err := p.dec.SkipValue(); err != nil {
				return err
			}
			continue
		}
		tok, err := p.dec.ReadToken()
		if err != nil {
			return err
		}
		raw := tok.String()
		if strings.TrimSpace(raw) == "" {
			p.valid = false
			continue
		}
		if isImageModality(raw) {
			hasImage = true
		}
	}
	if _, err := p.dec.ReadToken(); err != nil {
		return err
	}
	p.supportsVision = new(hasImage)
	return nil
}

func isImageModality(raw string) bool {
	lower := strings.ToLower(raw)
	rest, ok := strings.CutPrefix(lower, modelsDevImagePrefix)
	return lower == modelsDevImageModality || (ok && rest != "")
}
