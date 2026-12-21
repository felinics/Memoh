package config

import (
	"reflect"
	"testing"
)

func TestExtractElementValueCleansUpOuterPointerOnEarlyReturn(t *testing.T) {
	t.Parallel()

	t.Run("nil_inner_pointer_does_not_leak_outer_visit_key", func(t *testing.T) {
		t.Parallel()
		var innerNil *string
		outer := &innerNil
		visiting := make(map[visitKey]bool)

		if val, ok := extractElementValue(reflect.ValueOf(outer), visiting); ok || val != nil {
			t.Fatalf("extractElementValue(nil inner) = (%#v, %v), want (nil, false)", val, ok)
		}
		if len(visiting) != 0 {
			t.Fatalf("visiting leaked %d entries after nil inner pointer early return: %+v", len(visiting), visiting)
		}
	})

	t.Run("cyclic_inner_pointer_does_not_poison_sibling_reuse_of_outer_pointer", func(t *testing.T) {
		t.Parallel()
		valStr := "reusable"
		inner := &valStr
		outer := &inner

		innerKey := visitKey{typ: reflect.TypeFor[*string](), ptr: reflect.ValueOf(inner).Pointer()}
		visiting := map[visitKey]bool{innerKey: true}

		if got, ok := extractElementValue(reflect.ValueOf(outer), visiting); ok || got != nil {
			t.Fatalf("extractElementValue(cyclic inner) = (%#v, %v), want (nil, false)", got, ok)
		}
		if len(visiting) != 1 || !visiting[innerKey] {
			t.Fatalf("visiting leaked outer pointer key on inner cycle early return: %+v", visiting)
		}

		// Once the inner cycle marker clears, reusing the same outer pointer in a sibling must succeed.
		delete(visiting, innerKey)
		got, ok := extractElementValue(reflect.ValueOf(outer), visiting)
		if !ok || got != valStr {
			t.Fatalf("sibling reuse of outer pointer = (%#v, %v), want (%q, true)", got, ok, valStr)
		}
		if len(visiting) != 0 {
			t.Fatalf("visiting not clean after sibling reuse: %+v", visiting)
		}
	})
}
