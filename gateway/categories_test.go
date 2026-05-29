package main

import (
	"reflect"
	"testing"
)

func TestEffectiveCategories(t *testing.T) {
	cases := []struct {
		name string
		req  []string
		key  []string
		want []string
	}{
		{"both empty → all", nil, nil, allCategories},
		{"empty key, req narrows", []string{"pii"}, nil, []string{"pii"}},
		{"key ceiling, empty req → ceiling", nil, []string{"pii", "secrets"}, []string{"pii", "secrets"}},
		{
			"intersection drops category outside ceiling",
			[]string{"pii", "injection"}, []string{"pii", "secrets"}, []string{"pii"},
		},
		{
			"request cannot widen past ceiling",
			[]string{"pii", "secrets", "injection"}, []string{"secrets"}, []string{"secrets"},
		},
		{"empty intersection → scan nothing", []string{"secrets"}, []string{"pii"}, []string{categoryNone}},
		{
			"intersection preserves ceiling order",
			[]string{"injection", "pii"}, []string{"pii", "injection"}, []string{"pii", "injection"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := effectiveCategories(tc.req, tc.key)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("effectiveCategories(%v, %v) = %v, want %v", tc.req, tc.key, got, tc.want)
			}
		})
	}
}

// The sentinel must scan nothing: no fast-lane finding, allow verdict.
func TestCategoryNoneScansNothing(t *testing.T) {
	v := runFastLane(nil, "my key is AKIAIOSFODNN7EXAMPLE and email a@b.com", []string{categoryNone})
	if len(v.findings) != 0 {
		t.Fatalf("categoryNone must produce no findings, got %+v", v.findings)
	}
	if v.action != "allow" {
		t.Errorf("categoryNone action = %q, want allow", v.action)
	}
}
