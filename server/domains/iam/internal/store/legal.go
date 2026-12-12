package store

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const defaultLegalAcceptanceListLimit int32 = 100

// InsertLegalAcceptance appends one immutable legal acceptance record inside the caller's actor-scoped transaction.
func (s *Store) InsertLegalAcceptance(ctx context.Context, exec db.GlobalExec, acceptance public.LegalAcceptance) (public.LegalAcceptance, error) {
	row, err := s.q.InsertLegalAcceptance(ctx, raw.UnwrapGlobalExec(exec), sqlcgen.InsertLegalAcceptanceParams{
		ID:               acceptance.ID,
		UserID:           acceptance.UserID.UUID(),
		DocumentType:     acceptance.DocumentType,
		DocumentVersion:  acceptance.DocumentVersion,
		DocumentUrl:      acceptance.DocumentURL,
		AcceptedAt:       acceptance.AcceptedAt.UTC(),
		IpMasked:         acceptance.IPMasked,
		UserAgentSummary: acceptance.UserAgentSummary,
		SignupMethod:     acceptance.SignupMethod,
	})
	if err != nil {
		return public.LegalAcceptance{}, storeError(err, "failed to record legal acceptance")
	}
	return toDomainLegalAcceptance(row), nil
}

// ListUserLegalAcceptances returns immutable legal acceptance records for userID ordered newest-first.
func (s *Store) ListUserLegalAcceptances(ctx context.Context, r db.GlobalReader, userID public.UserID, limit int32) ([]public.LegalAcceptance, error) {
	if limit <= 0 {
		limit = defaultLegalAcceptanceListLimit
	}
	rows, err := s.q.ListUserLegalAcceptances(ctx, raw.UnwrapGlobalReader(r), sqlcgen.ListUserLegalAcceptancesParams{
		UserID:    userID.UUID(),
		PageLimit: limit,
	})
	if err != nil {
		return nil, storeError(err, "failed to list legal acceptances")
	}
	out := make([]public.LegalAcceptance, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainLegalAcceptance(row))
	}
	return out, nil
}

func toDomainLegalAcceptance(row sqlcgen.IamLegalAcceptance) public.LegalAcceptance {
	return public.LegalAcceptance{
		ID:               row.ID,
		UserID:           public.UserIDFromUUID(row.UserID),
		DocumentType:     row.DocumentType,
		DocumentVersion:  row.DocumentVersion,
		DocumentURL:      row.DocumentUrl,
		AcceptedAt:       row.AcceptedAt,
		IPMasked:         row.IpMasked,
		UserAgentSummary: row.UserAgentSummary,
		SignupMethod:     row.SignupMethod,
	}
}
