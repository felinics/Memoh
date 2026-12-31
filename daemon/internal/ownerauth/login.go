package ownerauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/daemon/owneripc"
)

type loginTransaction struct {
	id                      string
	server                  string
	verifier                string
	prevMode                owneripc.Mode
	startedRev              uint64
	ready                   bool
	polling                 bool
	deviceCode              string
	userCode                string
	verificationURI         string
	verificationURIComplete string
	intervalSeconds         int
	expiresAt               time.Time
	ctx                     context.Context
	cancel                  context.CancelFunc
}

// Login handles begin, poll, and cancel actions for the single active device
// login transaction.
func (s *Service) Login(ctx context.Context, req owneripc.LoginRequest) (owneripc.LoginResponse, error) {
	switch req.Action {
	case owneripc.LoginActionBegin:
		return s.beginLogin(ctx, req)
	case owneripc.LoginActionPoll:
		return s.pollLogin(ctx, req)
	case owneripc.LoginActionCancel:
		return s.cancelLogin(req)
	default:
		return owneripc.LoginResponse{}, owneripc.ErrInvalidRequest
	}
}

func (s *Service) beginLogin(ctx context.Context, req owneripc.LoginRequest) (owneripc.LoginResponse, error) {
	serverURL, clientName, err := s.resolveLoginParams(req)
	if err != nil {
		return owneripc.LoginResponse{}, err
	}
	verifier, challenge, err := generatePKCEPair()
	if err != nil {
		return owneripc.LoginResponse{}, owneripc.ErrInternal
	}
	txID, err := randomHexID("tx_", txIDRandomBytes)
	if err != nil {
		return owneripc.LoginResponse{}, owneripc.ErrInternal
	}
	tx, err := s.reserveLoginTransaction(ctx, txID, serverURL, verifier)
	if err != nil {
		return owneripc.LoginResponse{}, err
	}

	callCtx, cancelCall := linkContext(ctx, tx.ctx)
	res, startErr := s.remote.StartNativeLogin(callCtx, serverURL, clientName, challenge)
	cancelCall()

	return s.completeLoginBegin(tx, res, startErr)
}

func (s *Service) resolveLoginParams(req owneripc.LoginRequest) (string, string, error) {
	rawServer := strings.TrimSpace(req.Server)
	if rawServer == "" {
		rawServer = s.defaultServer
	}
	serverURL, err := normalizeBaseURL(rawServer)
	if err != nil {
		return "", "", owneripc.ErrInvalidRequest
	}
	clientName := strings.TrimSpace(req.ClientName)
	if clientName == "" {
		clientName = s.defaultClientName
	}
	if hasControlChars(clientName) {
		return "", "", owneripc.ErrInvalidRequest
	}
	return serverURL, clientName, nil
}

func (s *Service) reserveLoginTransaction(ctx context.Context, txID, serverURL, verifier string) (*loginTransaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, owneripc.ErrDaemonUnavailable
	}
	switch s.mode {
	case owneripc.ModeActive, modeSwitching, owneripc.ModeRevoking:
		return nil, owneripc.ErrConflict
	case owneripc.ModeAuthorizing:
		if s.loginTx != nil && (!s.loginTx.ready || s.loginTx.expiresAt.IsZero() || s.now().Before(s.loginTx.expiresAt)) {
			return nil, owneripc.ErrConflict
		}
		if s.loginTx != nil {
			s.loginTx.cancel()
			s.mode = s.loginTx.prevMode
			s.loginTx = nil
		}
	case owneripc.ModeSignedOut, owneripc.ModeExpired, owneripc.ModeRevoked:
	default:
		return nil, owneripc.ErrConflict
	}
	txCtx, txCancel := linkContext(context.WithoutCancel(ctx), s.lifecycleCtx)
	tx := &loginTransaction{
		id:         txID,
		server:     serverURL,
		verifier:   verifier,
		prevMode:   s.mode,
		startedRev: s.revision,
		ctx:        txCtx,
		cancel:     txCancel,
	}
	s.mode = owneripc.ModeAuthorizing
	s.loginTx = tx
	return tx, nil
}

func (s *Service) completeLoginBegin(tx *loginTransaction, res StartLoginResult, startErr error) (owneripc.LoginResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.mode != owneripc.ModeAuthorizing || s.loginTx != tx || s.revision != tx.startedRev {
		tx.cancel()
		return owneripc.LoginResponse{}, owneripc.ErrConflict
	}
	if startErr != nil {
		tx.cancel()
		s.mode = tx.prevMode
		s.loginTx = nil
		return owneripc.LoginResponse{}, classifyTransientError(startErr)
	}
	if strings.TrimSpace(res.DeviceCode) == "" {
		tx.cancel()
		s.mode = tx.prevMode
		s.loginTx = nil
		return owneripc.LoginResponse{}, owneripc.ErrInternal
	}
	expiresAt := resolveLoginExpiry(s.now(), res)
	tx.ready = true
	tx.deviceCode = res.DeviceCode
	tx.userCode = res.UserCode
	tx.verificationURI = res.VerificationURI
	tx.verificationURIComplete = res.VerificationURIComplete
	tx.intervalSeconds = res.IntervalSeconds
	tx.expiresAt = expiresAt
	expCopy := expiresAt
	return owneripc.LoginResponse{
		Status:                  string(PollStatusPending),
		TransactionID:           tx.id,
		UserCode:                tx.userCode,
		VerificationURI:         tx.verificationURI,
		VerificationURIComplete: tx.verificationURIComplete,
		IntervalSeconds:         tx.intervalSeconds,
		ExpiresAt:               &expCopy,
	}, nil
}

func (s *Service) pollLogin(ctx context.Context, req owneripc.LoginRequest) (owneripc.LoginResponse, error) {
	txID := strings.TrimSpace(req.TransactionID)
	if txID == "" {
		return owneripc.LoginResponse{}, owneripc.ErrInvalidRequest
	}
	tx, expiredResp, err := s.acquirePollSlot(txID)
	if err != nil {
		return owneripc.LoginResponse{}, err
	}
	if expiredResp != nil {
		return *expiredResp, nil
	}

	callCtx, cancelCall := linkContext(ctx, tx.ctx)
	res, pollErr := s.remote.PollNativeLogin(callCtx, tx.server, tx.deviceCode, tx.verifier)
	cancelCall()

	return s.completeLoginPoll(tx, res, pollErr)
}

func (s *Service) acquirePollSlot(txID string) (*loginTransaction, *owneripc.LoginResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, nil, owneripc.ErrDaemonUnavailable
	}
	if s.mode != owneripc.ModeAuthorizing || s.loginTx == nil || !s.loginTx.ready || s.loginTx.id != txID {
		return nil, nil, owneripc.ErrConflict
	}
	tx := s.loginTx
	if !tx.expiresAt.IsZero() && !s.now().Before(tx.expiresAt) {
		tx.cancel()
		s.mode = tx.prevMode
		s.loginTx = nil
		resp := owneripc.LoginResponse{
			Status:        string(PollStatusExpired),
			TransactionID: txID,
		}
		return nil, &resp, nil
	}
	if tx.polling {
		return nil, nil, owneripc.ErrConflict
	}
	tx.polling = true
	return tx, nil, nil
}

func (s *Service) completeLoginPoll(tx *loginTransaction, res PollLoginResult, pollErr error) (owneripc.LoginResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loginTx == tx {
		tx.polling = false
	}
	if s.closed || s.mode != owneripc.ModeAuthorizing || s.loginTx != tx || s.revision != tx.startedRev {
		res.GrantToken = ""
		return owneripc.LoginResponse{}, owneripc.ErrConflict
	}
	if pollErr != nil {
		res.GrantToken = ""
		return owneripc.LoginResponse{}, classifyTransientError(pollErr)
	}
	switch res.Status {
	case PollStatusPending, PollStatusSlowDown:
		if res.Status == PollStatusSlowDown && tx.intervalSeconds > 0 {
			tx.intervalSeconds += 5
		}
		expCopy := tx.expiresAt
		return owneripc.LoginResponse{
			Status:                  string(res.Status),
			TransactionID:           tx.id,
			UserCode:                tx.userCode,
			VerificationURI:         tx.verificationURI,
			VerificationURIComplete: tx.verificationURIComplete,
			IntervalSeconds:         tx.intervalSeconds,
			ExpiresAt:               &expCopy,
		}, nil
	case PollStatusDenied, PollStatusExpired:
		tx.cancel()
		s.mode = tx.prevMode
		s.loginTx = nil
		return owneripc.LoginResponse{
			Status:        string(res.Status),
			TransactionID: tx.id,
		}, nil
	case PollStatusApproved:
		return s.commitApprovedLoginLocked(tx, res)
	default:
		res.GrantToken = ""
		return owneripc.LoginResponse{}, owneripc.ErrInternal
	}
}

func (s *Service) commitApprovedLoginLocked(tx *loginTransaction, res PollLoginResult) (owneripc.LoginResponse, error) {
	connectorURL := ""
	if strings.TrimSpace(res.ConnectorBaseURL) != "" {
		norm, err := normalizeBaseURL(res.ConnectorBaseURL)
		if err != nil {
			return owneripc.LoginResponse{}, owneripc.ErrInternal
		}
		connectorURL = norm
	}
	next := PersistedState{
		Schema:            StateSchema,
		Mode:              owneripc.ModeActive,
		Revision:          s.revision + 1,
		Server:            tx.server,
		Connector:         connectorURL,
		SessionID:         strings.TrimSpace(res.SessionID),
		UserID:            strings.TrimSpace(res.UserID),
		TeamID:            strings.TrimSpace(res.TeamID),
		ContextGeneration: res.ContextGeneration,
		Grant:             res.GrantToken,
		ExpiresAt:         timePtrIfNonZero(res.ExpiresAt),
		LinkMigrated:      s.state.LinkMigrated,
	}
	if err := writePersistedState(s.root, next); err != nil {
		return owneripc.LoginResponse{}, owneripc.ErrInternal
	}
	tx.cancel()
	s.loginTx = nil
	s.state = next
	s.mode = owneripc.ModeActive
	s.revision = next.Revision
	s.linkActive = false
	clear(s.tickets)
	s.broadcastRevisionLocked()
	return owneripc.LoginResponse{
		Status:        string(PollStatusApproved),
		TransactionID: tx.id,
		Context: &owneripc.AuthContext{
			Server:            next.Server,
			Connector:         next.Connector,
			UserID:            next.UserID,
			TeamID:            next.TeamID,
			SessionID:         next.SessionID,
			Revision:          next.Revision,
			ContextGeneration: next.ContextGeneration,
		},
	}, nil
}

func (s *Service) cancelLogin(req owneripc.LoginRequest) (owneripc.LoginResponse, error) {
	txID := strings.TrimSpace(req.TransactionID)
	if txID == "" {
		return owneripc.LoginResponse{}, owneripc.ErrInvalidRequest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return owneripc.LoginResponse{}, owneripc.ErrDaemonUnavailable
	}
	if s.mode != owneripc.ModeAuthorizing || s.loginTx == nil || s.loginTx.id != txID {
		return owneripc.LoginResponse{}, owneripc.ErrConflict
	}
	tx := s.loginTx
	tx.cancel()
	s.loginTx = nil
	s.mode = tx.prevMode
	return owneripc.LoginResponse{
		Status:        "canceled",
		TransactionID: txID,
	}, nil
}

func generatePKCEPair() (string, string, error) {
	buf := make([]byte, pkceVerifierBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	verifier := base64.RawURLEncoding.EncodeToString(buf)
	digest := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	return verifier, challenge, nil
}

func randomHexID(prefix string, size int) (string, error) {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf), nil
}

func resolveLoginExpiry(now time.Time, res StartLoginResult) time.Time {
	if !res.ExpiresAt.IsZero() {
		return res.ExpiresAt.UTC()
	}
	if res.ExpiresIn > 0 {
		return now.Add(res.ExpiresIn).UTC()
	}
	return now.Add(defaultLoginTTL).UTC()
}

func classifyTransientError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, ErrRemoteSessionExpired) {
		return owneripc.ErrExpired
	}
	if errors.Is(err, ErrRemoteSessionRevoked) {
		return owneripc.ErrRevoked
	}
	if errors.Is(err, ErrRemoteTeamForbidden) {
		return owneripc.ErrTeamForbidden
	}
	return owneripc.ErrInternal
}
