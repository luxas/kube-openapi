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
	"testing"

	"github.com/luxas/kube-openapi/pkg/validation/spec"
	"k8s.io/gengo/v2/types"
)

func TestParseDeclarativeMarkerBody(t *testing.T) {
	cases := []struct {
		body        string
		wantName    string
		wantArgs    []string
		wantPayload string
		wantOK      bool
		wantErr     bool
	}{
		{body: "optional", wantName: "optional", wantOK: true},
		{body: "required", wantName: "required", wantOK: true},
		{body: "minimum=5", wantName: "minimum", wantPayload: "5", wantOK: true},
		{body: `format="k8s-ip"`, wantName: "format", wantPayload: `"k8s-ip"`, wantOK: true},
		{body: "listType=atomic", wantName: "listType", wantPayload: "atomic", wantOK: true},
		{body: "unionDiscriminator(myUnion)", wantName: "unionDiscriminator", wantArgs: []string{"myUnion"}, wantOK: true},
		{body: `unionMember("u", "m")`, wantName: "unionMember", wantArgs: []string{`"u"`, `"m"`}, wantOK: true},
		{body: "alpha=+k8s:minimum=5", wantName: "alpha", wantPayload: "+k8s:minimum=5", wantOK: true},
		{body: "subfield(spec)=+k8s:required", wantName: "subfield", wantArgs: []string{"spec"}, wantPayload: "+k8s:required", wantOK: true},
		{body: "totally random unrelated trailing", wantOK: false},
		{body: "minimum(", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.body, func(t *testing.T) {
			m, ok, err := parseDeclarativeMarkerBody(tc.body)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got none")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("ok=%v want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if m.name != tc.wantName {
				t.Errorf("name=%q want %q", m.name, tc.wantName)
			}
			if m.payload != tc.wantPayload {
				t.Errorf("payload=%q want %q", m.payload, tc.wantPayload)
			}
			if len(m.args) != len(tc.wantArgs) {
				t.Errorf("args=%v want %v", m.args, tc.wantArgs)
			} else {
				for i := range m.args {
					if m.args[i] != tc.wantArgs[i] {
						t.Errorf("args[%d]=%q want %q", i, m.args[i], tc.wantArgs[i])
					}
				}
			}
		})
	}
}

func TestParseDeclarativeMarkers_WrapperAndTestOnlyAreSkipped(t *testing.T) {
	lines := []string{
		"// some comment",
		"+k8s:beta=+k8s:minimum=5",
		"+k8s:ifEnabled(FeatureX)=+k8s:required",
		"+k8s:validateTrue=anything",
		"+k8s:validateTrueBeta=anything",
		"+k8s:minimum=10",
	}
	got, err := parseDeclarativeMarkers(lines)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 marker (minimum=10), got %d: %v", len(got), got)
	}
	if got[0].name != "minimum" || got[0].payload != "10" {
		t.Fatalf("unexpected marker: %+v", got[0])
	}
}

func TestParseDeclarativeMarkers_SkipsValidationPrefix(t *testing.T) {
	lines := []string{
		"+k8s:validation:minimum=5",
		"+k8s:minimum=10",
	}
	got, err := parseDeclarativeMarkers(lines)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 marker, got %d: %v", len(got), got)
	}
	if got[0].name != "minimum" || got[0].payload != "10" {
		t.Fatalf("unexpected marker: %+v", got[0])
	}
}

func TestDeclarativeTags_ApplyToOverridesExistingValues(t *testing.T) {
	existing := spec.Schema{
		SchemaProps: spec.SchemaProps{
			Minimum: f64Ptr(1.0),
		},
	}
	d, err := ParseDeclarativeTags(types.Float64, []string{
		"+k8s:minimum=42",
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	d.ApplyTo(&existing)
	if existing.Minimum == nil || *existing.Minimum != 42 {
		t.Fatalf("Minimum=%v want 42", existing.Minimum)
	}
}

func TestDeclarativeTags_RequiredOverride(t *testing.T) {
	cases := []struct {
		name      string
		lines     []string
		wantSet   bool
		wantReq   bool
		wantError bool
	}{
		{"none", nil, false, false, false},
		{"optional", []string{"+k8s:optional"}, true, false, false},
		{"required", []string{"+k8s:required"}, true, true, false},
		{"forbidden", []string{"+k8s:forbidden"}, true, false, false},
		{"both", []string{"+k8s:optional", "+k8s:required"}, false, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := ParseDeclarativeTags(nil, tc.lines)
			if (err != nil) != tc.wantError {
				t.Fatalf("ParseDeclarativeTags err=%v wantErr=%v", err, tc.wantError)
			}
			if tc.wantError {
				return
			}
			set, req, err := d.RequiredOverride()
			if err != nil {
				t.Fatalf("RequiredOverride: %v", err)
			}
			if set != tc.wantSet || req != tc.wantReq {
				t.Fatalf("set=%v required=%v want set=%v required=%v", set, req, tc.wantSet, tc.wantReq)
			}
		})
	}
}

func TestDeclarativeTags_ApplyToEmitsExtensions(t *testing.T) {
	d, err := ParseDeclarativeTags(nil, []string{
		"+k8s:immutable",
		"+k8s:listType=map",
		"+k8s:listMapKey=name",
		"+k8s:listMapKey=type",
		"+k8s:update=NoSet",
		"+k8s:update=NoUnset",
		"+k8s:neq=5",
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	s := &spec.Schema{}
	d.ApplyTo(s)

	wantKeys := []string{
		"x-kubernetes-immutable",
		"x-kubernetes-list-type",
		"x-kubernetes-list-map-keys",
		"x-kubernetes-update",
		"x-kubernetes-neq",
	}
	for _, k := range wantKeys {
		if _, ok := s.Extensions[k]; !ok {
			t.Errorf("expected extension %q in %v", k, s.Extensions)
		}
	}

	keys := d.ExtensionKeys()
	for _, k := range wantKeys {
		if _, ok := keys[k]; !ok {
			t.Errorf("ExtensionKeys missing %q", k)
		}
	}
}

func TestDeclarativeTags_ListTypeOnNonSliceErrors(t *testing.T) {
	_, err := ParseDeclarativeTags(types.String, []string{"+k8s:listType=atomic"})
	if err == nil {
		t.Fatalf("expected an error for listType on string type")
	}
}

func TestDeclarativeTags_UniqueSetTurnsOnUniqueItems(t *testing.T) {
	d, err := ParseDeclarativeTags(nil, []string{"+k8s:unique=set"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	s := &spec.Schema{}
	d.ApplyTo(s)
	if !s.UniqueItems {
		t.Fatalf("expected UniqueItems=true")
	}
	if _, ok := s.Extensions["x-kubernetes-unique"]; ok {
		t.Fatalf("did not expect x-kubernetes-unique extension when unique=set")
	}
}

func TestDeclarativeTags_UniqueMapEmitsExtension(t *testing.T) {
	d, err := ParseDeclarativeTags(nil, []string{"+k8s:unique=map"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	s := &spec.Schema{}
	d.ApplyTo(s)
	if s.UniqueItems {
		t.Fatalf("did not expect UniqueItems=true for unique=map")
	}
	if got, ok := s.Extensions["x-kubernetes-unique"]; !ok || got != "map" {
		t.Fatalf("expected x-kubernetes-unique=map, got %v", s.Extensions)
	}
}

func TestDeclarativeTags_FormatEmittedAsExtension(t *testing.T) {
	d, err := ParseDeclarativeTags(types.String, []string{`+k8s:format="k8s-ip"`})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	s := &spec.Schema{}
	d.ApplyTo(s)
	got, ok := s.Extensions["x-kubernetes-format"]
	if !ok {
		t.Fatalf("expected x-kubernetes-format extension")
	}
	if got != "k8s-ip" {
		t.Fatalf("x-kubernetes-format=%v want k8s-ip", got)
	}
}

func TestHasDeclarativeFlag(t *testing.T) {
	if !hasDeclarativeFlag([]string{"+k8s:enum"}, "enum") {
		t.Fatalf("expected enum flag detected")
	}
	if hasDeclarativeFlag([]string{"+k8s:enum=foo"}, "enum") {
		t.Fatalf("enum with payload should not match flag")
	}
	if hasDeclarativeFlag([]string{"// +k8s:enum"}, "enum") {
		// TrimSpace doesn't strip the leading "// ", so this should not match.
		t.Fatalf("commented-out marker should not match flag")
	}
}

func f64Ptr(v float64) *float64 { return &v }
