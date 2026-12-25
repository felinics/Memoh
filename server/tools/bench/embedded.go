package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/tools/bench/benchlib"
)

const (
	ossAppPoolMaxConns    = int32(48)
	ossWorkerPoolMaxConns = int32(16)
	ossServerStopTimeout  = 10 * time.Second
	ossBenchEventSinkName = "bench.oss_domain_event_sink"
)

type embeddedOSSStack struct {
	infra       *benchlib.DurableInfra
	appPool     *db.Pool
	workPool    *db.Pool
	redisCli    *redis.Client
	asm         *bootstrap.Assembly
	workerAsm   *bootstrap.WorkerAssembly
	workerDrain *jobs.DrainStop
	pubSrv      *http.Server
	baseURL     string
}

type benchEventSubscriberModule struct{}

func startEmbeddedOSSStack(ctx context.Context) (*embeddedOSSStack, error) {
	infra, err := benchlib.StartDurableInfra(ctx, bootstrap.RunMigrations)
	if err != nil {
		return nil, err
	}
	st := &embeddedOSSStack{infra: infra}
	if err := st.openPoolsAndRedis(ctx); err != nil {
		_ = st.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	if err := st.assembleAndServe(ctx); err != nil {
		_ = st.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	return st, nil
}

func (s *embeddedOSSStack) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ossServerStopTimeout)
	defer cancel()

	var errs []error
	if s.pubSrv != nil {
		errs = append(errs, s.pubSrv.Shutdown(stopCtx))
	}
	errs = append(errs, s.workerDrain.Wait(stopCtx))
	if s.workerAsm != nil {
		errs = append(errs, s.workerAsm.Close())
	}
	if s.asm != nil {
		errs = append(errs, s.asm.Close())
	}
	if s.redisCli != nil {
		errs = append(errs, s.redisCli.Close())
	}
	for _, p := range []*db.Pool{s.workPool, s.appPool} {
		if p != nil {
			p.Close()
		}
	}
	if s.infra != nil {
		errs = append(errs, s.infra.Close(stopCtx))
	}
	return errors.Join(errs...)
}

func (s *embeddedOSSStack) Pools() []*db.Pool {
	return []*db.Pool{s.appPool, s.workPool}
}

func (s *embeddedOSSStack) TriggerPeriodicMaintenance(ctx context.Context) (int, error) {
	if s == nil || s.workerAsm == nil || s.workerAsm.Registry == nil {
		return 0, nil
	}
	ids := s.workerAsm.Registry.PeriodicIDs()
	for _, id := range ids {
		if err := s.workerAsm.Registry.RunPeriodic(ctx, id); err != nil {
			return 0, fmt.Errorf("run OSS periodic %s: %w", id, err)
		}
	}
	return len(ids), nil
}

func (s *embeddedOSSStack) openPoolsAndRedis(ctx context.Context) error {
	var err error
	if s.appPool, err = db.Open(ctx, s.infra.PoolConfig("bench_app", s.infra.AppDSN, ossAppPoolMaxConns)); err != nil {
		return fmt.Errorf("open app pool: %w", err)
	}
	if s.workPool, err = db.Open(ctx, s.infra.PoolConfig("bench_worker", s.infra.WorkerDSN, ossWorkerPoolMaxConns)); err != nil {
		return fmt.Errorf("open worker pool: %w", err)
	}
	if s.redisCli, err = redis.Open(s.infra.RedisConfig); err != nil {
		return fmt.Errorf("open redis: %w", err)
	}
	return s.redisCli.Ping(ctx)
}

func (s *embeddedOSSStack) assembleAndServe(ctx context.Context) error {
	cfg := buildEmbeddedOSSAPIConfig(s.infra)
	logger := slog.New(slog.DiscardHandler)
	ext := ossBenchEventExtension()

	if err := s.assembleAPI(cfg, logger, ext); err != nil {
		return err
	}
	if err := s.startWorker(ctx, cfg, logger, ext); err != nil {
		return err
	}
	return s.startHTTPListeners(ctx, cfg, logger)
}

func (s *embeddedOSSStack) assembleAPI(cfg bootstrap.APIConfig, logger *slog.Logger, ext bootstrap.Extension) error {
	enq, err := jobs.NewEnqueuer(s.appPool)
	if err != nil {
		return fmt.Errorf("new api enqueuer: %w", err)
	}
	s.asm, err = bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{
		Pool:          s.appPool,
		WorkerPool:    s.workPool,
		SystemReader:  s.workPool,
		Redis:         s.redisCli,
		Enqueuer:      enq,
		FlagStore:     flags.NewStore(nil, nil),
		Logger:        logger,
		Env:           cfg.Env,
		I18N:          &cfg.I18N,
		IAM:           &cfg.IAM,
		Notifications: &cfg.Notifications,
	}, ext)
	if err != nil {
		return fmt.Errorf("assemble OSS API: %w", err)
	}
	return nil
}

func (s *embeddedOSSStack) startWorker(
	ctx context.Context,
	cfg bootstrap.APIConfig,
	logger *slog.Logger,
	ext bootstrap.Extension,
) error {
	workerEnq, err := jobs.NewEnqueuer(s.workPool)
	if err != nil {
		return fmt.Errorf("new worker enqueuer: %w", err)
	}
	workerCfg := jobs.DefaultWorkerConfig()
	workerCfg.Logger = logger
	s.workerAsm, err = bootstrap.AssembleWorkersWithExtension(bootstrap.InfraDeps{
		Pool:          s.workPool,
		WorkerPool:    s.workPool,
		SystemReader:  s.workPool,
		Enqueuer:      workerEnq,
		Redis:         s.redisCli,
		Logger:        logger,
		Env:           cfg.Env,
		Security:      &cfg.Security,
		Worker:        &workerCfg,
		I18N:          &cfg.I18N,
		IAM:           &cfg.IAM,
		Notifications: &cfg.Notifications,
	}, ext)
	if err != nil {
		return fmt.Errorf("assemble OSS workers: %w", err)
	}
	workerClient, err := jobs.NewWorkerClient(s.workPool, s.workerAsm.Registry, workerCfg)
	if err != nil {
		return fmt.Errorf("create OSS worker client: %w", err)
	}
	if err := workerClient.Start(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("start OSS workers: %w", err)
	}
	s.workerDrain = jobs.NewDrainStop(workerClient, logger)
	return nil
}

func (s *embeddedOSSStack) startHTTPListeners(ctx context.Context, cfg bootstrap.APIConfig, logger *slog.Logger) error {
	servers := bootstrap.NewHTTPServers(cfg, s.asm, logger)
	pubURL, pubSrv, err := serveLoopbackHTTP(ctx, servers.Public)
	if err != nil {
		return fmt.Errorf("start public HTTP server: %w", err)
	}
	s.pubSrv = pubSrv
	s.baseURL = pubURL
	return nil
}

func buildEmbeddedOSSAPIConfig(infra *benchlib.DurableInfra) bootstrap.APIConfig {
	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "test"
	cfg.Edge.AllowLocalPlainHTTP = true
	cfg.Edge.TrustedOrigins = []string{benchlib.BenchOriginHeader}
	cfg.InternalRPC.SharedSecret = config.NewSecret(uuid.NewV4().String())

	cfg.IAM.PublicBaseURL = "http://127.0.0.1:18080"
	cfg.IAM.FrontendBaseURL = benchlib.BenchOriginHeader
	cfg.IAM.SessionCookieName = "__Host-memoh_sid"
	cfg.IAM.CredentialEnvironment = iampub.EnvLive
	cfg.IAM.OTPPepper = config.NewSecret("bench-otp-pepper-" + uuid.NewV4().String())
	cfg.IAM.TOTPEncryptionKey = config.NewSecret("bench-totp-key-32-bytes-01234567")
	cfg.Security.PaginationCursor.EncryptionKey = config.NewSecret("bench-pagination-cursor-key-32b!")

	cfg.Redis = infra.RedisConfig
	return cfg
}

func (benchEventSubscriberModule) RegisterEventSubscribers(reg *events.SubscriberRegistry) {
	if reg == nil {
		return
	}
	reg.Register(events.Subscriber{
		Name:       ossBenchEventSinkName,
		EventTypes: []string{iampub.EventTenantAuditRecordedV1},
		Handler: events.EffectHandler(func(context.Context, events.StoredEvent) error {
			return nil
		}),
	})
}

func ossBenchEventExtension() bootstrap.Extension {
	return bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			return bootstrap.Overlay{
				Modules: []any{benchEventSubscriberModule{}},
			}
		},
	}
}

func serveLoopbackHTTP(ctx context.Context, srv *http.Server) (string, *http.Server, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	return "http://" + ln.Addr().String(), srv, nil
}
