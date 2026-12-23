package workspacedeps

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/felinics/memoh/internal/workspace/bridge"
)

// DefaultUpdateCheckInterval is how often the update worker runs a round.
const DefaultUpdateCheckInterval = 24 * time.Hour

// UpdateWorker periodically runs check_update for installed dependencies
// that have a check_update script and no pin. Only running
// bot workspaces are checked; stopped workspaces are left alone.
type UpdateWorker struct {
	service  *Service
	interval time.Duration
	logger   *slog.Logger
	// ctxFactory derives the context each round runs under; the default is
	// the identity. Team scoping needs nothing here: the PostgreSQL store
	// binds the team per pooled connection (see store_pg.go), so a plain
	// background context behaves like a request context. The seam exists for
	// per-round deadlines or tracing.
	ctxFactory func(context.Context) context.Context
	// newTicker is replaced by tests to drive rounds manually.
	newTicker func(time.Duration) (<-chan time.Time, func())

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// NewUpdateWorker returns a stopped worker. A non-positive interval selects
// DefaultUpdateCheckInterval.
func NewUpdateWorker(s *Service, interval time.Duration, logger *slog.Logger) *UpdateWorker {
	if s == nil {
		panic("workspacedeps: update worker needs a service")
	}
	if interval <= 0 {
		interval = DefaultUpdateCheckInterval
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &UpdateWorker{
		service:    s,
		interval:   interval,
		logger:     logger.With(slog.String("component", "workspacedeps_update_worker")),
		ctxFactory: func(ctx context.Context) context.Context { return ctx },
		newTicker: func(d time.Duration) (<-chan time.Time, func()) {
			ticker := time.NewTicker(d)
			return ticker.C, ticker.Stop
		},
	}
}

// SetContextFactory installs the function that binds each round's context
// (typically to the team). It must be called before Start.
func (w *UpdateWorker) SetContextFactory(fn func(context.Context) context.Context) {
	if fn == nil {
		return
	}
	w.ctxFactory = fn
}

// Start begins ticking in the background. The loop detaches from ctx's
// cancellation and runs until Stop; starting twice is a no-op.
func (w *UpdateWorker) Start(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel != nil {
		return
	}
	loopCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	w.cancel = cancel
	w.done = make(chan struct{})
	go w.loop(loopCtx, w.done)
}

// Stop ends the loop and waits for a round in flight to finish.
func (w *UpdateWorker) Stop() {
	w.mu.Lock()
	cancel, done := w.cancel, w.done
	w.cancel, w.done = nil, nil
	w.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

func (w *UpdateWorker) loop(ctx context.Context, done chan struct{}) {
	defer close(done)
	ticks, stop := w.newTicker(w.interval)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			checks, err := w.RunOnce(ctx)
			if err != nil {
				w.logger.WarnContext(ctx, "dependency update check round finished with errors",
					slog.Int("checks", checks),
					slog.Any("error", err),
				)
			}
		}
	}
}

// checkGroup is one upstream query shared by every record with the same
// dependency, version in effect, and platform.
type checkGroup struct {
	dep      groupKey
	client   *bridge.Client
	dataRoot string
	platform Platform
	members  []Installation
}

type groupKey struct {
	version string
	depID   string
	os      string
	arch    string
	libc    string
}

// RunOnce performs one round: installed, unpinned dependencies with a
// check_update script on running native workspaces are grouped by
// (dependency, version in effect, platform), each group runs check_update
// once, and the result fans out to every member. It returns how many
// upstream checks ran.
func (w *UpdateWorker) RunOnce(ctx context.Context) (int, error) {
	ctx, _, catalogErr := w.service.prepareCatalog(ctx, true, false)
	if catalogErr != nil {
		return 0, catalogErr
	}
	ctx = w.ctxFactory(ctx)
	s := w.service
	records, err := s.store.ListByStatus(ctx, StatusInstalled)
	if err != nil {
		return 0, fmt.Errorf("workspacedeps: list installed dependencies: %w", err)
	}
	groups, order, errs := w.groupRecords(ctx, records)
	checks := 0
	for _, key := range order {
		group := groups[key]
		// The workspace selected for this grouped check is a real script
		// execution site, so it must participate in the same lock as installs.
		source := group.members[0]
		sourceKey := InstallationKey{BotID: source.BotID, DependencyID: source.DependencyID}
		if !s.locks.tryLock(sourceKey) {
			continue
		}
		dep, _ := s.catalogFor(ctx).Get(key.depID)
		check, checkErr := s.checkUpdate(ctx, group.client, group.dataRoot, group.platform, dep, key.version)
		checks++
		for _, rec := range group.members {
			recKey := InstallationKey{BotID: rec.BotID, DependencyID: rec.DependencyID}
			if recKey != sourceKey && !s.locks.tryLock(recKey) {
				continue
			}
			// An operation that finished since grouping changed the record;
			// this check no longer speaks for it.
			current, getErr := s.store.Get(ctx, recKey)
			if getErr == nil && current.Status == StatusInstalled && current.InstalledVersion == rec.InstalledVersion {
				if err := s.recordCheck(ctx, recKey, key.version, check, checkErr); err != nil {
					errs = append(errs, err)
				}
			} else if getErr != nil && !errors.Is(getErr, ErrInstallationNotFound) {
				errs = append(errs, getErr)
			}
			if recKey != sourceKey {
				s.locks.unlock(recKey)
			}
		}
		s.locks.unlock(sourceKey)
	}
	return checks, errors.Join(errs...)
}

// groupRecords selects the records a round must check and buckets them.
// Workspace state and platform are resolved once per bot.
func (w *UpdateWorker) groupRecords(ctx context.Context, records []Installation) (map[groupKey]*checkGroup, []groupKey, []error) {
	s := w.service
	type botTarget struct {
		client   *bridge.Client
		dataRoot string
		platform Platform
		observed map[string]Observed
		running  bool
	}
	targets := make(map[string]botTarget)
	groups := make(map[groupKey]*checkGroup)
	var order []groupKey
	var errs []error

	for _, rec := range records {
		dep, ok := s.catalogFor(ctx).Get(rec.DependencyID)
		if !ok || !upstreamCheckable(dep) {
			continue
		}
		target, seen := targets[rec.BotID]
		if !seen {
			resolved, err := w.resolveNative(ctx, rec.BotID)
			if err != nil {
				errs = append(errs, err)
				targets[rec.BotID] = botTarget{}
				continue
			}
			if resolved != nil {
				target = botTarget{client: resolved.client, dataRoot: resolved.dataRoot, platform: resolved.platform, observed: resolved.observed, running: true}
			}
			targets[rec.BotID] = target
		}
		if !target.running {
			continue
		}
		key := groupKey{version: versionInEffect(rec, target.observed[dep.ID]), depID: dep.ID, os: target.platform.OS, arch: target.platform.Arch, libc: target.platform.Libc}
		group, exists := groups[key]
		if !exists {
			group = &checkGroup{dep: key, client: target.client, dataRoot: target.dataRoot, platform: target.platform}
			groups[key] = group
			order = append(order, key)
		}
		group.members = append(group.members, rec)
	}
	return groups, order, errs
}

type resolvedNative struct {
	client   *bridge.Client
	dataRoot string
	platform Platform
	// observed is the bot's discovery, nil when it could not be taken.
	observed map[string]Observed
}

// resolveNative returns the bot's native workspace when it is running, nil
// when it is stopped or missing.
func (w *UpdateWorker) resolveNative(ctx context.Context, botID string) (*resolvedNative, error) {
	s := w.service
	state, err := s.workspace.State(ctx, botID)
	if err != nil {
		return nil, fmt.Errorf("workspacedeps: workspace state of bot %s: %w", botID, err)
	}
	if state != WorkspaceRunning {
		return nil, nil
	}
	client, dataRoot, err := s.target(ctx, botID)
	if err != nil {
		return nil, fmt.Errorf("workspacedeps: bot %s: %w", botID, err)
	}
	// Discovery names the version in effect, which List compares verdicts
	// against. Without it the records' versions are checked instead.
	if snap, err := s.snapshot(ctx, botID, false); err == nil {
		return &resolvedNative{client: client, dataRoot: dataRoot, platform: snap.Platform, observed: snap.Observed}, nil
	} else if ctx.Err() != nil {
		return nil, err
	}
	platform, err := s.platformFor(ctx, botID, client)
	if err != nil {
		return nil, fmt.Errorf("workspacedeps: probe platform of bot %s: %w", botID, err)
	}
	return &resolvedNative{client: client, dataRoot: dataRoot, platform: platform}, nil
}

// versionInEffect is the installed version buildEntry shows for rec: the
// copy in effect when discovery saw one, otherwise the record's. A verdict
// bound to any other version is never shown.
func versionInEffect(rec Installation, obs Observed) string {
	if obs.Present {
		if version := effectiveCandidate(obs).Version; version != "" {
			return version
		}
	}
	return rec.InstalledVersion
}
