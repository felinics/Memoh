package benchlib

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	defaultBenchPGImage      = "postgres:18-alpine"
	defaultBenchRedisImage   = "redis:8-alpine"
	defaultBenchDBName       = "memoh_bench"
	benchPGMaxConnections    = "300"
	benchPGSharedBuffers     = "256MB"
	benchPasswordBytes       = 16
	benchRedisPrefixBytes    = 8
	benchPGReadyTimeout      = 45 * time.Second
	benchPGPingTimeout       = 2 * time.Second
	benchPGPollInterval      = 200 * time.Millisecond
	benchRedisReadyTimeout   = 20 * time.Second
	benchRedisPingTimeout    = 1500 * time.Millisecond
	benchRedisPollInterval   = 100 * time.Millisecond
	benchDockerCloseTimeout  = 15 * time.Second
	benchHTTPRequestTimeout  = 15 * time.Second
	benchHTTPIdleConnTimeout = 90 * time.Second
	minHTTPConnPool          = 128
)

// DurableInfra owns a real durable PostgreSQL 18 container (fsync=on, synchronous_commit=on,
// pg_stat_statements enabled, canonical 6-role least-privilege topology), a Redis 8 container,
// and an in-process loopback discard SMTP server for self-contained embedded benchmarks.
type DurableInfra struct {
	// PGContainerID is the Docker container ID of the durable PG18 instance.
	PGContainerID string
	// PGHostPort is the loopback host:port of the PG18 instance.
	PGHostPort string
	// DBName is the migrated benchmark database name.
	DBName string
	// SuperuserDSN connects as postgres superuser for seeding and telemetry queries.
	SuperuserDSN string
	// MigratorDSN connects as role_migrator (NOSUPERUSER NOBYPASSRLS).
	MigratorDSN string
	// AppDSN connects as role_app_tenant (NOSUPERUSER NOBYPASSRLS).
	AppDSN string
	// AdminRODSN connects as role_admin_ro (NOSUPERUSER NOBYPASSRLS).
	AdminRODSN string
	// AdminRWDSN connects as role_admin_rw (NOSUPERUSER NOBYPASSRLS).
	AdminRWDSN string
	// WorkerDSN connects as role_worker (NOSUPERUSER NOBYPASSRLS).
	WorkerDSN string
	// RedisContainerID is the Docker container ID of the benchmark Redis 8 instance.
	RedisContainerID string
	// RedisAddr is the loopback host:port of the benchmark Redis 8 instance.
	RedisAddr string
	// RedisConfig is the isolated Redis client configuration targeting RedisAddr.
	RedisConfig redis.Config
	// SMTPHost is the loopback discard SMTP host.
	SMTPHost string
	// SMTPPort is the loopback discard SMTP port.
	SMTPPort int

	smtpListener net.Listener
	smtpCount    atomic.Int64
	closeOnce    sync.Once
	closeErr     error
}

// StartDurableInfra starts a real Docker PostgreSQL 18 container with fsync=on and synchronous_commit=on,
// provisions the canonical 6-role topology, enables pg_stat_statements, runs migrateFn, starts Redis 8,
// and binds a loopback discard SMTP server.
func StartDurableInfra(ctx context.Context, migrateFn func(context.Context, db.MigrateConfig) error) (*DurableInfra, error) {
	if !dockerAvailable(ctx) {
		return nil, errors.New("benchlib: docker daemon is not reachable for -embedded=true")
	}

	superPW, rolePWs, err := generateDurablePasswords()
	if err != nil {
		return nil, err
	}

	var (
		pgCID    string
		redisCID string
		pgErr    error
		rdErr    error
		wg       sync.WaitGroup
	)
	wg.Go(func() {
		pgCID, pgErr = runDurablePGContainer(ctx, superPW)
	})
	wg.Go(func() {
		redisCID, rdErr = runBenchRedisContainer(ctx)
	})
	wg.Wait()

	if pgErr != nil || rdErr != nil {
		cleanupContainer(ctx, pgCID)
		cleanupContainer(ctx, redisCID)
		if pgErr != nil {
			return nil, pgErr
		}
		return nil, fmt.Errorf("benchlib: start redis: %w", rdErr)
	}

	infra := &DurableInfra{
		PGContainerID:    pgCID,
		DBName:           defaultBenchDBName,
		RedisContainerID: redisCID,
	}
	if err := infra.bootstrap(ctx, superPW, rolePWs, migrateFn); err != nil {
		_ = infra.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	return infra, nil
}

// Close tears down the loopback SMTP listener, Redis 8 container, and PostgreSQL 18 container.
func (d *DurableInfra) Close(ctx context.Context) error {
	if d == nil {
		return nil
	}
	d.closeOnce.Do(func() {
		if d.smtpListener != nil {
			_ = d.smtpListener.Close()
		}
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), benchDockerCloseTimeout)
		defer cancel()

		var (
			pgErr error
			rdErr error
			wg    sync.WaitGroup
		)
		if d.PGContainerID != "" {
			wg.Go(func() {
				pgErr = removeDockerContainer(closeCtx, d.PGContainerID)
			})
		}
		if d.RedisContainerID != "" {
			wg.Go(func() {
				rdErr = removeDockerContainer(closeCtx, d.RedisContainerID)
			})
		}
		wg.Wait()
		d.closeErr = errors.Join(pgErr, rdErr)
	})
	return d.closeErr
}

// SMTPMessagesAccepted returns the total count of email messages accepted by the loopback discard SMTP server.
func (d *DurableInfra) SMTPMessagesAccepted() int64 {
	if d == nil {
		return 0
	}
	return d.smtpCount.Load()
}

// PoolConfig builds a benchmark-tuned db.PoolConfig targeting roleDSN with maxConns.
func (d *DurableInfra) PoolConfig(poolName, roleDSN string, maxConns int32) db.PoolConfig {
	cfg := db.DefaultPoolConfig()
	cfg.PoolName = poolName
	cfg.DSN = config.NewSecret(roleDSN)
	cfg.MaxConns = maxConns
	cfg.MinConns = min(maxConns, 2)
	cfg.DisablePoolStats = true
	return cfg
}

func (d *DurableInfra) bootstrap(
	ctx context.Context,
	superPW string,
	rolePWs map[string]string,
	migrateFn func(context.Context, db.MigrateConfig) error,
) error {
	hostPort, err := discoverPublishedPort(ctx, d.PGContainerID, "5432/tcp")
	if err != nil {
		return err
	}
	d.PGHostPort = hostPort
	if err := d.initRedisEndpoint(ctx); err != nil {
		return err
	}
	postgresAdminDSN := formatPGDSN("postgres", superPW, hostPort, "postgres")
	if err := waitPGReady(ctx, postgresAdminDSN); err != nil {
		return err
	}
	if err := provisionRolesAndDB(ctx, postgresAdminDSN, d.DBName, rolePWs); err != nil {
		return err
	}

	d.assignRoleDSNs(superPW, rolePWs, hostPort)

	if err := setupBenchDBExtensionsAndGrants(ctx, d.SuperuserDSN); err != nil {
		return err
	}
	if migrateFn != nil {
		mCfg := db.DefaultMigrateConfig()
		mCfg.DSN = config.NewSecret(d.MigratorDSN)
		if err := migrateFn(ctx, mCfg); err != nil {
			return fmt.Errorf("benchlib: run migrations: %w", err)
		}
	}
	return d.startDiscardSMTP(ctx)
}

func (d *DurableInfra) initRedisEndpoint(ctx context.Context) error {
	redisAddr, err := discoverPublishedPort(ctx, d.RedisContainerID, "6379/tcp")
	if err != nil {
		return err
	}
	d.RedisAddr = redisAddr
	redisPrefix, err := randomBenchHex(benchRedisPrefixBytes)
	if err != nil {
		return fmt.Errorf("benchlib: generate redis key prefix: %w", err)
	}
	redisCfg := redis.DefaultConfig()
	redisCfg.Addrs = []string{redisAddr}
	redisCfg.KeyPrefix = "bench:" + redisPrefix + ":"
	d.RedisConfig = redisCfg
	return waitBenchRedisReady(ctx, redisAddr)
}

func (d *DurableInfra) assignRoleDSNs(superPW string, rolePWs map[string]string, hostPort string) {
	d.SuperuserDSN = formatPGDSN("postgres", superPW, hostPort, d.DBName)
	d.MigratorDSN = formatPGDSN(dbtest.RoleMigrator, rolePWs[dbtest.RoleMigrator], hostPort, d.DBName)
	d.AppDSN = formatPGDSN(dbtest.RoleAppTenant, rolePWs[dbtest.RoleAppTenant], hostPort, d.DBName)
	d.AdminRODSN = formatPGDSN(dbtest.RoleAdminRO, rolePWs[dbtest.RoleAdminRO], hostPort, d.DBName)
	d.AdminRWDSN = formatPGDSN(dbtest.RoleAdminRW, rolePWs[dbtest.RoleAdminRW], hostPort, d.DBName)
	d.WorkerDSN = formatPGDSN(dbtest.RoleWorker, rolePWs[dbtest.RoleWorker], hostPort, d.DBName)
}

func (d *DurableInfra) startDiscardSMTP(ctx context.Context) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("benchlib: listen discard SMTP: %w", err)
	}
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("benchlib: parse discard SMTP addr: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("benchlib: parse discard SMTP port: %w", err)
	}
	d.smtpListener = ln
	d.SMTPHost = host
	d.SMTPPort = port

	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go serveDiscardSMTPConn(conn, &d.smtpCount)
		}
	}()
	return nil
}

// NewBenchmarkHTTPClient constructs a pooled HTTP client sized for high-concurrency open-loop benchmarks.
func NewBenchmarkHTTPClient(workers int) *http.Client {
	poolSize := max(workers*4, minHTTPConnPool)
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        poolSize,
		MaxIdleConnsPerHost: poolSize,
		MaxConnsPerHost:     poolSize,
		IdleConnTimeout:     benchHTTPIdleConnTimeout,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   benchHTTPRequestTimeout,
	}
}

func dockerAvailable(ctx context.Context) bool {
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return exec.CommandContext(checkCtx, "docker", "info").Run() == nil
}

func runDurablePGContainer(ctx context.Context, superPW string) (string, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext( //nolint:gosec // G204: fixed docker command with validated durable PG18 flags.
		ctx,
		"docker", "run", "-d", "--rm",
		"-e", "POSTGRES_PASSWORD="+superPW,
		"-p", "127.0.0.1::5432",
		defaultBenchPGImage,
		"-c", "fsync=on",
		"-c", "synchronous_commit=on",
		"-c", "full_page_writes=on",
		"-c", "shared_preload_libraries=pg_stat_statements",
		"-c", "pg_stat_statements.track=all",
		"-c", "shared_buffers="+benchPGSharedBuffers,
		"-c", "max_connections="+benchPGMaxConnections,
	)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("benchlib: docker run %s failed: %w\n%s", defaultBenchPGImage, err, strings.TrimSpace(stderr.String()))
	}
	cid := strings.TrimSpace(string(out))
	if !isHexContainerID(cid) {
		return "", fmt.Errorf("benchlib: unexpected docker container ID %q", cid)
	}
	return cid, nil
}

func runBenchRedisContainer(ctx context.Context) (string, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(
		ctx,
		"docker", "run", "-d", "--rm",
		"-p", "127.0.0.1::6379",
		defaultBenchRedisImage,
		"--save", "",
		"--appendonly", "no",
	)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("benchlib: docker run %s failed: %w\n%s", defaultBenchRedisImage, err, strings.TrimSpace(stderr.String()))
	}
	cid := strings.TrimSpace(string(out))
	if !isHexContainerID(cid) {
		return "", fmt.Errorf("benchlib: unexpected docker container ID %q", cid)
	}
	return cid, nil
}

func waitBenchRedisReady(ctx context.Context, addr string) error {
	cfg := redis.DefaultConfig()
	cfg.Addrs = []string{addr}
	client, err := redis.Open(cfg)
	if err != nil {
		return fmt.Errorf("benchlib: open redis readiness client: %w", err)
	}
	defer func() { _ = client.Close() }()

	deadline := time.Now().Add(benchRedisReadyTimeout)
	for {
		pingCtx, cancel := context.WithTimeout(ctx, benchRedisPingTimeout)
		pingErr := client.Ping(pingCtx)
		cancel()
		if pingErr == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("benchlib: redis at %s did not become ready within %s: %w", addr, benchRedisReadyTimeout, pingErr)
		}
		if err := SleepContext(ctx, benchRedisPollInterval); err != nil {
			return err
		}
	}
}

func discoverPublishedPort(ctx context.Context, containerID, containerPort string) (string, error) {
	if !isHexContainerID(containerID) {
		return "", fmt.Errorf("benchlib: invalid container ID %q", containerID)
	}
	out, err := exec.CommandContext(ctx, "docker", "port", containerID, containerPort).CombinedOutput() //nolint:gosec // G204: containerID validated by isHexContainerID.
	if err != nil {
		return "", fmt.Errorf("benchlib: docker port %s %s failed: %w (%s)", containerID, containerPort, err, strings.TrimSpace(string(out)))
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "127.0.0.1:") {
			return trimmed, nil
		}
	}
	return "", fmt.Errorf("benchlib: could not parse loopback host:port from %q", string(out))
}

func waitPGReady(ctx context.Context, superDSN string) error {
	deadline := time.Now().Add(benchPGReadyTimeout)
	for {
		pingCtx, cancel := context.WithTimeout(ctx, benchPGPingTimeout)
		conn, err := pgx.Connect(pingCtx, superDSN)
		if err == nil {
			_ = conn.Close(pingCtx)
			cancel()
			return nil
		}
		cancel()
		if time.Now().After(deadline) {
			return fmt.Errorf("benchlib: postgres did not become ready within %s: %w", benchPGReadyTimeout, err)
		}
		if err := SleepContext(ctx, benchPGPollInterval); err != nil {
			return err
		}
	}
}

func provisionRolesAndDB(ctx context.Context, adminDSN, dbName string, rolePWs map[string]string) error {
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return fmt.Errorf("benchlib: connect postgres admin: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	specs := dbtest.DefaultRoleSpecs()
	for _, spec := range specs {
		sql := buildRoleCreateSQL(spec, rolePWs[spec.Name])
		if _, err := conn.Exec(ctx, sql); err != nil {
			return fmt.Errorf("benchlib: create role %s: %w", spec.Name, err)
		}
	}
	for _, spec := range specs {
		for _, g := range spec.GrantMemberships {
			sql := fmt.Sprintf("GRANT %s TO %s", pgx.Identifier{g.Role}.Sanitize(), pgx.Identifier{spec.Name}.Sanitize())
			if g.InheritFalse {
				sql += " WITH INHERIT FALSE"
			}
			if _, err := conn.Exec(ctx, sql); err != nil {
				return fmt.Errorf("benchlib: grant %s to %s: %w", g.Role, spec.Name, err)
			}
		}
	}
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize()); err != nil {
		return fmt.Errorf("benchlib: create database %s: %w", dbName, err)
	}
	for _, spec := range specs {
		if !spec.DatabaseCreate {
			continue
		}
		sql := fmt.Sprintf("GRANT CREATE ON DATABASE %s TO %s", pgx.Identifier{dbName}.Sanitize(), pgx.Identifier{spec.Name}.Sanitize())
		if _, err := conn.Exec(ctx, sql); err != nil {
			return fmt.Errorf("benchlib: grant create on %s to %s: %w", dbName, spec.Name, err)
		}
	}
	return nil
}

func setupBenchDBExtensionsAndGrants(ctx context.Context, superDBDSN string) error {
	conn, err := pgx.Connect(ctx, superDBDSN)
	if err != nil {
		return fmt.Errorf("benchlib: connect superuser to benchmark db: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	if _, err := conn.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS pg_stat_statements"); err != nil {
		return fmt.Errorf("benchlib: enable pg_stat_statements: %w", err)
	}
	var usageRoles []string
	for _, role := range dbtest.DefaultRoleSpecs() {
		if role.SchemaPublicAll {
			sql := "GRANT ALL ON SCHEMA public TO " + pgx.Identifier{role.Name}.Sanitize()
			if _, err := conn.Exec(ctx, sql); err != nil {
				return fmt.Errorf("benchlib: grant schema public all to %s: %w", role.Name, err)
			}
		}
		if role.SchemaPublicUsage {
			usageRoles = append(usageRoles, pgx.Identifier{role.Name}.Sanitize())
		}
	}
	if len(usageRoles) > 0 {
		sql := "GRANT USAGE ON SCHEMA public TO " + strings.Join(usageRoles, ", ")
		if _, err := conn.Exec(ctx, sql); err != nil {
			return fmt.Errorf("benchlib: grant schema public usage: %w", err)
		}
	}
	return nil
}

func buildRoleCreateSQL(spec dbtest.RoleSpec, password string) string {
	parts := []string{"CREATE ROLE", pgx.Identifier{spec.Name}.Sanitize()}
	if spec.Login {
		parts = append(parts, "LOGIN", "PASSWORD", "'"+password+"'")
	} else {
		parts = append(parts, "NOLOGIN")
	}
	if spec.NoSuperuser {
		parts = append(parts, "NOSUPERUSER")
	}
	if spec.NoBypassRLS {
		parts = append(parts, "NOBYPASSRLS")
	}
	if spec.NoCreateDB {
		parts = append(parts, "NOCREATEDB")
	}
	if spec.NoCreateRole {
		parts = append(parts, "NOCREATEROLE")
	}
	return strings.Join(parts, " ")
}

func generateDurablePasswords() (string, map[string]string, error) {
	superPW, err := randomBenchHex(benchPasswordBytes)
	if err != nil {
		return "", nil, fmt.Errorf("benchlib: generate superuser password: %w", err)
	}
	specs := dbtest.DefaultRoleSpecs()
	pws := make(map[string]string, len(specs))
	for _, spec := range specs {
		if !spec.Login {
			continue
		}
		pw, err := randomBenchHex(benchPasswordBytes)
		if err != nil {
			return "", nil, fmt.Errorf("benchlib: generate password for %s: %w", spec.Name, err)
		}
		pws[spec.Name] = pw
	}
	return superPW, pws, nil
}

func randomBenchHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func formatPGDSN(user, password, hostPort, dbName string) string {
	return fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable", user, password, hostPort, dbName)
}

func isHexContainerID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func cleanupContainer(ctx context.Context, cid string) {
	if cid == "" {
		return
	}
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), benchDockerCloseTimeout)
	defer cancel()
	_ = removeDockerContainer(cleanCtx, cid)
}

func removeDockerContainer(ctx context.Context, cid string) error {
	if !isHexContainerID(cid) {
		return nil
	}
	out, err := exec.CommandContext(ctx, "docker", "rm", "-f", cid).CombinedOutput() //nolint:gosec // G204: validated hex container ID.
	if err != nil {
		return fmt.Errorf("benchlib: docker rm -f %s: %w (%s)", cid, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func serveDiscardSMTPConn(conn net.Conn, counter *atomic.Int64) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	_, _ = conn.Write([]byte("220 localhost ESMTP ready\r\n"))

	inData := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		if inData {
			if line == ".\r\n" || line == ".\n" {
				inData = false
				counter.Add(1)
				_, _ = conn.Write([]byte("250 2.0.0 queued\r\n"))
			}
			continue
		}
		upper := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			_, _ = conn.Write([]byte("250-localhost\r\n250 8BITMIME\r\n"))
		case strings.HasPrefix(upper, "MAIL FROM:"), strings.HasPrefix(upper, "RCPT TO:"), strings.HasPrefix(upper, "RSET"), strings.HasPrefix(upper, "NOOP"):
			_, _ = conn.Write([]byte("250 2.1.0 OK\r\n"))
		case upper == "DATA":
			_, _ = conn.Write([]byte("354 End data with <CR><LF>.<CR><LF>\r\n"))
			inData = true
		case strings.HasPrefix(upper, "QUIT"):
			_, _ = conn.Write([]byte("221 2.0.0 Bye\r\n"))
			return
		default:
			_, _ = conn.Write([]byte("250 OK\r\n"))
		}
	}
}
