package paginationtest_test

import (
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/pagination/paginationtest"
)

func TestNewSealerDeterminismAndCustomSecretIsolation(t *testing.T) {
	t.Parallel()

	scope, err := pagination.BindScope("/demo.v1.Service/List", "actor:1", "id", pagination.SortAsc, "")
	if err != nil {
		t.Fatalf("BindScope: %v", err)
	}

	sealerA := paginationtest.NewSealer()
	sealerB := paginationtest.NewSealer("")
	token, err := sealerA.Seal(pagination.Cursor{Dir: pagination.DirectionForward, StringKey: "item-1"}, scope)
	if err != nil {
		t.Fatalf("Seal(default): %v", err)
	}
	opened, err := sealerB.Open(token, scope)
	if err != nil || opened.StringKey != "item-1" {
		t.Fatalf("Open with blank secret fallback = (%+v, %v), want StringKey=item-1", opened, err)
	}

	custom := paginationtest.NewSealer("custom-paginationtest-cursor-secret-32bytes!")
	if _, openErr := custom.Open(token, scope); openErr == nil {
		t.Fatal("expected custom secret sealer to reject default-sealed token")
	}
	customTok, err := custom.Seal(pagination.Cursor{Dir: pagination.DirectionForward, StringKey: "item-2"}, scope)
	if err != nil {
		t.Fatalf("Seal(custom): %v", err)
	}
	openedCustom, err := custom.Open(customTok, scope)
	if err != nil || openedCustom.StringKey != "item-2" {
		t.Fatalf("Open(custom) = (%+v, %v), want StringKey=item-2", openedCustom, err)
	}
}
