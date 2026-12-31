package service_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/site/internal/service"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func TestServiceGetCliCatalogValidationUnavailableAndDefensiveClone(t *testing.T) {
	t.Parallel()

	t.Run("uninjected_provider_returns_unavailable", func(t *testing.T) {
		t.Parallel()

		svc := service.NewService(sitepub.Meta{Edition: "oss"}, service.Options{})
		_, err := svc.GetCliCatalog(t.Context(), sitepub.CliCatalogRequest{})
		ae, ok := errors.AsType[*apperr.Error](err)
		if !ok || ae.Kind != apperr.KindDependency {
			t.Fatalf("GetCliCatalog error = %v, want apperr.KindDependency", err)
		}
	})

	t.Run("invalid_inputs_rejected_before_provider", func(t *testing.T) {
		t.Parallel()

		called := false
		svc := service.NewService(sitepub.Meta{Edition: "oss"}, service.Options{
			CliCatalog: func(context.Context, sitepub.CliCatalogRequest) (sitepub.CliCatalogResponse, error) {
				called = true
				return sitepub.CliCatalogResponse{}, nil
			},
		})

		cases := []struct {
			name string
			req  sitepub.CliCatalogRequest
		}{
			{"too_many_path_segments", sitepub.CliCatalogRequest{Path: []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}}},
			{"empty_path_segment", sitepub.CliCatalogRequest{Path: []string{"agent", ""}}},
			{"blank_path_segment", sitepub.CliCatalogRequest{Path: []string{"   "}}},
			{"whitespace_in_path", sitepub.CliCatalogRequest{Path: []string{"agent list"}}},
			{"leading_space_in_path", sitepub.CliCatalogRequest{Path: []string{" agent"}}},
			{"control_char_in_path", sitepub.CliCatalogRequest{Path: []string{"agent\x00"}}},
			{"invalid_utf8_in_path", sitepub.CliCatalogRequest{Path: []string{"\xff"}}},
			{"overlong_path_segment", sitepub.CliCatalogRequest{Path: []string{strings.Repeat("a", 129)}}},
			{"too_many_surfaces", sitepub.CliCatalogRequest{ClientSurfaces: make([]string, 33)}},
			{"blank_surface", sitepub.CliCatalogRequest{ClientSurfaces: []string{"local", "  "}}},
			{"control_in_surface", sitepub.CliCatalogRequest{ClientSurfaces: []string{"local\n"}}},
			{"overlong_surface", sitepub.CliCatalogRequest{ClientSurfaces: []string{strings.Repeat("s", 129)}}},
		}
		for _, tc := range cases {
			_, err := svc.GetCliCatalog(t.Context(), tc.req)
			ae, ok := errors.AsType[*apperr.Error](err)
			if !ok || ae.Kind != apperr.KindInvalidInput || len(ae.Violations) == 0 {
				t.Errorf("%s: got err=%v, want apperr.KindInvalidInput with violations", tc.name, err)
			}
		}
		if called {
			t.Fatal("provider must not be invoked when request validation fails")
		}
	})

	t.Run("delegates_dedups_surfaces_and_clones_response", func(t *testing.T) {
		t.Parallel()

		var gotReq sitepub.CliCatalogRequest
		sharedEntry := sitepub.CliCatalogEntry{
			Path:    []string{"agent", "read"},
			Group:   "agent",
			Kind:    sitepub.CliCommandKindLeaf,
			Summary: "Read agent history",
			Forms:   []string{"memoh agent read [--agent UUID]"},
			Detail:  "Read persisted events.",
		}
		svc := service.NewService(sitepub.Meta{Edition: "oss"}, service.Options{
			CliCatalog: func(_ context.Context, req sitepub.CliCatalogRequest) (sitepub.CliCatalogResponse, error) {
				gotReq = req
				return sitepub.CliCatalogResponse{Entries: []sitepub.CliCatalogEntry{sharedEntry}}, nil
			},
		})

		resp1, err := svc.GetCliCatalog(t.Context(), sitepub.CliCatalogRequest{
			Path:           []string{"agent"},
			ClientSurfaces: []string{"daemon", "profile", "daemon"},
		})
		if err != nil {
			t.Fatalf("GetCliCatalog failed: %v", err)
		}
		if !slices.Equal(gotReq.Path, []string{"agent"}) {
			t.Fatalf("forwarded Path = %v, want [agent]", gotReq.Path)
		}
		if !slices.Equal(gotReq.ClientSurfaces, []string{"daemon", "profile"}) {
			t.Fatalf("forwarded ClientSurfaces = %v, want [daemon profile]", gotReq.ClientSurfaces)
		}
		if len(resp1.Entries) != 1 || resp1.Entries[0].Kind != sitepub.CliCommandKindLeaf {
			t.Fatalf("unexpected entries: %+v", resp1.Entries)
		}

		// Mutating returned slices must not mutate provider-owned backing arrays.
		resp1.Entries[0].Path[0] = "tampered"
		resp1.Entries[0].Forms[0] = "tampered"
		if sharedEntry.Path[0] != "agent" || sharedEntry.Forms[0] != "memoh agent read [--agent UUID]" {
			t.Fatalf("shared entry mutated via returned response: %+v", sharedEntry)
		}
	})
}
