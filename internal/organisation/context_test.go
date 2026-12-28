package organisation

import (
	"context"
	"testing"
)

func TestContextRoundTrip(t *testing.T) {
	want := Context{
		UserID: "0190f5d0-0000-7000-8000-000000000001",
		Organisation: Organisation{
			ID:     "0190f5d0-0000-7000-8000-000000000002",
			Name:   "Acme",
			Slug:   "acme",
			Status: "active",
		},
		Membership: Membership{
			ID:     "0190f5d0-0000-7000-8000-000000000003",
			Role:   RoleOwner,
			Status: "active",
		},
	}
	ctx := WithContext(context.Background(), want)
	got, ok := FromContext(ctx)
	if !ok {
		t.Fatal("FromContext() ok = false, want true")
	}
	if got.UserID != want.UserID ||
		got.Organisation.ID != want.Organisation.ID ||
		got.Membership.ID != want.Membership.ID ||
		got.Membership.Role != RoleOwner {
		t.Errorf("FromContext() = %+v, want %+v", got, want)
	}

	if _, ok := FromContext(context.Background()); ok {
		t.Error("FromContext(empty) ok = true, want false")
	}
}

func TestContextHasAnyRole(t *testing.T) {
	tests := []struct {
		name  string
		role  Role
		check []Role
		want  bool
	}{
		{name: "owner matches owner", role: RoleOwner, check: []Role{RoleOwner}, want: true},
		{name: "owner not admin", role: RoleOwner, check: []Role{RoleAdmin, RoleMember}, want: false},
		{name: "admin matches admin", role: RoleAdmin, check: []Role{RoleAdmin}, want: true},
		{name: "admin matches any of several", role: RoleAdmin, check: []Role{RoleOwner, RoleAdmin}, want: true},
		{name: "member matches member", role: RoleMember, check: []Role{RoleMember}, want: true},
		{name: "member not owner", role: RoleMember, check: []Role{RoleOwner, RoleAdmin}, want: false},
		{name: "no roles requested", role: RoleOwner, check: nil, want: false},
		{name: "unknown role does not match", role: Role("superadmin"), check: []Role{RoleOwner, RoleAdmin, RoleMember}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orgCtx := Context{Membership: Membership{Role: tt.role}}
			if got := orgCtx.HasAnyRole(tt.check...); got != tt.want {
				t.Errorf("HasAnyRole(%v) = %v, want %v", tt.check, got, tt.want)
			}
		})
	}
}
