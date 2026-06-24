/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package generators

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	openapi "github.com/luxas/kube-openapi/pkg/common"
	"github.com/luxas/kube-openapi/pkg/validation/spec"
	"k8s.io/gengo/v2/types"
)

// declarativeMarkerPrefix is the prefix used by Kubernetes declarative
// validation markers (e.g. "+k8s:minimum=1"). It overlaps with markerPrefix
// ("+k8s:validation:") which is handled separately; the declarative parser
// explicitly ignores any marker whose key begins with "validation:" so the two
// systems can coexist.
const declarativeMarkerPrefix = "+k8s:"

// Wrapper markers whose payload is itself a marker. Per the agreed plan,
// payloads wrapped by these are skipped entirely (the OpenAPI spec only
// reflects unconditional validations).
var declarativeWrapperTags = map[string]struct{}{
	"alpha":      {},
	"beta":       {},
	"ifEnabled":  {},
	"ifDisabled": {},
}

// Test-only markers, skipped entirely.
var declarativeTestOnlyTags = map[string]struct{}{
	"validateTrue":      {},
	"validateFalse":     {},
	"validateError":     {},
	"validateTrueAlpha": {},
	"validateTrueBeta":  {},
}

// Tags that are valid declarative markers but are not handled here because
// they have no useful OpenAPI representation (package-scoped, etc.). Silently
// ignored to avoid producing spurious errors when a package adopts them.
var declarativeIgnoredTags = map[string]struct{}{
	"isSubresource":       {},
	"supportsSubresource": {},
}

// declarativeMarker is a parsed declarative validation tag of the form
//
//	+k8s:NAME(arg1, arg2, ...)=payload
//	+k8s:NAME=payload
//	+k8s:NAME
type declarativeMarker struct {
	name    string
	args    []string
	payload string
	hasArgs bool
}

// declarativeTags holds the subset of declarative validation markers that the
// openapi generator translates into spec.Schema fields or x-kubernetes-*
// vendor extensions. Pointer-typed fields use nil to mean "marker not present"
// so that legacy fallbacks (omitempty, +k8s:validation:*, etc.) keep working
// when no declarative marker overrides them.
type declarativeTags struct {
	// Field-optionality flags. At most one of Optional/Required is allowed.
	Optional  bool
	Required  bool
	Forbidden bool

	// Direct OpenAPI fields.
	Minimum   *float64
	Maximum   *float64
	MinLength *int64
	MaxLength *int64
	MinItems  *int64
	MaxItems  *int64
	Pattern   *string

	// Format is not emitted through SchemaProps because generateSimpleProperty
	// overwrites it from the Go type after generateValueValidations runs.
	// Instead, we emit it as an x-kubernetes-format extension.
	Format *string

	// MaxBytes has no direct OpenAPI equivalent; emitted as extension.
	MaxBytes *int64

	// List semantics. ListType maps to x-kubernetes-list-type; ListMapKeys to
	// x-kubernetes-list-map-keys. Unique=set turns on UniqueItems; Unique=map
	// is emitted as an extension since OpenAPI cannot represent it.
	ListType     *string
	ListMapKeys  []string
	Unique       *string
	CustomUnique bool

	// Mutability / state.
	Immutable  bool
	OpaqueType bool
	Update     []string // NoSet / NoUnset / NoModify

	// Neq stores the disallowed value verbatim (string, int, or bool literal).
	Neq *string

	// Discriminator/member (state-based, not classic unions).
	Discriminator       *string
	DiscriminatorMember *memberAssertion

	// Union markers, captured here so union.go can find them alongside the
	// legacy +union/+unionDiscriminator tags.
	UnionDiscriminator *unionRef
	UnionMember        *unionRef
	ZeroOrOneOfMember  *unionRef

	// Nested validations.
	Subfields []subfieldRef
	EachVal   *string // raw payload string (must be a single nested +k8s: tag)
	EachKey   *string
}

type unionRef struct {
	Union      string
	MemberName string
	// Present indicates whether the marker was applied (so a zero-value struct
	// can still be distinguished from no marker).
	Present bool
}

type memberAssertion struct {
	Discriminator string
	Value         string
}

type subfieldRef struct {
	Name    string
	Payload string
}

// parseDeclarativeMarkers scans a slice of comment lines and returns a map
// keyed by marker name. Multiple occurrences of the same marker are merged into
// a single entry whose payloads are joined with "\x00" so callers can split
// them (used for repeatable markers like listMapKey and update).
func parseDeclarativeMarkers(lines []string) ([]declarativeMarker, error) {
	var result []declarativeMarker
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, declarativeMarkerPrefix) {
			continue
		}
		// Skip the +k8s:validation:* system handled elsewhere.
		if strings.HasPrefix(line, markerPrefix) {
			continue
		}
		body := strings.TrimPrefix(line, declarativeMarkerPrefix)
		m, ok, err := parseDeclarativeMarkerBody(body)
		if err != nil {
			return nil, fmt.Errorf("invalid declarative marker %q: %w", raw, err)
		}
		if !ok {
			continue
		}
		if _, skip := declarativeTestOnlyTags[m.name]; skip {
			continue
		}
		if _, skip := declarativeWrapperTags[m.name]; skip {
			// Payload (if any) is dropped entirely — wrapped validations are
			// not published into the OpenAPI spec.
			continue
		}
		result = append(result, m)
	}
	return result, nil
}

// declarativeNameRe matches the leading NAME of a declarative marker. NAMEs
// are alphanumeric/camelCase identifiers in this scheme.
var declarativeNameRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9]*)`)

func parseDeclarativeMarkerBody(body string) (declarativeMarker, bool, error) {
	nameMatch := declarativeNameRe.FindString(body)
	if nameMatch == "" {
		return declarativeMarker{}, false, nil
	}
	m := declarativeMarker{name: nameMatch}
	body = body[len(nameMatch):]
	if strings.HasPrefix(body, "(") {
		end := strings.Index(body, ")")
		if end < 0 {
			return declarativeMarker{}, false, fmt.Errorf("unterminated '(' in marker arguments")
		}
		argsStr := body[1:end]
		m.args = splitMarkerArgs(argsStr)
		m.hasArgs = true
		body = body[end+1:]
	}
	body = strings.TrimSpace(body)
	switch {
	case body == "":
		// flag marker
	case strings.HasPrefix(body, "="):
		m.payload = strings.TrimSpace(body[1:])
	default:
		// Some other syntax (e.g. "+k8s:notes more text") — ignore.
		return declarativeMarker{}, false, nil
	}
	return m, true, nil
}

// splitMarkerArgs splits a comma-separated argument list, honoring quoted
// strings so commas inside strings are not treated as separators.
func splitMarkerArgs(s string) []string {
	var out []string
	var buf strings.Builder
	inQuotes := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"' && (i == 0 || s[i-1] != '\\'):
			inQuotes = !inQuotes
			buf.WriteByte(c)
		case c == ',' && !inQuotes:
			out = append(out, strings.TrimSpace(buf.String()))
			buf.Reset()
		default:
			buf.WriteByte(c)
		}
	}
	if buf.Len() > 0 {
		out = append(out, strings.TrimSpace(buf.String()))
	}
	return out
}

// ParseDeclarativeTags parses declarative validation markers from comment
// lines, returning a populated declarativeTags. If t is non-nil the result is
// also validated against the type (e.g. listType requires a slice/array).
func ParseDeclarativeTags(t *types.Type, comments []string) (*declarativeTags, error) {
	markers, err := parseDeclarativeMarkers(comments)
	if err != nil {
		return nil, err
	}
	tags := &declarativeTags{}
	var errs []error
	for _, m := range markers {
		if err := tags.applyMarker(m); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if err := tags.validate(); err != nil {
		return nil, err
	}
	if t != nil {
		if err := tags.validateType(t); err != nil {
			return nil, err
		}
	}
	return tags, nil
}

func (d *declarativeTags) applyMarker(m declarativeMarker) error {
	switch m.name {
	case "optional":
		d.Optional = true
	case "required":
		d.Required = true
	case "forbidden":
		d.Forbidden = true
	case "minimum":
		v, err := strconv.ParseFloat(m.payload, 64)
		if err != nil {
			return fmt.Errorf("minimum: %w", err)
		}
		d.Minimum = &v
	case "maximum":
		v, err := strconv.ParseFloat(m.payload, 64)
		if err != nil {
			return fmt.Errorf("maximum: %w", err)
		}
		d.Maximum = &v
	case "minLength":
		v, err := parseIntPayload(m.payload, "minLength")
		if err != nil {
			return err
		}
		d.MinLength = &v
	case "maxLength":
		v, err := parseIntPayload(m.payload, "maxLength")
		if err != nil {
			return err
		}
		d.MaxLength = &v
	case "minItems":
		v, err := parseIntPayload(m.payload, "minItems")
		if err != nil {
			return err
		}
		d.MinItems = &v
	case "maxItems":
		v, err := parseIntPayload(m.payload, "maxItems")
		if err != nil {
			return err
		}
		d.MaxItems = &v
	case "maxBytes":
		v, err := parseIntPayload(m.payload, "maxBytes")
		if err != nil {
			return err
		}
		d.MaxBytes = &v
	case "pattern":
		v := unquote(m.payload)
		d.Pattern = &v
	case "format":
		v := unquote(m.payload)
		d.Format = &v
	case "listType":
		v := unquote(m.payload)
		if v != "atomic" && v != "set" && v != "map" {
			return fmt.Errorf("listType: %q is not one of atomic|set|map", v)
		}
		d.ListType = &v
	case "listMapKey":
		v := unquote(m.payload)
		d.ListMapKeys = append(d.ListMapKeys, v)
	case "unique":
		v := unquote(m.payload)
		if v != "set" && v != "map" {
			return fmt.Errorf("unique: %q is not one of set|map", v)
		}
		d.Unique = &v
	case "customUnique":
		d.CustomUnique = true
	case "immutable":
		d.Immutable = true
	case "opaqueType":
		d.OpaqueType = true
	case "update":
		v := strings.TrimSpace(m.payload)
		if v == "" {
			return fmt.Errorf("update: missing constraint")
		}
		d.Update = append(d.Update, v)
	case "neq":
		v := m.payload
		d.Neq = &v
	case "discriminator":
		name := ""
		if len(m.args) > 0 {
			name = unquote(m.args[0])
		}
		d.Discriminator = &name
	case "member":
		ma := memberAssertion{}
		// Positional form: +k8s:member(value) or +k8s:member(discriminator, value).
		// Named form is also possible but not parsed structurally here.
		if len(m.args) == 1 {
			ma.Value = unquote(m.args[0])
		} else if len(m.args) >= 2 {
			ma.Discriminator = unquote(m.args[0])
			ma.Value = unquote(m.args[1])
		}
		d.DiscriminatorMember = &ma
	case "unionDiscriminator":
		ref := unionRef{Present: true}
		if len(m.args) > 0 {
			ref.Union = unquote(m.args[0])
		}
		d.UnionDiscriminator = &ref
	case "unionMember":
		ref := unionRef{Present: true}
		if len(m.args) > 0 {
			ref.Union = unquote(m.args[0])
		}
		if len(m.args) > 1 {
			ref.MemberName = unquote(m.args[1])
		}
		d.UnionMember = &ref
	case "zeroOrOneOfMember":
		ref := unionRef{Present: true}
		if len(m.args) > 0 {
			ref.Union = unquote(m.args[0])
		}
		if len(m.args) > 1 {
			ref.MemberName = unquote(m.args[1])
		}
		d.ZeroOrOneOfMember = &ref
	case "subfield":
		if len(m.args) == 0 {
			return fmt.Errorf("subfield: missing field name")
		}
		d.Subfields = append(d.Subfields, subfieldRef{
			Name:    unquote(m.args[0]),
			Payload: m.payload,
		})
	case "eachVal":
		v := m.payload
		d.EachVal = &v
	case "eachKey":
		v := m.payload
		d.EachKey = &v
	case "enum", "enumExclude":
		// Handled by enum.go directly from comment lines; nothing to record here.
	default:
		if _, ignore := declarativeIgnoredTags[m.name]; ignore {
			return nil
		}
		// Unknown declarative marker — silently ignore so future additions to
		// the declarative scheme don't break openapi-gen.
	}
	return nil
}

func (d *declarativeTags) validate() error {
	var errs []error
	if d.Optional && d.Required {
		errs = append(errs, fmt.Errorf("a field cannot be both +k8s:optional and +k8s:required"))
	}
	if d.MinLength != nil && *d.MinLength < 0 {
		errs = append(errs, fmt.Errorf("minLength cannot be negative"))
	}
	if d.MaxLength != nil && *d.MaxLength < 0 {
		errs = append(errs, fmt.Errorf("maxLength cannot be negative"))
	}
	if d.MinItems != nil && *d.MinItems < 0 {
		errs = append(errs, fmt.Errorf("minItems cannot be negative"))
	}
	if d.MaxItems != nil && *d.MaxItems < 0 {
		errs = append(errs, fmt.Errorf("maxItems cannot be negative"))
	}
	if d.MinLength != nil && d.MaxLength != nil && *d.MinLength > *d.MaxLength {
		errs = append(errs, fmt.Errorf("minLength %d greater than maxLength %d", *d.MinLength, *d.MaxLength))
	}
	if d.MinItems != nil && d.MaxItems != nil && *d.MinItems > *d.MaxItems {
		errs = append(errs, fmt.Errorf("minItems %d greater than maxItems %d", *d.MinItems, *d.MaxItems))
	}
	if d.Minimum != nil && d.Maximum != nil && *d.Minimum > *d.Maximum {
		errs = append(errs, fmt.Errorf("minimum %f greater than maximum %f", *d.Minimum, *d.Maximum))
	}
	if d.Pattern != nil {
		if _, err := regexp.Compile(*d.Pattern); err != nil {
			errs = append(errs, fmt.Errorf("invalid pattern %q: %w", *d.Pattern, err))
		}
	}
	for _, u := range d.Update {
		switch u {
		case "NoSet", "NoUnset", "NoModify":
		default:
			errs = append(errs, fmt.Errorf("update: %q must be one of NoSet|NoUnset|NoModify", u))
		}
	}
	return errors.Join(errs...)
}

func (d *declarativeTags) validateType(t *types.Type) error {
	resolved := resolveAliasAndPtrType(t)
	typeString, _ := openapi.OpenAPITypeFormat(resolved.String())
	isArray := resolved.Kind == types.Slice || resolved.Kind == types.Array
	isMap := resolved.Kind == types.Map
	isString := typeString == "string"
	isInt := typeString == "integer"
	isFloat := typeString == "number"

	var errs []error
	if d.MinItems != nil && !isArray {
		errs = append(errs, fmt.Errorf("+k8s:minItems can only be used on array/slice types"))
	}
	if d.MaxItems != nil && !isArray {
		errs = append(errs, fmt.Errorf("+k8s:maxItems can only be used on array/slice types"))
	}
	if d.ListType != nil && !isArray {
		errs = append(errs, fmt.Errorf("+k8s:listType can only be used on array/slice types"))
	}
	if len(d.ListMapKeys) > 0 && !isArray {
		errs = append(errs, fmt.Errorf("+k8s:listMapKey can only be used on array/slice types"))
	}
	if d.Unique != nil && !isArray {
		errs = append(errs, fmt.Errorf("+k8s:unique can only be used on array/slice types"))
	}
	if d.CustomUnique && !isArray {
		errs = append(errs, fmt.Errorf("+k8s:customUnique can only be used on array/slice types"))
	}
	if d.MinLength != nil && !isString {
		errs = append(errs, fmt.Errorf("+k8s:minLength can only be used on string types"))
	}
	if d.MaxLength != nil && !isString {
		errs = append(errs, fmt.Errorf("+k8s:maxLength can only be used on string types"))
	}
	if d.MaxBytes != nil && !isString {
		errs = append(errs, fmt.Errorf("+k8s:maxBytes can only be used on string types"))
	}
	if d.Pattern != nil && !isString {
		errs = append(errs, fmt.Errorf("+k8s:pattern can only be used on string types"))
	}
	if d.Format != nil && !isString {
		errs = append(errs, fmt.Errorf("+k8s:format can only be used on string types"))
	}
	if d.Minimum != nil && !isInt && !isFloat {
		errs = append(errs, fmt.Errorf("+k8s:minimum can only be used on numeric types"))
	}
	if d.Maximum != nil && !isInt && !isFloat {
		errs = append(errs, fmt.Errorf("+k8s:maximum can only be used on numeric types"))
	}
	if d.EachVal != nil && !isArray && !isMap {
		errs = append(errs, fmt.Errorf("+k8s:eachVal can only be used on array or map types"))
	}
	if d.EachKey != nil && !isMap {
		errs = append(errs, fmt.Errorf("+k8s:eachKey can only be used on map types"))
	}
	return errors.Join(errs...)
}

// ApplyTo merges the declarative tags into s. Existing fields are overwritten
// when the corresponding declarative marker is present, which gives the
// declarative source priority over values previously populated from
// +k8s:validation:* markers (per the project's precedence agreement). Fields
// for which the marker is absent are left untouched, so the legacy fallback
// keeps working when no declarative override is provided.
func (d *declarativeTags) ApplyTo(s *spec.Schema) {
	if d == nil || s == nil {
		return
	}
	if d.Minimum != nil {
		v := *d.Minimum
		s.Minimum = &v
	}
	if d.Maximum != nil {
		v := *d.Maximum
		s.Maximum = &v
	}
	if d.MinLength != nil {
		v := *d.MinLength
		s.MinLength = &v
	}
	if d.MaxLength != nil {
		v := *d.MaxLength
		s.MaxLength = &v
	}
	if d.MinItems != nil {
		v := *d.MinItems
		s.MinItems = &v
	}
	if d.MaxItems != nil {
		v := *d.MaxItems
		s.MaxItems = &v
	}
	if d.Pattern != nil {
		s.Pattern = *d.Pattern
	}
	if d.Unique != nil && *d.Unique == "set" {
		s.UniqueItems = true
	}
	// Extensions for everything else.
	addExt := func(key string, value interface{}) {
		s.VendorExtensible.AddExtension(key, value)
	}
	if d.Format != nil {
		addExt("x-kubernetes-format", *d.Format)
	}
	if d.MaxBytes != nil {
		addExt("x-kubernetes-max-bytes", *d.MaxBytes)
	}
	if d.ListType != nil {
		addExt("x-kubernetes-list-type", *d.ListType)
	}
	if len(d.ListMapKeys) > 0 {
		keys := make([]interface{}, 0, len(d.ListMapKeys))
		for _, k := range d.ListMapKeys {
			keys = append(keys, k)
		}
		addExt("x-kubernetes-list-map-keys", keys)
	}
	if d.Unique != nil && *d.Unique == "map" {
		addExt("x-kubernetes-unique", "map")
	}
	if d.CustomUnique {
		addExt("x-kubernetes-custom-unique", true)
	}
	if d.Immutable {
		addExt("x-kubernetes-immutable", true)
	}
	if d.OpaqueType {
		addExt("x-kubernetes-opaque-type", true)
	}
	if d.Forbidden {
		addExt("x-kubernetes-forbidden", true)
	}
	if len(d.Update) > 0 {
		constraints := make([]interface{}, 0, len(d.Update))
		for _, u := range d.Update {
			constraints = append(constraints, u)
		}
		addExt("x-kubernetes-update", constraints)
	}
	if d.Neq != nil {
		addExt("x-kubernetes-neq", *d.Neq)
	}
	if d.Discriminator != nil {
		addExt("x-kubernetes-discriminator", *d.Discriminator)
	}
	if d.DiscriminatorMember != nil {
		ma := map[string]interface{}{}
		if d.DiscriminatorMember.Discriminator != "" {
			ma["discriminator"] = d.DiscriminatorMember.Discriminator
		}
		if d.DiscriminatorMember.Value != "" {
			ma["value"] = d.DiscriminatorMember.Value
		}
		addExt("x-kubernetes-discriminator-member", ma)
	}
}

// RequiredOverride reports whether the declarative tags say anything about
// optionality. The second return value, when set is true, indicates whether
// the field is required (true) or optional (false).
func (d *declarativeTags) RequiredOverride() (set bool, required bool, err error) {
	if d == nil {
		return false, false, nil
	}
	if d.Optional && d.Required {
		return false, false, fmt.Errorf("a field cannot be both +k8s:optional and +k8s:required")
	}
	if d.Forbidden {
		// A forbidden field is not required by clients.
		return true, false, nil
	}
	if d.Required {
		return true, true, nil
	}
	if d.Optional {
		return true, false, nil
	}
	return false, false, nil
}

// ExtensionKeys returns the set of x-kubernetes-* extension keys that ApplyTo
// would set on a schema. Useful for de-duplicating against extensions emitted
// by the legacy +listType / +listMapKey path.
func (d *declarativeTags) ExtensionKeys() map[string]struct{} {
	keys := map[string]struct{}{}
	if d == nil {
		return keys
	}
	if d.Format != nil {
		keys["x-kubernetes-format"] = struct{}{}
	}
	if d.MaxBytes != nil {
		keys["x-kubernetes-max-bytes"] = struct{}{}
	}
	if d.ListType != nil {
		keys["x-kubernetes-list-type"] = struct{}{}
	}
	if len(d.ListMapKeys) > 0 {
		keys["x-kubernetes-list-map-keys"] = struct{}{}
	}
	if d.Unique != nil && *d.Unique == "map" {
		keys["x-kubernetes-unique"] = struct{}{}
	}
	if d.CustomUnique {
		keys["x-kubernetes-custom-unique"] = struct{}{}
	}
	if d.Immutable {
		keys["x-kubernetes-immutable"] = struct{}{}
	}
	if d.OpaqueType {
		keys["x-kubernetes-opaque-type"] = struct{}{}
	}
	if d.Forbidden {
		keys["x-kubernetes-forbidden"] = struct{}{}
	}
	if len(d.Update) > 0 {
		keys["x-kubernetes-update"] = struct{}{}
	}
	if d.Neq != nil {
		keys["x-kubernetes-neq"] = struct{}{}
	}
	if d.Discriminator != nil {
		keys["x-kubernetes-discriminator"] = struct{}{}
	}
	if d.DiscriminatorMember != nil {
		keys["x-kubernetes-discriminator-member"] = struct{}{}
	}
	return keys
}

func parseIntPayload(s, name string) (int64, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return v, nil
}

// unquote strips one layer of matching ASCII double quotes if present.
// Declarative payloads sometimes appear quoted (e.g. format="k8s-ip") and
// sometimes unquoted (e.g. listType=atomic).
func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

// hasDeclarativeFlag returns true if the comment lines contain a "+k8s:NAME"
// flag marker (i.e. one that has no payload and no parenthesized args). Used
// by enum.go to detect +k8s:enum and +k8s:enumExclude without doing full
// declarative-tag parsing.
func hasDeclarativeFlag(comments []string, name string) bool {
	target := declarativeMarkerPrefix + name
	for _, line := range comments {
		line = strings.TrimSpace(line)
		if line == target {
			return true
		}
	}
	return false
}
