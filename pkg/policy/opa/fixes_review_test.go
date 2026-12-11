package opa

import (
	"context"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/policy"
)

// allow must be the boolean true: a multi-value allow rule is a set, and
// an empty set is truthy in Rego, so it allowed every write.
func TestAllowMustBeTrue(t *testing.T) {
	ctx := context.Background()
	for _, src := range []string{
		"allow contains \"operator\" if \"integration-operator\" in input.subject.roles",
		"allow := input.subject.roles",
	} {
		d, err := New(ctx, []Module{{Name: "p", Source: "package turgon.writeback\n\n" + src + "\n"}})
		if err != nil {
			continue // refusing such a pack is as good
		}
		dec, err := d.Decide(ctx, policy.Input{Tool: policy.Tool{Risk: "low"}, Subject: policy.Subject{Roles: []string{}}})
		if err != nil {
			t.Fatal(err)
		}
		if dec.Allow {
			t.Errorf("%s: decision %+v: a non-boolean allow allowed the write", src, dec)
		}
	}
}
