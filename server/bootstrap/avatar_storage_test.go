package bootstrap_test

import (
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

type spyClosableStore struct {
	storage.Store
	closeFn func() error
	closed  atomic.Int32
}

func (s *spyClosableStore) Close() error {
	s.closed.Add(1)
	if s.closeFn != nil {
		return s.closeFn()
	}
	return nil
}

func TestIAMAvatarStorageConfigAndFeatureCapability(t *testing.T) {
	t.Parallel()

	// 1. Omitting iam.avatar_storage keeps iam.avatar_upload disabled and IAMAvatarBaseURL empty.
	noAvatarCfg := bootstrap.DefaultAPIConfig()
	var seenNoAvatarRT bootstrap.CoreRuntime
	noAvatarAsm, err := bootstrap.AssembleWithExtension(noAvatarCfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(rt bootstrap.CoreRuntime) bootstrap.Overlay {
			seenNoAvatarRT = rt
			return bootstrap.Overlay{}
		},
	})
	if err != nil {
		t.Fatalf("Assemble(omitted avatar_storage): %v", err)
	}
	t.Cleanup(func() { _ = noAvatarAsm.Close() })
	if slices.Contains(noAvatarAsm.IAM.SiteFeatures(), "iam.avatar_upload") {
		t.Fatalf("omitted iam.avatar_storage must NOT enable iam.avatar_upload, got features=%v", noAvatarAsm.IAM.SiteFeatures())
	}
	if seenNoAvatarRT.IAMAvatarBaseURL != "" {
		t.Fatalf("expected empty CoreRuntime.IAMAvatarBaseURL when disabled, got %q", seenNoAvatarRT.IAMAvatarBaseURL)
	}

	// 2. Partial iam.avatar_storage fails fast during Assemble via storage.NewOptionalStore.
	partialCfg := bootstrap.DefaultAPIConfig()
	partialCfg.IAM.AvatarStorage = storage.StoreConfig{
		S3: storage.S3StoreConfig{Bucket: "memoh-avatars"},
	}
	if _, partialErr := bootstrap.Assemble(partialCfg, bootstrap.InfraDeps{}); partialErr == nil || !strings.Contains(partialErr.Error(), "avatar storage") {
		t.Fatalf("expected partial iam.avatar_storage to fail fast, got %v", partialErr)
	}

	// 3. Local driver opens LocalStore, advertises iam.avatar_upload, registers proxy route (Mode B),
	//    populates CoreRuntime.IAMAvatarBaseURL, and closes owned LocalStore cleanly on Assembly.Close().
	localCfg := bootstrap.DefaultAPIConfig()
	localCfg.IAM.PublicBaseURL = "https://api.memoh.example/"
	localCfg.IAM.AvatarStorage = storage.StoreConfig{
		Driver: storage.DriverLocal,
		Local:  storage.LocalConfig{Dir: t.TempDir()},
	}
	var seenLocalRT bootstrap.CoreRuntime
	localAsm, err := bootstrap.AssembleWithExtension(localCfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(rt bootstrap.CoreRuntime) bootstrap.Overlay {
			seenLocalRT = rt
			return bootstrap.Overlay{}
		},
	})
	if err != nil {
		t.Fatalf("Assemble(local iam.avatar_storage): %v", err)
	}
	if !slices.Contains(localAsm.IAM.SiteFeatures(), "iam.avatar_upload") {
		t.Fatalf("expected iam.avatar_upload in SiteFeatures for local driver, got %v", localAsm.IAM.SiteFeatures())
	}
	wantProxyBase := "https://api.memoh.example" + iampub.AvatarRoutePrefix
	if seenLocalRT.IAMAvatarBaseURL != wantProxyBase {
		t.Fatalf("local CoreRuntime.IAMAvatarBaseURL = %q, want %q", seenLocalRT.IAMAvatarBaseURL, wantProxyBase)
	}
	if !hasRoutePrefix(localAsm.PublicRouter, iampub.AvatarRoutePrefix) {
		t.Fatal("expected Mode B local driver without public_base_url to register /auth/v1/avatars/* route")
	}
	if closeErr := localAsm.Close(); closeErr != nil {
		t.Fatalf("localAsm.Close(): %v", closeErr)
	}

	// 3b. Blank iam.public_base_url falls back to iam.DefaultConfig().PublicBaseURL
	//     so CoreRuntime.IAMAvatarBaseURL matches OSS IAM's withFederationDefaults().
	blankBaseCfg := bootstrap.DefaultAPIConfig()
	blankBaseCfg.IAM.PublicBaseURL = "   "
	blankBaseCfg.IAM.AvatarStorage = storage.StoreConfig{
		Driver: storage.DriverLocal,
		Local:  storage.LocalConfig{Dir: t.TempDir()},
	}
	var seenBlankBaseRT bootstrap.CoreRuntime
	blankBaseAsm, err := bootstrap.AssembleWithExtension(blankBaseCfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(rt bootstrap.CoreRuntime) bootstrap.Overlay {
			seenBlankBaseRT = rt
			return bootstrap.Overlay{}
		},
	})
	if err != nil {
		t.Fatalf("Assemble(blank iam.public_base_url): %v", err)
	}
	t.Cleanup(func() { _ = blankBaseAsm.Close() })
	wantDefaultProxyBase := iam.DefaultConfig().PublicBaseURL + iampub.AvatarRoutePrefix
	if seenBlankBaseRT.IAMAvatarBaseURL != wantDefaultProxyBase {
		t.Fatalf("blank PublicBaseURL CoreRuntime.IAMAvatarBaseURL = %q, want %q", seenBlankBaseRT.IAMAvatarBaseURL, wantDefaultProxyBase)
	}

	// 4. S3 driver with external CDN public_base_url (Mode A) sets IAMAvatarBaseURL to CDN base
	//    and skips registering the origin /auth/v1/avatars/* proxy route.
	cdnCfg := bootstrap.DefaultAPIConfig()
	cdnCfg.IAM.PublicBaseURL = "https://api.memoh.example"
	cdnCfg.IAM.AvatarStorage = storage.StoreConfig{
		Driver:        storage.DriverS3,
		PublicBaseURL: "https://avatars.memoh.example/",
		S3: storage.S3StoreConfig{
			Endpoint:        "http://127.0.0.1:19000",
			Bucket:          "memoh-avatars",
			Region:          "us-east-1",
			AccessKeyID:     "dev-access",
			SecretAccessKey: config.NewSecret("dev-secret-key"),
		},
	}
	var seenCDNRT bootstrap.CoreRuntime
	cdnAsm, err := bootstrap.AssembleWithExtension(cdnCfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(rt bootstrap.CoreRuntime) bootstrap.Overlay {
			seenCDNRT = rt
			return bootstrap.Overlay{}
		},
	})
	if err != nil {
		t.Fatalf("Assemble(cdn iam.avatar_storage): %v", err)
	}
	t.Cleanup(func() { _ = cdnAsm.Close() })
	if !slices.Contains(cdnAsm.IAM.SiteFeatures(), "iam.avatar_upload") {
		t.Fatalf("expected iam.avatar_upload in SiteFeatures for S3+CDN, got %v", cdnAsm.IAM.SiteFeatures())
	}
	if seenCDNRT.IAMAvatarBaseURL != "https://avatars.memoh.example" {
		t.Fatalf("CDN CoreRuntime.IAMAvatarBaseURL = %q, want https://avatars.memoh.example", seenCDNRT.IAMAvatarBaseURL)
	}
	if hasRoutePrefix(cdnAsm.PublicRouter, iampub.AvatarRoutePrefix) {
		t.Fatal("expected Mode A (public_base_url set) to disable /auth/v1/avatars/* origin proxy route")
	}

	// 5. Explicit InfraDeps.IAMAvatarStorage injection enables iam.avatar_upload without YAML config
	//    and is NOT closed by Assembly.Close() because the caller retains ownership.
	rawLocal, closeLocal, err := storage.NewStore(storage.StoreConfig{
		Driver: storage.DriverLocal,
		Local:  storage.LocalConfig{Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("storage.NewStore: %v", err)
	}
	injected := &spyClosableStore{Store: rawLocal, closeFn: closeLocal}
	t.Cleanup(func() { _ = injected.Close() })

	injectedAsm, err := bootstrap.Assemble(bootstrap.DefaultAPIConfig(), bootstrap.InfraDeps{
		IAMAvatarStorage: injected,
	})
	if err != nil {
		t.Fatalf("Assemble(injected IAMAvatarStorage): %v", err)
	}
	if !slices.Contains(injectedAsm.IAM.SiteFeatures(), "iam.avatar_upload") {
		t.Fatalf("expected iam.avatar_upload when InfraDeps.IAMAvatarStorage is injected, got %v", injectedAsm.IAM.SiteFeatures())
	}
	if err := injectedAsm.Close(); err != nil {
		t.Fatalf("injectedAsm.Close(): %v", err)
	}
	if got := injected.closed.Load(); got != 0 {
		t.Fatalf("caller-injected IAMAvatarStorage was closed %d times by Assembly.Close(), want 0", got)
	}
	// Caller-owned store remains usable after Assembly.Close().
	if _, headErr := injected.HeadObject(t.Context(), "users/u1/missing.png"); headErr == nil {
		t.Fatal("expected missing object error from still-open caller-owned store")
	}
}

func hasRoutePrefix(rt *httpkit.Router, prefix string) bool {
	if rt == nil {
		return false
	}
	for _, meta := range rt.Routes() {
		if strings.HasPrefix(meta.Path, prefix) {
			return true
		}
	}
	return false
}
