package db

import (
	"context"
	"errors"
	"testing"
)

type stubRLSRoleRow struct {
	roleName     string
	rolSuper     bool
	rolBypassRLS bool
	err          error
}

func (r stubRLSRoleRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	nameDest, ok0 := dest[0].(*string)
	superDest, ok1 := dest[1].(*bool)
	bypassDest, ok2 := dest[2].(*bool)
	if !ok0 || !ok1 || !ok2 {
		return errors.New("unexpected scan destination types")
	}
	*nameDest = r.roleName
	*superDest = r.rolSuper
	*bypassDest = r.rolBypassRLS
	return nil
}

func TestRLSRoleGuardVerifyRowFailsClosedOnTransientError(t *testing.T) {
	t.Parallel()

	for _, requireNonSuper := range []bool{false, true} {
		guard := &rlsRoleGuard{}
		guard.requireNonSuperuser.Store(requireNonSuper)

		transient := context.DeadlineExceeded
		if err := guard.verifyRow(stubRLSRoleRow{err: transient}); !errors.Is(err, transient) {
			t.Fatalf("requireNonSuper=%t verifyRow(timeout) = %v, want %v", requireNonSuper, err, transient)
		}
		if guard.checked.Load() {
			t.Fatalf("requireNonSuper=%t expected checked=false after transient error", requireNonSuper)
		}
		if ptr := guard.bypassErr.Load(); ptr != nil && *ptr != nil {
			t.Fatalf("requireNonSuper=%t expected nil bypassErr after transient error, got %v", requireNonSuper, *ptr)
		}
	}
}

func TestRLSRoleGuardVerifyRowTracksSuperuserAndLeastPrivilege(t *testing.T) {
	t.Parallel()

	// Superuser allowed when not required, rejected once required.
	devGuard := &rlsRoleGuard{}
	if err := devGuard.verifyRow(stubRLSRoleRow{roleName: "postgres", rolSuper: true}); err != nil {
		t.Fatalf("dev mode superuser verifyRow = %v, want nil", err)
	}
	if !devGuard.checked.Load() {
		t.Fatal("expected checked=true after superuser probe")
	}
	if ptr := devGuard.bypassErr.Load(); ptr == nil || !errors.Is(*ptr, ErrRLSBypassRole) {
		t.Fatalf("expected recorded ErrRLSBypassRole, got %v", ptr)
	}

	strictGuard := &rlsRoleGuard{}
	strictGuard.requireNonSuperuser.Store(true)
	if err := strictGuard.verifyRow(stubRLSRoleRow{roleName: "role_admin", rolBypassRLS: true}); !errors.Is(err, ErrRLSBypassRole) {
		t.Fatalf("strict mode bypassrls verifyRow = %v, want ErrRLSBypassRole", err)
	}

	okGuard := &rlsRoleGuard{}
	okGuard.requireNonSuperuser.Store(true)
	if err := okGuard.verifyRow(stubRLSRoleRow{roleName: "role_app_tenant"}); err != nil {
		t.Fatalf("least-privilege verifyRow = %v, want nil", err)
	}
	if !okGuard.checked.Load() {
		t.Fatal("expected checked=true after least-privilege probe")
	}
	if ptr := okGuard.bypassErr.Load(); ptr != nil && *ptr != nil {
		t.Fatalf("expected nil bypassErr for least-privilege role, got %v", *ptr)
	}
}
