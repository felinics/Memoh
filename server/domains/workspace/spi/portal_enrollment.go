package spi

import (
	"context"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// EnrollmentSessionVerifier verifies the session source and live ownership on
// the supplied reader, without opening another connection.
type EnrollmentSessionVerifier interface {
	// IsEnrollmentBrowserSession checks the exact live browser session.
	IsEnrollmentBrowserSession(context.Context, db.GlobalReader, iampub.UserID, iampub.SessionID) (bool, error)
	// IsEnrollmentReuseSession checks native ownership and the expected tenant generation.
	IsEnrollmentReuseSession(context.Context, db.GlobalReader, iampub.UserID, iampub.TenantID, iampub.SessionID, int64) (bool, error)
}
