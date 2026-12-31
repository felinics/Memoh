package ownerauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/owneripc"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

type fakeRemote struct {
	startFn  func(ctx context.Context, serverBaseURL, clientName, verifierChallengeSHA256 string) (StartLoginResult, error)
	pollFn   func(ctx context.Context, serverBaseURL, deviceCode, verifier string) (PollLoginResult, error)
	issueFn  func(ctx context.Context, req IssueTicketParams) (IssuedTicket, error)
	switchFn func(ctx context.Context, req SwitchTeamParams) (SwitchedTeam, error)
	revokeFn func(ctx context.Context, serverBaseURL, grantToken, sessionID string) error

	startCalls  atomic.Int32
	pollCalls   atomic.Int32
	issueCalls  atomic.Int32
	switchCalls atomic.Int32
	revokeCalls atomic.Int32
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (f *fakeRemote) StartNativeLogin(ctx context.Context, serverBaseURL, clientName, verifierChallengeSHA256 string) (StartLoginResult, error) {
	f.startCalls.Add(1)
	if f.startFn != nil {
		return f.startFn(ctx, serverBaseURL, clientName, verifierChallengeSHA256)
	}
	return StartLoginResult{
		DeviceCode:              "dev_1",
		UserCode:                "ABCD-1234",
		VerificationURI:         serverBaseURL + "/device",
		VerificationURIComplete: serverBaseURL + "/device?user_code=ABCD-1234",
		IntervalSeconds:         5,
		ExpiresIn:               10 * time.Minute,
	}, nil
}

func (f *fakeRemote) PollNativeLogin(ctx context.Context, serverBaseURL, deviceCode, verifier string) (PollLoginResult, error) {
	f.pollCalls.Add(1)
	if f.pollFn != nil {
		return f.pollFn(ctx, serverBaseURL, deviceCode, verifier)
	}
	return PollLoginResult{Status: PollStatusPending}, nil
}

func (f *fakeRemote) IssueNativeTicket(ctx context.Context, req IssueTicketParams) (IssuedTicket, error) {
	f.issueCalls.Add(1)
	if f.issueFn != nil {
		return f.issueFn(ctx, req)
	}
	return IssuedTicket{}, errors.New("unexpected IssueNativeTicket call")
}

func (f *fakeRemote) SwitchNativeTeam(ctx context.Context, req SwitchTeamParams) (SwitchedTeam, error) {
	f.switchCalls.Add(1)
	if f.switchFn != nil {
		return f.switchFn(ctx, req)
	}
	return SwitchedTeam{
		TeamID:            req.TargetTeamID,
		ContextGeneration: req.ExpectedContextGeneration + 1,
	}, nil
}

func (f *fakeRemote) RevokeNativeSession(ctx context.Context, serverBaseURL, grantToken, sessionID string) error {
	f.revokeCalls.Add(1)
	if f.revokeFn != nil {
		return f.revokeFn(ctx, serverBaseURL, grantToken, sessionID)
	}
	return nil
}

func newTestServiceDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "service")
}

func loginTestService(t *testing.T, svc *Service, remote *fakeRemote, clk *fakeClock) owneripc.AuthContext {
	t.Helper()
	var capturedChallenge string
	remote.startFn = func(_ context.Context, serverBaseURL, _, challenge string) (StartLoginResult, error) {
		capturedChallenge = challenge
		return StartLoginResult{
			DeviceCode:              "dev_code_1",
			UserCode:                "USER-9999",
			VerificationURI:         serverBaseURL + "/device",
			VerificationURIComplete: serverBaseURL + "/device?code=USER-9999",
			IntervalSeconds:         5,
			ExpiresAt:               clk.Now().Add(10 * time.Minute),
		}, nil
	}
	remote.pollFn = func(_ context.Context, _, deviceCode, verifier string) (PollLoginResult, error) {
		if deviceCode != "dev_code_1" {
			t.Errorf("unexpected deviceCode %q", deviceCode)
		}
		digest := sha256.Sum256([]byte(verifier))
		gotChallenge := base64.RawURLEncoding.EncodeToString(digest[:])
		if gotChallenge != capturedChallenge {
			t.Errorf("PKCE verifier hash %q != challenge %q", gotChallenge, capturedChallenge)
		}
		return PollLoginResult{
			Status:            PollStatusApproved,
			GrantToken:        "root_grant_secret_value",
			SessionID:         "sess_1",
			UserID:            "usr_1",
			TeamID:            "team_1",
			ContextGeneration: 1,
			ExpiresAt:         clk.Now().Add(24 * time.Hour),
			ConnectorBaseURL:  "https://connector.example.com",
		}, nil
	}
	beginResp, err := svc.Login(t.Context(), owneripc.LoginRequest{
		Action:     owneripc.LoginActionBegin,
		Server:     "https://api.example.com/",
		ClientName: "memoh-test",
	})
	if err != nil {
		t.Fatalf("Login(begin): %v", err)
	}
	pollResp, err := svc.Login(t.Context(), owneripc.LoginRequest{
		Action:        owneripc.LoginActionPoll,
		TransactionID: beginResp.TransactionID,
	})
	if err != nil {
		t.Fatalf("Login(poll): %v", err)
	}
	if pollResp.Status != string(PollStatusApproved) || pollResp.Context == nil {
		t.Fatalf("unexpected Login(poll) resp: %+v", pollResp)
	}
	return *pollResp.Context
}

func TestFirstLoginPersistsAndNeverReturnsGrant(t *testing.T) {
	serviceDir := newTestServiceDir(t)
	clk := newFakeClock(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC))
	remote := &fakeRemote{}

	svc, err := NewService(Config{
		ServiceDir: serviceDir,
		Remote:     remote,
		Clock:      clk.Now,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	var capturedChallenge string
	remote.startFn = func(_ context.Context, serverBaseURL, clientName, challenge string) (StartLoginResult, error) {
		if clientName != "memoh-cli" {
			t.Errorf("clientName = %q, want memoh-cli", clientName)
		}
		capturedChallenge = challenge
		return StartLoginResult{
			DeviceCode:      "dev_1",
			UserCode:        "ABCD-5678",
			VerificationURI: serverBaseURL + "/device",
			IntervalSeconds: 5,
			ExpiresIn:       5 * time.Minute,
		}, nil
	}

	beginResp, err := svc.Login(t.Context(), owneripc.LoginRequest{
		Action:     owneripc.LoginActionBegin,
		Server:     "https://API.Example.com/",
		ClientName: "memoh-cli",
	})
	if err != nil {
		t.Fatalf("Login(begin): %v", err)
	}
	if beginResp.Status != string(PollStatusPending) || beginResp.TransactionID == "" || beginResp.UserCode != "ABCD-5678" {
		t.Fatalf("unexpected begin response: %+v", beginResp)
	}

	// Verify slow_down preserves transaction and bumps interval.
	remote.pollFn = func(_ context.Context, _, _, _ string) (PollLoginResult, error) {
		return PollLoginResult{Status: PollStatusSlowDown}, nil
	}
	slowResp, err := svc.Login(t.Context(), owneripc.LoginRequest{
		Action:        owneripc.LoginActionPoll,
		TransactionID: beginResp.TransactionID,
	})
	if err != nil || slowResp.Status != string(PollStatusSlowDown) || slowResp.IntervalSeconds <= 5 {
		t.Fatalf("unexpected slow_down resp = %+v, err = %v", slowResp, err)
	}

	// Approve login and verify PKCE verifier matches SHA-256 challenge.
	const secretGrant = "root_grant_super_secret_987"
	remote.pollFn = func(_ context.Context, serverBaseURL, deviceCode, verifier string) (PollLoginResult, error) {
		if serverBaseURL != "https://api.example.com" || deviceCode != "dev_1" {
			t.Errorf("unexpected poll args: server=%q device=%q", serverBaseURL, deviceCode)
		}
		sum := sha256.Sum256([]byte(verifier))
		if got := base64.RawURLEncoding.EncodeToString(sum[:]); got != capturedChallenge {
			t.Errorf("PKCE challenge mismatch: got %q, want %q", got, capturedChallenge)
		}
		return PollLoginResult{
			Status:            PollStatusApproved,
			GrantToken:        secretGrant,
			SessionID:         "sess_init",
			UserID:            "usr_init",
			TeamID:            "team_init",
			ContextGeneration: 1,
			ExpiresAt:         clk.Now().Add(12 * time.Hour),
			ConnectorBaseURL:  "https://conn.example.com/",
		}, nil
	}
	approvedResp, err := svc.Login(t.Context(), owneripc.LoginRequest{
		Action:        owneripc.LoginActionPoll,
		TransactionID: beginResp.TransactionID,
	})
	if err != nil {
		t.Fatalf("Login(poll approved): %v", err)
	}
	rawLoginResp, err := json.Marshal(approvedResp)
	if err != nil {
		t.Fatalf("marshal login resp: %v", err)
	}
	if bytes.Contains(rawLoginResp, []byte(secretGrant)) {
		t.Fatalf("LoginResponse leaked root grant: %s", string(rawLoginResp))
	}
	if approvedResp.Context == nil || approvedResp.Context.Revision != 1 || approvedResp.Context.SessionID != "sess_init" {
		t.Fatalf("unexpected approved context: %+v", approvedResp.Context)
	}

	statusResp, err := svc.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	rawStatus, _ := json.Marshal(statusResp)
	if bytes.Contains(rawStatus, []byte(secretGrant)) {
		t.Fatalf("StatusResponse leaked root grant: %s", string(rawStatus))
	}
	if statusResp.Mode != owneripc.ModeActive || statusResp.Revision != 1 || statusResp.TeamID != "team_init" {
		t.Fatalf("unexpected status: %+v", statusResp)
	}

	// Verify permissions and durable state.json content.
	if runtime.GOOS != "windows" {
		dirInfo, statErr := os.Lstat(OwnerDir(serviceDir))
		if statErr != nil || dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("owner dir mode = %v, err = %v; want 0700", dirInfo.Mode().Perm(), statErr)
		}
		fileInfo, statErr := os.Lstat(StateFilePath(serviceDir))
		if statErr != nil || fileInfo.Mode().Perm() != 0o600 {
			t.Fatalf("state.json mode = %v, err = %v; want 0600", fileInfo.Mode().Perm(), statErr)
		}
	}
	rawFile, err := os.ReadFile(StateFilePath(serviceDir))
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	var persisted PersistedState
	if unmarshalErr := json.Unmarshal(rawFile, &persisted, json.RejectUnknownMembers(true)); unmarshalErr != nil {
		t.Fatalf("decode persisted state.json: %v", unmarshalErr)
	}
	if persisted.Schema != StateSchema || persisted.Mode != owneripc.ModeActive || persisted.Grant != secretGrant || persisted.Revision != 1 {
		t.Fatalf("unexpected persisted state: %s", persisted.String())
	}
	if strings.Contains(persisted.String(), secretGrant) {
		t.Fatalf("PersistedState.String() leaked secret grant")
	}

	// Verify restart reloads active state cleanly.
	if closeErr := svc.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	reloaded, err := NewService(Config{
		ServiceDir: serviceDir,
		Remote:     remote,
		Clock:      clk.Now,
	})
	if err != nil {
		t.Fatalf("NewService reload: %v", err)
	}
	t.Cleanup(func() { _ = reloaded.Close() })
	reloadedStatus, err := reloaded.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil || reloadedStatus.Mode != owneripc.ModeActive || reloadedStatus.Revision != 1 || reloadedStatus.SessionID != "sess_init" {
		t.Fatalf("reloaded status = %+v, err = %v", reloadedStatus, err)
	}
	_ = reloaded.Close()

	// Unknown JSON member in state.json must be rejected.
	badDir := newTestServiceDir(t)
	badRoot, _, err := openOwnerRoot(badDir)
	if err != nil {
		t.Fatalf("prepare bad dir: %v", err)
	}
	_ = badRoot.Close()
	if err := os.WriteFile(StateFilePath(badDir), []byte(`{"schema":1,"mode":"signed_out","revision":1,"unknown_extra":true}`), 0o600); err != nil {
		t.Fatalf("write bad state: %v", err)
	}
	if _, err := NewService(Config{ServiceDir: badDir, Remote: remote, Clock: clk.Now}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("NewService with unknown field err = %v, want ErrInvalidState", err)
	}
}

func TestLoginRefusesSilentOverwriteWhenActive(t *testing.T) {
	serviceDir := newTestServiceDir(t)
	clk := newFakeClock(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC))
	remote := &fakeRemote{}

	svc, err := NewService(Config{ServiceDir: serviceDir, Remote: remote, Clock: clk.Now})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	// Begin and cancel first to verify cancel cleanly resets to signed_out.
	begin1, err := svc.Login(t.Context(), owneripc.LoginRequest{
		Action: owneripc.LoginActionBegin,
		Server: "https://api.example.com",
	})
	if err != nil {
		t.Fatalf("Login(begin1): %v", err)
	}
	// A second concurrent begin while authorizing must be rejected.
	if _, dupErr := svc.Login(t.Context(), owneripc.LoginRequest{
		Action: owneripc.LoginActionBegin,
		Server: "https://api.example.com",
	}); !errors.Is(dupErr, owneripc.ErrConflict) {
		t.Fatalf("concurrent Login(begin) err = %v, want ErrConflict", dupErr)
	}
	cancelResp, err := svc.Login(t.Context(), owneripc.LoginRequest{
		Action:        owneripc.LoginActionCancel,
		TransactionID: begin1.TransactionID,
	})
	if err != nil || cancelResp.Status != "canceled" {
		t.Fatalf("Login(cancel) = %+v, err = %v", cancelResp, err)
	}

	// Complete login so service becomes active.
	loginTestService(t, svc, remote, clk)
	callsBefore := remote.startCalls.Load()

	// Attempting a new Login(begin) while active must be rejected without calling remote.
	if _, activeErr := svc.Login(t.Context(), owneripc.LoginRequest{
		Action: owneripc.LoginActionBegin,
		Server: "https://other.example.com",
	}); !errors.Is(activeErr, owneripc.ErrConflict) {
		t.Fatalf("Login(begin) while active err = %v, want ErrConflict", activeErr)
	}
	if remote.startCalls.Load() != callsBefore {
		t.Fatalf("StartNativeLogin called %d times after active rejection, want 0 new calls", remote.startCalls.Load()-callsBefore)
	}
	status, err := svc.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil || status.Mode != owneripc.ModeActive || status.Server != "https://api.example.com" {
		t.Fatalf("active session was mutated: %+v, err=%v", status, err)
	}
}

func TestConcurrentExpirySingleflightAndPreRefresh(t *testing.T) {
	serviceDir := newTestServiceDir(t)
	clk := newFakeClock(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC))
	remote := &fakeRemote{}

	svc, err := NewService(Config{ServiceDir: serviceDir, Remote: remote, Clock: clk.Now})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	loginTestService(t, svc, remote, clk)

	// First issuance caches ticket_1 valid for 5 minutes.
	remote.issueFn = func(_ context.Context, req IssueTicketParams) (IssuedTicket, error) {
		if req.Audience != TicketAudienceAPI || req.TeamID != "team_1" {
			t.Errorf("unexpected issue params: aud=%q team=%q", req.Audience, req.TeamID)
		}
		return IssuedTicket{
			AccessToken:       "tok_1",
			TicketID:          "lease_1",
			TeamID:            "team_1",
			ContextGeneration: 1,
			ExpiresAt:         clk.Now().Add(5 * time.Minute),
		}, nil
	}
	first, err := svc.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
	if err != nil || first.AccessToken != "tok_1" || first.LeaseID != "lease_1" {
		t.Fatalf("first Access = %+v, err = %v", first, err)
	}
	// Cache hit without hitting remote again.
	second, err := svc.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
	if err != nil || second.AccessToken != "tok_1" || remote.issueCalls.Load() != 1 {
		t.Fatalf("cached Access = %+v, calls = %d, err = %v", second, remote.issueCalls.Load(), err)
	}

	// Advance clock into 30s pre-refresh window (4m40s -> 20s remaining).
	clk.Advance(4*time.Minute + 40*time.Second)

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	remote.issueFn = func(_ context.Context, _ IssueTicketParams) (IssuedTicket, error) {
		once.Do(func() { close(started) })
		<-release
		return IssuedTicket{
			AccessToken:       "tok_2",
			TicketID:          "lease_2",
			TeamID:            "team_1",
			ContextGeneration: 1,
			ExpiresAt:         clk.Now().Add(5 * time.Minute),
		}, nil
	}

	const workers = 12
	results := make([]owneripc.AccessResponse, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = svc.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
		}(i)
	}

	<-started
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := remote.issueCalls.Load(); got != 2 {
		t.Fatalf("total IssueNativeTicket calls = %d, want 2 (1 initial + 1 coalesced pre-refresh)", got)
	}
	for i := range workers {
		if errs[i] != nil || results[i].AccessToken != "tok_2" || results[i].LeaseID != "lease_2" {
			t.Fatalf("worker %d got resp=%+v err=%v", i, results[i], errs[i])
		}
	}
}

func TestRejectedLeaseID401RefreshDeduplication(t *testing.T) {
	serviceDir := newTestServiceDir(t)
	clk := newFakeClock(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC))
	remote := &fakeRemote{}

	svc, err := NewService(Config{ServiceDir: serviceDir, Remote: remote, Clock: clk.Now})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	loginTestService(t, svc, remote, clk)

	remote.issueFn = func(_ context.Context, _ IssueTicketParams) (IssuedTicket, error) {
		return IssuedTicket{
			AccessToken:       "tok_initial",
			TicketID:          "lease_old",
			TeamID:            "team_1",
			ContextGeneration: 1,
			ExpiresAt:         clk.Now().Add(10 * time.Minute),
		}, nil
	}
	if _, initErr := svc.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI}); initErr != nil {
		t.Fatalf("initial Access: %v", initErr)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	remote.issueFn = func(_ context.Context, _ IssueTicketParams) (IssuedTicket, error) {
		once.Do(func() { close(started) })
		<-release
		return IssuedTicket{
			AccessToken:       "tok_refreshed",
			TicketID:          "lease_new",
			TeamID:            "team_1",
			ContextGeneration: 1,
			ExpiresAt:         clk.Now().Add(10 * time.Minute),
		}, nil
	}

	const workers = 10
	results := make([]owneripc.AccessResponse, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = svc.Access(t.Context(), owneripc.AccessRequest{
				Audience:        owneripc.AudienceAPI,
				RejectedLeaseID: "lease_old",
			})
		}(i)
	}
	<-started
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := remote.issueCalls.Load(); got != 2 {
		t.Fatalf("IssueNativeTicket calls = %d, want 2 (1 initial + 1 deduplicated 401 refresh)", got)
	}
	for i := range workers {
		if errs[i] != nil || results[i].LeaseID != "lease_new" || results[i].AccessToken != "tok_refreshed" {
			t.Fatalf("worker %d got resp=%+v err=%v", i, results[i], errs[i])
		}
	}

	// A late caller presenting the already-replaced lease_old must receive cached lease_new without hitting remote.
	late, err := svc.Access(t.Context(), owneripc.AccessRequest{
		Audience:        owneripc.AudienceAPI,
		RejectedLeaseID: "lease_old",
	})
	if err != nil || late.LeaseID != "lease_new" || remote.issueCalls.Load() != 2 {
		t.Fatalf("late Access = %+v, calls=%d, err=%v", late, remote.issueCalls.Load(), err)
	}
}

func TestInFlightTicketDiscardedOnTeamSwitchAndLogout(t *testing.T) {
	t.Run("team_switch_discards_stale_ticket", func(t *testing.T) {
		serviceDir := newTestServiceDir(t)
		clk := newFakeClock(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC))
		remote := &fakeRemote{}

		svc, err := NewService(Config{ServiceDir: serviceDir, Remote: remote, Clock: clk.Now})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		t.Cleanup(func() { _ = svc.Close() })
		authCtx := loginTestService(t, svc, remote, clk)

		inFlight := make(chan struct{})
		unblock := make(chan struct{})
		remote.issueFn = func(_ context.Context, _ IssueTicketParams) (IssuedTicket, error) {
			close(inFlight)
			// Ignore ctx cancellation intentionally to verify the revision fence drops late responses.
			<-unblock
			return IssuedTicket{
				AccessToken:       "stale_team1_token",
				TicketID:          "lease_stale",
				TeamID:            "team_1",
				ContextGeneration: 1,
				ExpiresAt:         clk.Now().Add(10 * time.Minute),
			}, nil
		}

		accessErrCh := make(chan error, 1)
		go func() {
			_, callErr := svc.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
			accessErrCh <- callErr
		}()
		<-inFlight

		teamResp, err := svc.Team(t.Context(), owneripc.TeamRequest{
			TargetTeamID:     "team_2",
			ExpectedRevision: authCtx.Revision,
		})
		if err != nil || teamResp.TeamID != "team_2" || teamResp.Revision != authCtx.Revision+1 || teamResp.ContextGeneration != 2 {
			t.Fatalf("Team = %+v, err = %v", teamResp, err)
		}

		close(unblock)
		accessErr := <-accessErrCh
		if !errors.Is(accessErr, owneripc.ErrRevisionMismatch) {
			t.Fatalf("stale Access err = %v, want ErrRevisionMismatch", accessErr)
		}
		pe, ok := errors.AsType[*owneripc.ProtocolError](accessErr)
		if !ok || pe.CurrentRevision == nil || *pe.CurrentRevision != teamResp.Revision {
			t.Fatalf("expected CurrentRevision=%d, got %+v", teamResp.Revision, pe)
		}

		// Next Access must mint a fresh ticket for team_2, proving stale_team1_token was not cached.
		remote.issueFn = func(_ context.Context, req IssueTicketParams) (IssuedTicket, error) {
			if req.TeamID != "team_2" || req.ExpectedContextGeneration != 2 {
				t.Errorf("fresh Access req = %+v, want team_2 gen=2", req)
			}
			return IssuedTicket{
				AccessToken:       "fresh_team2_token",
				TicketID:          "lease_team2",
				TeamID:            "team_2",
				ContextGeneration: 2,
				ExpiresAt:         clk.Now().Add(10 * time.Minute),
			}, nil
		}
		fresh, err := svc.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
		if err != nil || fresh.AccessToken != "fresh_team2_token" || fresh.TeamID != "team_2" || fresh.Revision != teamResp.Revision {
			t.Fatalf("fresh Access = %+v, err = %v", fresh, err)
		}
	})

	t.Run("logout_discards_stale_ticket_and_preempts_switching", func(t *testing.T) {
		serviceDir := newTestServiceDir(t)
		clk := newFakeClock(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC))
		remote := &fakeRemote{}

		svc, err := NewService(Config{ServiceDir: serviceDir, Remote: remote, Clock: clk.Now})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		t.Cleanup(func() { _ = svc.Close() })
		authCtx := loginTestService(t, svc, remote, clk)

		issueEntered := make(chan struct{})
		issueUnblock := make(chan struct{})
		remote.issueFn = func(_ context.Context, _ IssueTicketParams) (IssuedTicket, error) {
			close(issueEntered)
			<-issueUnblock
			return IssuedTicket{
				AccessToken: "zombie_token",
				TicketID:    "lease_zombie",
				TeamID:      "team_1",
				ExpiresAt:   clk.Now().Add(10 * time.Minute),
			}, nil
		}

		accessErrCh := make(chan error, 1)
		go func() {
			_, callErr := svc.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
			accessErrCh <- callErr
		}()
		<-issueEntered

		// Also start a Team switch so Logout preempts switching -> revoking -> signed_out.
		switchEntered := make(chan struct{})
		switchUnblock := make(chan struct{})
		remote.switchFn = func(_ context.Context, req SwitchTeamParams) (SwitchedTeam, error) {
			close(switchEntered)
			<-switchUnblock
			return SwitchedTeam{TeamID: req.TargetTeamID, ContextGeneration: req.ExpectedContextGeneration + 1}, nil
		}
		teamErrCh := make(chan error, 1)
		go func() {
			_, callErr := svc.Team(t.Context(), owneripc.TeamRequest{
				TargetTeamID:     "team_2",
				ExpectedRevision: authCtx.Revision,
			})
			teamErrCh <- callErr
		}()
		<-switchEntered

		logoutResp, err := svc.Logout(t.Context(), owneripc.LogoutRequest{ExpectedRevision: authCtx.Revision})
		if err != nil || !logoutResp.LocalCleared || logoutResp.RemoteRevocation != owneripc.RemoteRevocationConfirmed {
			t.Fatalf("Logout = %+v, err = %v", logoutResp, err)
		}

		close(issueUnblock)
		close(switchUnblock)

		if accErr := <-accessErrCh; !errors.Is(accErr, owneripc.ErrSignedOut) && !errors.Is(accErr, owneripc.ErrRevoked) {
			t.Fatalf("stale Access after Logout err = %v, want ErrSignedOut or ErrRevoked", accErr)
		}
		if swErr := <-teamErrCh; !errors.Is(swErr, owneripc.ErrSignedOut) && !errors.Is(swErr, owneripc.ErrRevoked) {
			t.Fatalf("stale Team after Logout err = %v, want ErrSignedOut or ErrRevoked", swErr)
		}

		status, err := svc.Status(t.Context(), owneripc.StatusRequest{})
		if err != nil || status.Mode != owneripc.ModeSignedOut {
			t.Fatalf("status after stale completions = %+v, err = %v; must remain signed_out", status, err)
		}
	})
}

func TestLogoutOfflineUnconfirmedTombstoneSurvivesRestart(t *testing.T) {
	serviceDir := newTestServiceDir(t)
	clk := newFakeClock(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC))
	remote := &fakeRemote{}

	var hookMu sync.Mutex
	var hookEvents []LogoutEvent

	svc, err := NewService(Config{
		ServiceDir: serviceDir,
		Remote:     remote,
		Clock:      clk.Now,
		OnLogout: func(_ context.Context, ev LogoutEvent) {
			hookMu.Lock()
			hookEvents = append(hookEvents, ev)
			hookMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	loginTestService(t, svc, remote, clk)
	if bindErr := svc.SetLinkBinding(LinkBinding{
		WorkspaceID:    "ws_1",
		CredentialID:   "wcr_1",
		APIBase:        "https://api.example.com",
		ConnectorBase:  "https://connector.example.com",
		BindingVersion: 1,
	}); bindErr != nil {
		t.Fatalf("SetLinkBinding: %v", bindErr)
	}
	statusBefore, err := svc.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil || !statusBefore.LinkBound {
		t.Fatalf("status before logout = %+v, err = %v", statusBefore, err)
	}

	// Wrong revision must be rejected with NewRevisionMismatchError.
	if _, revErr := svc.Logout(t.Context(), owneripc.LogoutRequest{ExpectedRevision: statusBefore.Revision + 99}); !errors.Is(revErr, owneripc.ErrRevisionMismatch) {
		t.Fatalf("Logout with wrong revision err = %v, want ErrRevisionMismatch", revErr)
	}

	// Simulate offline / failed remote revocation.
	remote.revokeFn = func(_ context.Context, _, grantToken, sessionID string) error {
		if grantToken != "root_grant_secret_value" || sessionID != "sess_1" {
			t.Errorf("unexpected revoke args: session=%q", sessionID)
		}
		return errors.New("dial tcp: network unreachable")
	}

	logoutResp, err := svc.Logout(t.Context(), owneripc.LogoutRequest{ExpectedRevision: statusBefore.Revision})
	if err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if !logoutResp.LocalCleared || logoutResp.RemoteRevocation != owneripc.RemoteRevocationUnconfirmed || !logoutResp.LinkClosed || logoutResp.SessionID != "sess_1" {
		t.Fatalf("unexpected offline Logout resp: %+v", logoutResp)
	}
	if got := remote.revokeCalls.Load(); got != 1 {
		t.Fatalf("RevokeNativeSession calls = %d, want at most 1", got)
	}

	hookMu.Lock()
	if len(hookEvents) != 1 || hookEvents[0].SessionID != "sess_1" || hookEvents[0].Revision != statusBefore.Revision+1 {
		t.Fatalf("unexpected OnLogout hook events: %+v", hookEvents)
	}
	hookMu.Unlock()

	// Verify tombstone on disk contains no secret grant and retains non-secret session_id.
	rawTombstone, err := os.ReadFile(StateFilePath(serviceDir))
	if err != nil {
		t.Fatalf("read tombstone state.json: %v", err)
	}
	if bytes.Contains(rawTombstone, []byte("root_grant_secret_value")) {
		t.Fatalf("tombstone state.json retained secret grant: %s", string(rawTombstone))
	}
	var tombstone PersistedState
	if decErr := json.Unmarshal(rawTombstone, &tombstone, json.RejectUnknownMembers(true)); decErr != nil {
		t.Fatalf("decode tombstone: %v", decErr)
	}
	if tombstone.Mode != owneripc.ModeSignedOut || tombstone.Grant != "" || tombstone.SessionID != "sess_1" || tombstone.Revision != statusBefore.Revision+1 || tombstone.LinkBinding != nil {
		t.Fatalf("unexpected tombstone: %+v", tombstone)
	}

	// Restart service from disk: tombstone must keep service signed_out and never restore old grant.
	if closeErr := svc.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	restarted, err := NewService(Config{ServiceDir: serviceDir, Remote: remote, Clock: clk.Now})
	if err != nil {
		t.Fatalf("NewService after logout: %v", err)
	}
	t.Cleanup(func() { _ = restarted.Close() })

	restartedStatus, err := restarted.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil || restartedStatus.Mode != owneripc.ModeSignedOut || restartedStatus.Revision != tombstone.Revision || restartedStatus.SessionID != "sess_1" || restartedStatus.LinkBound {
		t.Fatalf("restarted status = %+v, err = %v", restartedStatus, err)
	}
	if _, accErr := restarted.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI}); !errors.Is(accErr, owneripc.ErrSignedOut) {
		t.Fatalf("Access after tombstone reload err = %v, want ErrSignedOut", accErr)
	}
	if got := remote.revokeCalls.Load(); got != 1 {
		t.Fatalf("RevokeNativeSession unexpectedly retried after restart: calls=%d", got)
	}
}

func TestStatusLongPollWakeupOnRevisionChange(t *testing.T) {
	serviceDir := newTestServiceDir(t)
	clk := newFakeClock(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC))
	remote := &fakeRemote{}

	svc, err := NewService(Config{ServiceDir: serviceDir, Remote: remote, Clock: clk.Now})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	authCtx := loginTestService(t, svc, remote, clk)

	// 1. Wake up when Team advances revision from 1 to 2.
	waitRev1 := authCtx.Revision
	respCh := make(chan owneripc.StatusResponse, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, callErr := svc.Status(t.Context(), owneripc.StatusRequest{
			WaitAfterRevision: &waitRev1,
			Timeout:           5 * time.Second,
		})
		if callErr != nil {
			errCh <- callErr
			return
		}
		respCh <- resp
	}()
	time.Sleep(30 * time.Millisecond)

	if _, teamErr := svc.Team(t.Context(), owneripc.TeamRequest{
		TargetTeamID:     "team_2",
		ExpectedRevision: authCtx.Revision,
	}); teamErr != nil {
		t.Fatalf("Team: %v", teamErr)
	}
	select {
	case callErr := <-errCh:
		t.Fatalf("Status wait returned err: %v", callErr)
	case resp := <-respCh:
		if resp.Revision != 2 || resp.TeamID != "team_2" || resp.Mode != owneripc.ModeActive {
			t.Fatalf("unexpected woken status after Team: %+v", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Status wakeup after Team")
	}

	// 2. Wake up when Logout advances revision from 2 to 3.
	waitRev2 := uint64(2)
	go func() {
		resp, callErr := svc.Status(t.Context(), owneripc.StatusRequest{
			WaitAfterRevision: &waitRev2,
			Timeout:           5 * time.Second,
		})
		if callErr != nil {
			errCh <- callErr
			return
		}
		respCh <- resp
	}()
	time.Sleep(30 * time.Millisecond)

	if _, logoutErr := svc.Logout(t.Context(), owneripc.LogoutRequest{ExpectedRevision: 2}); logoutErr != nil {
		t.Fatalf("Logout: %v", logoutErr)
	}
	select {
	case callErr := <-errCh:
		t.Fatalf("Status wait after Logout err: %v", callErr)
	case resp := <-respCh:
		if resp.Revision != 3 || resp.Mode != owneripc.ModeSignedOut {
			t.Fatalf("unexpected woken status after Logout: %+v", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Status wakeup after Logout")
	}

	// 3. Returns cleanly on timeout when revision does not advance.
	waitRev3 := uint64(3)
	timeoutResp, err := svc.Status(t.Context(), owneripc.StatusRequest{
		WaitAfterRevision: &waitRev3,
		Timeout:           50 * time.Millisecond,
	})
	if err != nil || timeoutResp.Revision != 3 {
		t.Fatalf("Status timeout = %+v, err = %v", timeoutResp, err)
	}

	// 4. Returns ctx.Err() when context is canceled.
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, cancelErr := svc.Status(cancelCtx, owneripc.StatusRequest{
		WaitAfterRevision: &waitRev3,
		Timeout:           5 * time.Second,
	}); !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("Status canceled err = %v, want context.Canceled", cancelErr)
	}
}

func TestInternalLinkTicketAndOwnerIPCLinkExclusion(t *testing.T) {
	serviceDir := newTestServiceDir(t)
	clk := newFakeClock(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC))
	remote := &fakeRemote{}

	var revokedMu sync.Mutex
	var revokedEvents []RevokedEvent
	svc, err := NewService(Config{
		ServiceDir: serviceDir,
		Remote:     remote,
		Clock:      clk.Now,
		OnRevoked: func(_ context.Context, ev RevokedEvent) {
			revokedMu.Lock()
			revokedEvents = append(revokedEvents, ev)
			revokedMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	loginTestService(t, svc, remote, clk)

	// External owneripc.Access MUST strictly forbid link audience.
	if _, linkErr := svc.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.Audience("link")}); !errors.Is(linkErr, owneripc.ErrAudienceForbidden) {
		t.Fatalf("Access(link) err = %v, want ErrAudienceForbidden", linkErr)
	}
	if remote.issueCalls.Load() != 0 {
		t.Fatalf("Access(link) unexpectedly hit remote %d times", remote.issueCalls.Load())
	}

	// Internal IssueLinkTicket succeeds and singleflight-caches link tickets.
	remote.issueFn = func(_ context.Context, req IssueTicketParams) (IssuedTicket, error) {
		if req.Audience != TicketAudienceLink || req.WorkspaceCredentialID != "wcr_42" {
			t.Errorf("unexpected link issue params: aud=%q wcr=%q", req.Audience, req.WorkspaceCredentialID)
		}
		return IssuedTicket{
			AccessToken:       "link_tok_1",
			TicketID:          "link_tkt_1",
			TeamID:            "team_1",
			ContextGeneration: 1,
			ExpiresAt:         clk.Now().Add(5 * time.Minute),
		}, nil
	}
	lt1, err := svc.IssueLinkTicket(t.Context(), "wcr_42")
	if err != nil || lt1.AccessToken != "link_tok_1" || lt1.TicketID != "link_tkt_1" || lt1.WorkspaceCredentialID != "wcr_42" {
		t.Fatalf("IssueLinkTicket = %+v, err = %v", lt1, err)
	}
	lt2, err := svc.IssueLinkTicket(t.Context(), "wcr_42")
	if err != nil || lt2.AccessToken != "link_tok_1" || remote.issueCalls.Load() != 1 {
		t.Fatalf("cached IssueLinkTicket = %+v, calls=%d, err=%v", lt2, remote.issueCalls.Load(), err)
	}

	// Upstream revocation invalidates cached tickets, persists revoked state without grant, and triggers OnRevoked.
	remote.issueFn = func(_ context.Context, _ IssueTicketParams) (IssuedTicket, error) {
		return IssuedTicket{}, ErrRemoteSessionRevoked
	}
	if _, refErr := svc.RefreshLinkTicket(t.Context(), "wcr_42", "link_tkt_1"); !errors.Is(refErr, owneripc.ErrRevoked) {
		t.Fatalf("RefreshLinkTicket on revoked session err = %v, want ErrRevoked", refErr)
	}
	revokedMu.Lock()
	if len(revokedEvents) != 1 || revokedEvents[0].Mode != owneripc.ModeRevoked || revokedEvents[0].SessionID != "sess_1" {
		t.Fatalf("unexpected OnRevoked events: %+v", revokedEvents)
	}
	revokedMu.Unlock()

	if _, postErr := svc.IssueLinkTicket(t.Context(), "wcr_42"); !errors.Is(postErr, owneripc.ErrRevoked) {
		t.Fatalf("subsequent IssueLinkTicket err = %v, want ErrRevoked", postErr)
	}
	rawState, err := os.ReadFile(StateFilePath(serviceDir))
	if err != nil {
		t.Fatalf("read state.json after revoke: %v", err)
	}
	if bytes.Contains(rawState, []byte("root_grant_secret_value")) {
		t.Fatalf("revoked state.json retained root grant: %s", string(rawState))
	}
}

func TestLinkBindingCheckAndTargetDrift(t *testing.T) {
	serviceDir := newTestServiceDir(t)
	clk := newFakeClock(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC))
	remote := &fakeRemote{}

	svc, err := NewService(Config{ServiceDir: serviceDir, Remote: remote, Clock: clk.Now})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	loginTestService(t, svc, remote, clk)

	if _, chkErr := svc.CheckLinkBinding("https://api.example.com", "https://connector.example.com", "ws_1"); !errors.Is(chkErr, ErrLinkNotBound) {
		t.Fatalf("CheckLinkBinding unbound err = %v, want ErrLinkNotBound", chkErr)
	}

	// Drifted API base during SetLinkBinding must be rejected.
	if setErr := svc.SetLinkBinding(LinkBinding{
		WorkspaceID:    "ws_1",
		CredentialID:   "wcr_1",
		APIBase:        "https://evil.example.com",
		ConnectorBase:  "https://connector.example.com",
		BindingVersion: 1,
	}); !errors.Is(setErr, ErrLinkBindingMismatch) {
		t.Fatalf("SetLinkBinding drifted API err = %v, want ErrLinkBindingMismatch", setErr)
	}

	wantBinding := LinkBinding{
		WorkspaceID:    "ws_1",
		CredentialID:   "wcr_1",
		APIBase:        "https://api.example.com",
		ConnectorBase:  "https://connector.example.com",
		BindingVersion: 2,
	}
	if setErr := svc.SetLinkBinding(wantBinding); setErr != nil {
		t.Fatalf("SetLinkBinding: %v", setErr)
	}
	got, err := svc.CheckLinkBinding("https://API.Example.com/", "https://connector.example.com/", "ws_1")
	if err != nil || got != wantBinding {
		t.Fatalf("CheckLinkBinding match = %+v, err = %v", got, err)
	}

	// Drift on any of api_base, connector_base, or workspace_id must be rejected.
	if _, driftErr := svc.CheckLinkBinding("https://other.example.com", "https://connector.example.com", "ws_1"); !errors.Is(driftErr, ErrLinkBindingMismatch) {
		t.Fatalf("CheckLinkBinding api drift err = %v, want ErrLinkBindingMismatch", driftErr)
	}
	if _, driftErr := svc.CheckLinkBinding("https://api.example.com", "https://other-conn.example.com", "ws_1"); !errors.Is(driftErr, ErrLinkBindingMismatch) {
		t.Fatalf("CheckLinkBinding connector drift err = %v, want ErrLinkBindingMismatch", driftErr)
	}
	if _, driftErr := svc.CheckLinkBinding("https://api.example.com", "https://connector.example.com", "ws_other"); !errors.Is(driftErr, ErrLinkBindingMismatch) {
		t.Fatalf("CheckLinkBinding workspace drift err = %v, want ErrLinkBindingMismatch", driftErr)
	}

	if clrErr := svc.ClearLinkBinding(); clrErr != nil {
		t.Fatalf("ClearLinkBinding: %v", clrErr)
	}
	if _, ok := svc.LinkBinding(); ok {
		t.Fatal("LinkBinding still present after ClearLinkBinding")
	}
}

func TestOwnerInstanceLockExclusionAndRelease(t *testing.T) {
	serviceDir := newTestServiceDir(t)

	lock1, err := AcquireOwnerInstanceLock(serviceDir)
	if err != nil {
		t.Fatalf("AcquireOwnerInstanceLock(1): %v", err)
	}
	t.Cleanup(func() { _ = lock1.Release() })

	if lock1.Path() != LockFilePath(serviceDir) {
		t.Fatalf("lock path = %q, want %q", lock1.Path(), LockFilePath(serviceDir))
	}
	info, err := os.Stat(lock1.Path())
	if err != nil || !lock1.Matches(info) {
		t.Fatalf("lock.Matches = false, err = %v", err)
	}

	if _, heldErr := AcquireOwnerInstanceLock(serviceDir); !errors.Is(heldErr, ErrLockHeld) {
		t.Fatalf("second AcquireOwnerInstanceLock err = %v, want ErrLockHeld", heldErr)
	}

	if relErr := lock1.Release(); relErr != nil {
		t.Fatalf("lock1.Release: %v", relErr)
	}
	// Re-releasing must be idempotent.
	if relErr := lock1.Release(); relErr != nil {
		t.Fatalf("lock1.Release(second): %v", relErr)
	}

	lock2, err := AcquireOwnerInstanceLock(serviceDir)
	if err != nil {
		t.Fatalf("AcquireOwnerInstanceLock after release: %v", err)
	}
	if relErr := lock2.Release(); relErr != nil {
		t.Fatalf("lock2.Release: %v", relErr)
	}
}

func TestBindLinkStatusLocalWorkspaceTombstonesAndReadStateSummary(t *testing.T) {
	serviceDir := newTestServiceDir(t)
	clk := newFakeClock(time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC))

	// ReadStateSummary must remain strictly read-only when owner dir does not exist yet.
	if sum, found, err := ReadStateSummary(serviceDir); err != nil || found || sum.LinkMigrated {
		t.Fatalf("ReadStateSummary(missing) = (%+v, %t, %v), want empty/false/nil", sum, found, err)
	}
	if _, statErr := os.Lstat(OwnerDir(serviceDir)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("ReadStateSummary unexpectedly created owner dir: %v", statErr)
	}

	remote := &fakeRemote{}
	remote.issueFn = func(_ context.Context, req IssueTicketParams) (IssuedTicket, error) {
		if req.Audience == TicketAudienceLink {
			return IssuedTicket{
				AccessToken:       "tok_verify_" + req.WorkspaceCredentialID,
				TicketID:          "tkt_verify_" + req.WorkspaceCredentialID,
				TeamID:            "team_1",
				ContextGeneration: req.ExpectedContextGeneration,
				ExpiresAt:         clk.Now().Add(2 * time.Minute),
			}, nil
		}
		return IssuedTicket{}, errors.New("unexpected audience")
	}
	localWS := &owneripc.LocalWorkspaceInfo{
		WorkspaceID:   "wks_local_1",
		APIBase:       "https://api.example.com",
		ConnectorBase: "https://connector.example.com",
	}
	var onBindCalls int
	var hookBindings []LinkBinding
	svc, err := NewService(Config{
		ServiceDir:    serviceDir,
		Remote:        remote,
		DefaultServer: "https://api.example.com",
		Clock:         clk.Now,
		LocalWorkspaceProvider: func() *owneripc.LocalWorkspaceInfo {
			cp := *localWS
			return &cp
		},
		OnBindLink: func(_ context.Context, b LinkBinding) error {
			onBindCalls++
			if b.WorkspaceID != "wks_local_1" {
				return errors.New("unexpected workspace")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.AddLinkBindingHook(func(_ context.Context, b LinkBinding) {
		hookBindings = append(hookBindings, b)
	})
	defer func() { _ = svc.Close() }()

	// Signed-out status exposes non-secret local_workspace with bound=false.
	signedOutStatus, err := svc.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil || signedOutStatus.LocalWorkspace == nil || signedOutStatus.LocalWorkspace.Bound || signedOutStatus.LocalWorkspace.WorkspaceID != "wks_local_1" {
		t.Fatalf("signed-out Status = (%+v, %v)", signedOutStatus, err)
	}
	if _, bindErr := svc.BindLink(t.Context(), owneripc.LinkBindingRequest{
		WorkspaceID:      "wks_local_1",
		CredentialID:     "wcr_1",
		APIBase:          "https://api.example.com",
		ConnectorBase:    "https://connector.example.com",
		ExpectedRevision: signedOutStatus.Revision,
	}); !errors.Is(bindErr, owneripc.ErrSignedOut) {
		t.Fatalf("BindLink while signed out = %v, want ErrSignedOut", bindErr)
	}

	// Sign in and verify BindLink rejects stale revisions and tampered targets.
	loginTestService(t, svc, remote, clk)
	activeStatus, err := svc.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil || activeStatus.Mode != owneripc.ModeActive || activeStatus.LocalWorkspace == nil || activeStatus.LocalWorkspace.Bound {
		t.Fatalf("active Status before bind = (%+v, %v)", activeStatus, err)
	}
	if _, revErr := svc.BindLink(t.Context(), owneripc.LinkBindingRequest{
		WorkspaceID:      "wks_local_1",
		CredentialID:     "wcr_1",
		APIBase:          "https://api.example.com",
		ConnectorBase:    "https://connector.example.com",
		ExpectedRevision: activeStatus.Revision + 99,
	}); !errors.Is(revErr, owneripc.ErrRevisionMismatch) {
		t.Fatalf("BindLink stale revision = %v, want ErrRevisionMismatch", revErr)
	}
	if _, driftErr := svc.BindLink(t.Context(), owneripc.LinkBindingRequest{
		WorkspaceID:      "wks_other",
		CredentialID:     "wcr_1",
		APIBase:          "https://api.example.com",
		ConnectorBase:    "https://connector.example.com",
		ExpectedRevision: activeStatus.Revision,
	}); !errors.Is(driftErr, owneripc.ErrConflict) {
		t.Fatalf("BindLink tampered workspace = %v, want ErrConflict", driftErr)
	}
	if _, driftErr := svc.BindLink(t.Context(), owneripc.LinkBindingRequest{
		WorkspaceID:      "wks_local_1",
		CredentialID:     "wcr_1",
		APIBase:          "https://evil.example.com",
		ConnectorBase:    "https://connector.example.com",
		ExpectedRevision: activeStatus.Revision,
	}); !errors.Is(driftErr, owneripc.ErrConflict) {
		t.Fatalf("BindLink tampered APIBase = %v, want ErrConflict", driftErr)
	}

	// Valid BindLink persists binding + link_migrated=true, advances revision, and fires callbacks.
	bindResp, err := svc.BindLink(t.Context(), owneripc.LinkBindingRequest{
		WorkspaceID:      "wks_local_1",
		CredentialID:     "wcr_native_1",
		APIBase:          "https://api.example.com/",
		ConnectorBase:    "https://connector.example.com/",
		ExpectedRevision: activeStatus.Revision,
	})
	if err != nil || !bindResp.Bound || bindResp.WorkspaceID != "wks_local_1" || bindResp.CredentialID != "wcr_native_1" || bindResp.Revision != activeStatus.Revision+1 {
		t.Fatalf("BindLink = (%+v, %v)", bindResp, err)
	}
	if onBindCalls != 1 || len(hookBindings) != 1 || hookBindings[0].CredentialID != "wcr_native_1" {
		t.Fatalf("bind callbacks = (onBind=%d, hooks=%+v)", onBindCalls, hookBindings)
	}
	if !svc.LinkMigrated() {
		t.Fatal("expected LinkMigrated() true after BindLink")
	}

	boundStatus, err := svc.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil || !boundStatus.LinkBound || boundStatus.LocalWorkspace == nil || !boundStatus.LocalWorkspace.Bound || boundStatus.LocalWorkspace.CredentialID != "wcr_native_1" {
		t.Fatalf("Status after BindLink = (%+v, %v)", boundStatus, err)
	}

	// ReadStateSummary exposes metadata without grant.
	sumActive, found, err := ReadStateSummary(serviceDir)
	if err != nil || !found || sumActive.Mode != owneripc.ModeActive || !sumActive.LinkMigrated || sumActive.LinkBinding == nil || sumActive.LinkBinding.CredentialID != "wcr_native_1" {
		t.Fatalf("ReadStateSummary(active) = (%+v, %t, %v)", sumActive, found, err)
	}

	// Logout clears grant & link_binding while preserving link_migrated=true in tombstone.
	logoutResp, err := svc.Logout(t.Context(), owneripc.LogoutRequest{ExpectedRevision: boundStatus.Revision})
	if err != nil || !logoutResp.LocalCleared || !logoutResp.LinkClosed {
		t.Fatalf("Logout = (%+v, %v)", logoutResp, err)
	}
	if !svc.LinkMigrated() {
		t.Fatal("expected LinkMigrated() to stay true after Logout")
	}
	afterLogoutStatus, err := svc.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil || afterLogoutStatus.Mode != owneripc.ModeSignedOut || afterLogoutStatus.LinkBound || afterLogoutStatus.LocalWorkspace == nil || afterLogoutStatus.LocalWorkspace.Bound || afterLogoutStatus.LocalWorkspace.CredentialID != "" {
		t.Fatalf("Status after Logout = (%+v, %v)", afterLogoutStatus, err)
	}
	rawTombstone, err := os.ReadFile(StateFilePath(serviceDir))
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	if strings.Contains(string(rawTombstone), "root_grant_secret_value") || !strings.Contains(string(rawTombstone), `"link_migrated":true`) {
		t.Fatalf("unexpected tombstone state.json: %s", string(rawTombstone))
	}
	sumTombstone, found, err := ReadStateSummary(serviceDir)
	if err != nil || !found || sumTombstone.Mode != owneripc.ModeSignedOut || !sumTombstone.LinkMigrated || sumTombstone.LinkBinding != nil {
		t.Fatalf("ReadStateSummary(tombstone) = (%+v, %t, %v)", sumTombstone, found, err)
	}

	// Reloading Service after restart preserves link_migrated=true and signed_out tombstone,
	// and re-signing in without binding still preserves link_migrated=true.
	_ = svc.Close()
	reloaded, err := NewService(Config{
		ServiceDir:    serviceDir,
		Remote:        remote,
		DefaultServer: "https://api.example.com",
		Clock:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewService(reloaded): %v", err)
	}
	defer func() { _ = reloaded.Close() }()
	if reloaded.Mode() != owneripc.ModeSignedOut || !reloaded.LinkMigrated() {
		t.Fatalf("reloaded mode=%s migrated=%t, want signed_out/true", reloaded.Mode(), reloaded.LinkMigrated())
	}
	loginTestService(t, reloaded, remote, clk)
	if !reloaded.LinkMigrated() {
		t.Fatal("expected LinkMigrated() preserved after re-login")
	}
	// Remote revocation terminal transition also preserves link_migrated=true.
	remote.issueFn = func(context.Context, IssueTicketParams) (IssuedTicket, error) {
		return IssuedTicket{}, ErrRemoteSessionRevoked
	}
	if _, accErr := reloaded.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI}); !errors.Is(accErr, owneripc.ErrRevoked) {
		t.Fatalf("Access on remote revoke = %v, want ErrRevoked", accErr)
	}
	sumRevoked, found, err := ReadStateSummary(serviceDir)
	if err != nil || !found || sumRevoked.Mode != owneripc.ModeRevoked || !sumRevoked.LinkMigrated || sumRevoked.LinkBinding != nil {
		t.Fatalf("ReadStateSummary(revoked) = (%+v, %t, %v)", sumRevoked, found, err)
	}
}

func TestLinkTenantSeparationAndTeamSwitchPreservesLinkTicket(t *testing.T) {
	serviceDir := newTestServiceDir(t)
	clk := newFakeClock(time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC))

	var (
		mu          sync.Mutex
		issuedReqs  []IssueTicketParams
		linkCounter int
		apiCounter  int
	)
	remote := &fakeRemote{
		issueFn: func(_ context.Context, req IssueTicketParams) (IssuedTicket, error) {
			mu.Lock()
			issuedReqs = append(issuedReqs, req)
			if req.Audience == TicketAudienceLink {
				linkCounter++
				n := linkCounter
				mu.Unlock()
				return IssuedTicket{
					AccessToken:       fmt.Sprintf("link_tok_%d", n),
					TicketID:          fmt.Sprintf("link_tkt_%d", n),
					TeamID:            "tnt_link_fixed",
					ContextGeneration: req.ExpectedContextGeneration,
					ExpiresAt:         clk.Now().Add(5 * time.Minute),
				}, nil
			}
			apiCounter++
			n := apiCounter
			mu.Unlock()
			return IssuedTicket{
				AccessToken:       fmt.Sprintf("api_tok_%d", n),
				TicketID:          fmt.Sprintf("api_tkt_%d", n),
				TeamID:            req.TeamID,
				ContextGeneration: req.ExpectedContextGeneration,
				ExpiresAt:         clk.Now().Add(5 * time.Minute),
			}, nil
		},
		switchFn: func(_ context.Context, req SwitchTeamParams) (SwitchedTeam, error) {
			return SwitchedTeam{
				TeamID:            req.TargetTeamID,
				ContextGeneration: req.ExpectedContextGeneration + 1,
			}, nil
		},
	}

	svc, err := NewService(Config{
		ServiceDir:    serviceDir,
		Remote:        remote,
		DefaultServer: "https://api.example.com",
		Clock:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	loginTestService(t, svc, remote, clk)
	st, err := svc.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}

	if _, bindErr := svc.BindLink(t.Context(), owneripc.LinkBindingRequest{
		WorkspaceID:      "wks_1",
		CredentialID:     "wcr_1",
		APIBase:          "https://api.example.com",
		ConnectorBase:    "https://connector.example.com",
		ExpectedRevision: st.Revision,
		LinkTenantID:     "tnt_link_fixed",
	}); bindErr != nil {
		t.Fatalf("BindLink: %v", bindErr)
	}
	binding, ok := svc.LinkBinding()
	if !ok || binding.LinkTenantID != "tnt_link_fixed" {
		t.Fatalf("LinkBinding = (%+v, %t), want LinkTenantID=tnt_link_fixed", binding, ok)
	}

	apiBefore, err := svc.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
	if err != nil || apiBefore.TeamID != "team_1" {
		t.Fatalf("Access before switch = (%+v, %v)", apiBefore, err)
	}
	linkBefore, err := svc.IssueLinkTicket(t.Context(), "wcr_1")
	if err != nil || linkBefore.TeamID != "tnt_link_fixed" {
		t.Fatalf("IssueLinkTicket before switch = (%+v, %v)", linkBefore, err)
	}

	st2, err := svc.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil {
		t.Fatalf("Status before team switch: %v", err)
	}
	if _, teamErr := svc.Team(t.Context(), owneripc.TeamRequest{
		TargetTeamID:     "team_2",
		ExpectedRevision: st2.Revision,
	}); teamErr != nil {
		t.Fatalf("Team switch: %v", teamErr)
	}

	linkAfter, err := svc.IssueLinkTicket(t.Context(), "wcr_1")
	if err != nil || linkAfter.AccessToken != linkBefore.AccessToken || linkAfter.TeamID != "tnt_link_fixed" {
		t.Fatalf("LINK ticket not preserved across team switch: before=%+v after=%+v err=%v", linkBefore, linkAfter, err)
	}
	apiAfter, err := svc.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
	if err != nil || apiAfter.TeamID != "team_2" || apiAfter.AccessToken == apiBefore.AccessToken {
		t.Fatalf("API ticket not refreshed for team_2: before=%+v after=%+v err=%v", apiBefore, apiAfter, err)
	}

	linkRefreshed, err := svc.RefreshLinkTicket(t.Context(), "wcr_1", linkAfter.TicketID)
	if err != nil || linkRefreshed.TeamID != "tnt_link_fixed" {
		t.Fatalf("RefreshLinkTicket after team switch = (%+v, %v)", linkRefreshed, err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, req := range issuedReqs {
		if req.Audience == TicketAudienceLink && req.TeamID == "team_2" {
			t.Fatalf("LINK ticket erroneously fell back to active CLI team_2: %+v", req)
		}
	}
}

func TestBindLinkFreshVerificationAndClearBindingPreservesRootGrant(t *testing.T) {
	serviceDir := newTestServiceDir(t)
	clk := newFakeClock(time.Date(2026, 12, 31, 16, 0, 0, 0, time.UTC))

	var (
		mu         sync.Mutex
		linkCalls  int
		returnTeam = "tnt_link"
	)
	remote := &fakeRemote{
		issueFn: func(_ context.Context, req IssueTicketParams) (IssuedTicket, error) {
			mu.Lock()
			defer mu.Unlock()
			if req.Audience == TicketAudienceLink {
				linkCalls++
				return IssuedTicket{
					AccessToken:       fmt.Sprintf("link_tok_%d", linkCalls),
					TicketID:          fmt.Sprintf("link_tkt_%d", linkCalls),
					TeamID:            returnTeam,
					ContextGeneration: req.ExpectedContextGeneration,
					ExpiresAt:         clk.Now().Add(5 * time.Minute),
				}, nil
			}
			return IssuedTicket{
				AccessToken:       "api_tok_keep",
				TicketID:          "api_tkt_keep",
				TeamID:            req.TeamID,
				ContextGeneration: req.ExpectedContextGeneration,
				ExpiresAt:         clk.Now().Add(5 * time.Minute),
			}, nil
		},
	}

	svc, err := NewService(Config{
		ServiceDir:    serviceDir,
		Remote:        remote,
		DefaultServer: "https://api.example.com",
		Clock:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	loginTestService(t, svc, remote, clk)
	st, err := svc.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}

	mu.Lock()
	returnTeam = "tnt_other"
	mu.Unlock()
	if _, bindErr := svc.BindLink(t.Context(), owneripc.LinkBindingRequest{
		WorkspaceID:      "wks_1",
		CredentialID:     "wcr_1",
		APIBase:          "https://api.example.com",
		ConnectorBase:    "https://connector.example.com",
		ExpectedRevision: st.Revision,
		LinkTenantID:     "tnt_link",
	}); !errors.Is(bindErr, owneripc.ErrConflict) {
		t.Fatalf("BindLink with mismatched tenant = %v, want ErrConflict", bindErr)
	}
	if _, ok := svc.LinkBinding(); ok {
		t.Fatal("failed BindLink must not persist binding")
	}

	mu.Lock()
	returnTeam = "tnt_link"
	mu.Unlock()
	if _, tktErr := svc.IssueLinkTicket(t.Context(), "wcr_1"); tktErr != nil {
		t.Fatalf("pre-seed LINK cache: %v", tktErr)
	}
	mu.Lock()
	beforeBindCalls := linkCalls
	mu.Unlock()
	if _, bindErr := svc.BindLink(t.Context(), owneripc.LinkBindingRequest{
		WorkspaceID:      "wks_1",
		CredentialID:     "wcr_1",
		APIBase:          "https://api.example.com",
		ConnectorBase:    "https://connector.example.com",
		ExpectedRevision: st.Revision,
		LinkTenantID:     "tnt_link",
		ForceVerify:      true,
	}); bindErr != nil {
		t.Fatalf("BindLink: %v", bindErr)
	}
	mu.Lock()
	afterBindCalls := linkCalls
	mu.Unlock()
	if afterBindCalls != beforeBindCalls+1 {
		t.Fatalf("BindLink did not perform fresh uncached LINK ticket verification: before=%d after=%d", beforeBindCalls, afterBindCalls)
	}

	apiBefore, err := svc.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
	if err != nil {
		t.Fatalf("Access before ClearLinkBinding: %v", err)
	}
	cleared, err := svc.ClearLinkBindingIfMatch("wks_other", "wcr_1")
	if err != nil || cleared {
		t.Fatalf("ClearLinkBindingIfMatch mismatched workspace = (%t, %v), want (false, nil)", cleared, err)
	}
	cleared, err = svc.ClearLinkBindingIfMatch("wks_1", "wcr_1")
	if err != nil || !cleared {
		t.Fatalf("ClearLinkBindingIfMatch matching workspace = (%t, %v), want (true, nil)", cleared, err)
	}
	if svc.Mode() != owneripc.ModeActive {
		t.Fatalf("Mode after ClearLinkBinding = %s, want active (root grant must remain valid)", svc.Mode())
	}
	if _, ok := svc.LinkBinding(); ok {
		t.Fatal("expected LinkBinding cleared")
	}
	apiAfter, err := svc.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI})
	if err != nil || apiAfter.AccessToken != apiBefore.AccessToken {
		t.Fatalf("API access broken after ClearLinkBinding: before=%+v after=%+v err=%v", apiBefore, apiAfter, err)
	}
}

func TestLegacyOwnerStateWithoutLinkTenantIDLoadsCleanly(t *testing.T) {
	serviceDir := newTestServiceDir(t)
	clk := newFakeClock(time.Date(2026, 12, 31, 17, 0, 0, 0, time.UTC))
	ownerDir := OwnerDir(serviceDir)
	if err := os.MkdirAll(ownerDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	legacyJSON := `{
  "schema": 1,
  "mode": "active",
  "revision": 4,
  "server": "https://api.example.com",
  "connector": "https://connector.example.com",
  "session_id": "ses_legacy",
  "user_id": "usr_legacy",
  "team_id": "tnt_active_cli",
  "context_generation": 2,
  "grant": "mc_ng_legacy_valid_grant",
  "link_binding": {
    "workspace_id": "wks_legacy",
    "credential_id": "wcr_legacy",
    "api_base": "https://api.example.com",
    "connector_base": "https://connector.example.com",
    "binding_version": 1
  },
  "link_migrated": true
}`
	if err := os.WriteFile(StateFilePath(serviceDir), []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	var gotReq IssueTicketParams
	remote := &fakeRemote{
		issueFn: func(_ context.Context, req IssueTicketParams) (IssuedTicket, error) {
			gotReq = req
			return IssuedTicket{
				AccessToken:       "link_tok_legacy",
				TicketID:          "link_tkt_legacy",
				TeamID:            "tnt_server_pinned",
				ContextGeneration: req.ExpectedContextGeneration,
				ExpiresAt:         clk.Now().Add(5 * time.Minute),
			}, nil
		},
	}
	svc, err := NewService(Config{
		ServiceDir: serviceDir,
		Remote:     remote,
		Clock:      clk.Now,
	})
	if err != nil {
		t.Fatalf("NewService on legacy state.json: %v", err)
	}
	defer func() { _ = svc.Close() }()
	if svc.Mode() != owneripc.ModeActive {
		t.Fatalf("Mode = %s, want active", svc.Mode())
	}
	tkt, err := svc.IssueLinkTicket(t.Context(), "wcr_legacy")
	if err != nil {
		t.Fatalf("IssueLinkTicket: %v", err)
	}
	if gotReq.TeamID != "" {
		t.Fatalf("legacy LINK ticket must omit TeamID rather than falling back to active CLI team, got %q", gotReq.TeamID)
	}
	if tkt.TeamID != "tnt_server_pinned" {
		t.Fatalf("returned ticket TeamID = %q, want tnt_server_pinned", tkt.TeamID)
	}
}

func TestLinkCredentialInvalidClearsOnlyBindingPreservingRootGrant(t *testing.T) {
	serviceDir := newTestServiceDir(t)
	clk := newFakeClock(time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC))
	var nextErr error
	remote := &fakeRemote{
		issueFn: func(_ context.Context, req IssueTicketParams) (IssuedTicket, error) {
			if nextErr != nil {
				return IssuedTicket{}, nextErr
			}
			return IssuedTicket{
				AccessToken:       "tok_" + string(req.Audience),
				TicketID:          "tkt_" + string(req.Audience),
				TeamID:            "tnt_1",
				ContextGeneration: req.ExpectedContextGeneration,
				ExpiresAt:         clk.Now().Add(5 * time.Minute),
			}, nil
		},
	}
	svc, err := NewService(Config{
		ServiceDir:    serviceDir,
		Remote:        remote,
		DefaultServer: "https://api.example.com",
		Clock:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()
	authCtx := loginTestService(t, svc, remote, clk)

	var clearedBindings []LinkBinding
	svc.AddLinkBindingClearedHook(func(_ context.Context, b LinkBinding) {
		clearedBindings = append(clearedBindings, b)
	})

	if _, bindErr := svc.BindLink(t.Context(), owneripc.LinkBindingRequest{
		WorkspaceID:      "ws_offline",
		CredentialID:     "wcr_offline",
		APIBase:          "https://api.example.com",
		ConnectorBase:    "https://connector.example.com",
		ExpectedRevision: authCtx.Revision,
		LinkTenantID:     "tnt_1",
		ForceVerify:      true,
	}); bindErr != nil {
		t.Fatalf("BindLink: %v", bindErr)
	}

	// Transient outage or workspace disabled/forbidden must NEVER clear LinkBinding.
	nextErr = errors.New("upstream unavailable")
	if _, tktErr := svc.IssueLinkTicket(t.Context(), "wcr_offline"); !errors.Is(tktErr, owneripc.ErrInternal) {
		t.Fatalf("transient IssueLinkTicket err = %v, want ErrInternal", tktErr)
	}
	if _, ok := svc.LinkBinding(); !ok {
		t.Fatal("transient error must preserve LinkBinding")
	}
	nextErr = ErrRemoteTeamForbidden
	if _, tktErr := svc.IssueLinkTicket(t.Context(), "wcr_offline"); !errors.Is(tktErr, owneripc.ErrTeamForbidden) {
		t.Fatalf("forbidden IssueLinkTicket err = %v, want ErrTeamForbidden", tktErr)
	}
	if _, ok := svc.LinkBinding(); !ok {
		t.Fatal("team forbidden error must preserve LinkBinding")
	}
	if len(clearedBindings) != 0 {
		t.Fatalf("cleared hook must not fire on non-invalid errors, got %d", len(clearedBindings))
	}

	// Offline single-binding revocation returns ErrRemoteLinkCredentialInvalid:
	// must clear LinkBinding, keep ModeActive root grant, and fire cleared hook.
	nextErr = ErrRemoteLinkCredentialInvalid
	if _, invErr := svc.IssueLinkTicket(t.Context(), "wcr_offline"); !errors.Is(invErr, ErrLinkCredentialInvalid) {
		t.Fatalf("revoked IssueLinkTicket err = %v, want ErrLinkCredentialInvalid", invErr)
	}
	if svc.Mode() != owneripc.ModeActive {
		t.Fatalf("Mode = %s, want active root grant preserved", svc.Mode())
	}
	if _, ok := svc.LinkBinding(); ok {
		t.Fatal("expected LinkBinding to be cleared after ErrRemoteLinkCredentialInvalid")
	}
	if len(clearedBindings) != 1 || clearedBindings[0].CredentialID != "wcr_offline" {
		t.Fatalf("clearedBindings = %+v, want [wcr_offline]", clearedBindings)
	}

	// Root grant still works for API tickets and re-binding a new credential.
	nextErr = nil
	if _, accErr := svc.Access(t.Context(), owneripc.AccessRequest{Audience: owneripc.AudienceAPI}); accErr != nil {
		t.Fatalf("API Access after single link revocation must succeed: %v", accErr)
	}
	stAfter, err := svc.Status(t.Context(), owneripc.StatusRequest{})
	if err != nil {
		t.Fatalf("Status after clear: %v", err)
	}
	if _, rebindErr := svc.BindLink(t.Context(), owneripc.LinkBindingRequest{
		WorkspaceID:      "ws_offline",
		CredentialID:     "wcr_rebound",
		APIBase:          "https://api.example.com",
		ConnectorBase:    "https://connector.example.com",
		ExpectedRevision: stAfter.Revision,
		LinkTenantID:     "tnt_1",
		ForceVerify:      true,
	}); rebindErr != nil {
		t.Fatalf("re-BindLink after offline revocation: %v", rebindErr)
	}
	sum, found, err := ReadStateSummary(serviceDir)
	if err != nil || !found || sum.UserID == "" || sum.LinkBinding == nil || sum.LinkBinding.CredentialID != "wcr_rebound" {
		t.Fatalf("ReadStateSummary = (%+v, found=%t, err=%v), want rebound credential + UserID", sum, found, err)
	}
}
