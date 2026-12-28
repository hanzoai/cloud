// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"context"
	"math"
	"testing"

	"hanzo.ai/cloud/sdk/iam"
	iamschema "hanzo.ai/iam/pkg/schema"
	"hanzo.ai/orm"
)

// IAM answers a subject's epoch, every time for an account forbidden or marked
// deleted, and that it holds no account for one it never had.
func TestASubjectsVoidingIsRead(t *testing.T) {
	db := rolesStore(t)
	seed := func(id, name string, set func(*iamschema.User)) {
		u := orm.New[iamschema.User](db)
		u.Id, u.Owner, u.Name = id, "agency", name
		set(u)
		u.SetId("agency/" + name)
		if err := u.CreateCtx(context.Background()); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	seed("8b8b8b8b-0000-4000-8000-000000000001", "moved", func(u *iamschema.User) { u.Epoch = 1700000000 })
	seed("8b8b8b8b-0000-4000-8000-000000000002", "gone", func(u *iamschema.User) { u.IsDeleted = true })
	for sub, want := range map[string]iam.VoidedOut{
		joshSub:                                {Found: true},
		barredSub:                              {Found: true, Before: math.MaxInt64},
		"8b8b8b8b-0000-4000-8000-000000000001": {Found: true, Before: 1700000000},
		"agency/moved":                         {Found: true, Before: 1700000000},
		"8b8b8b8b-0000-4000-8000-000000000002": {Found: true, Before: math.MaxInt64},
		"7a7a7a7a-0000-4000-8000-000000000007": {},
	} {
		got, err := voided(context.Background(), &iam.VoidedIn{Subject: sub})
		if err != nil || got == nil || *got != want {
			t.Errorf("voided(%s) = %+v, %v; want %+v", sub, got, err, want)
		}
	}
}
