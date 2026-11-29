package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/felinics/memoh/internal/apperror"
	"github.com/felinics/memoh/internal/workdir"
	"github.com/felinics/memoh/internal/workspace"
	"github.com/felinics/memoh/internal/workspace/bridge"
)

// Full sentinel and fallback contracts for workdirHTTPError and
// workdirDirectoriesHTTPError live in error_mapper_contract_test.go. This test
// pins the directory-picker.vue 503/403 status contract directly.
func TestWorkdirDirectoriesHTTPError(t *testing.T) {
	for name, tc := range map[string]struct {
		err        error
		wantStatus int
		wantCode   apperror.Code
	}{
		"runtime offline":    {workspace.ErrRemoteRuntimeOffline, http.StatusServiceUnavailable, apperror.CodeWorkspaceUnreachable},
		"bridge unavailable": {fmt.Errorf("list: %w", bridge.ErrUnavailable), http.StatusServiceUnavailable, apperror.CodeWorkspaceUnreachable},
		"path forbidden":     {workdir.ErrPathForbidden, http.StatusForbidden, ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := workdirDirectoriesHTTPError(tc.err)
			if tc.wantCode == "" {
				var httpErr *echo.HTTPError
				if !errors.As(err, &httpErr) || httpErr.Code != tc.wantStatus {
					t.Fatalf("error = %v, want HTTP %d", err, tc.wantStatus)
				}
				return
			}
			if apperror.CodeOf(err) != tc.wantCode || !errors.Is(apperror.CauseOf(err), tc.err) {
				t.Fatalf("error = %v, want %s caused by %v", err, tc.wantCode, tc.err)
			}
			if def, _ := apperror.Lookup(tc.wantCode); def.HTTPStatus != tc.wantStatus {
				t.Fatalf("%s status = %d, want %d", tc.wantCode, def.HTTPStatus, tc.wantStatus)
			}
		})
	}
}
