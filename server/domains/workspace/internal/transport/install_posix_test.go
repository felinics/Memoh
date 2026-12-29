//go:build linux || darwin

package transport

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/pairing"
)

// Exercise the generated shell command against a loopback asset server. The
// fixture replaces only the launcher, so it cannot install a real service.
func TestProjectInstallerPreservesDirectoryAndPipesToken(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	archive := testInstallerArchive(t)
	filename := "memoh-42-" + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz"
	var downloads atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/connect.sh", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, renderUnixConnectScript("http://"+r.Host))
	})
	mux.HandleFunc("/downloads/SHA256SUMS.txt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(archive), filename)
	})
	mux.HandleFunc("/downloads/"+filename, func(w http.ResponseWriter, _ *http.Request) { downloads.Add(1); _, _ = w.Write(archive) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	const token = "mc_enr_test_fixture"
	input := pairing.FormatOneLineConnectCommand(srv.URL, token, "Mac's $(false)", "", domain.OwnerScopeTenant)
	for range 2 {
		cmd := exec.CommandContext(t.Context(), "/bin/sh")
		cmd.Dir = project
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
		cmd.Stdin = strings.NewReader(input + "\n")
		output, err := cmd.CombinedOutput()
		if bytes.Contains(output, []byte(token)) {
			t.Fatal("token in installer output")
		}
		if os.Geteuid() == 0 {
			if err == nil || downloads.Load() != 0 {
				t.Fatal("root installation was not blocked")
			}
			return
		}
		if err != nil || !bytes.Contains(output, []byte("setup-received")) {
			t.Fatalf("installation: %v: %s", err, output)
		}
	}
	if downloads.Load() != 1 {
		t.Fatal("reinstallation replaced the client")
	}
}

func testInstallerArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	const probe = `#!/bin/sh
set -eu
[ "$#" -eq 9 ] && [ "$1" = setup ] && [ "$2" = --server ] && [ "$4" = --workdir ] && [ "$5" = "$(pwd -P)" ] && [ "$6" = --scope ] && [ "$7" = tenant ] && [ "$8" = --name ] && [ "$9" = "Mac's \$(false)" ] || exit 3
[ -p /dev/stdin ] || exit 4
IFS= read -r code
[ "$code" = mc_enr_test_fixture ] && [ -z "${MEMOH_INSTALL_CODE+x}" ] || exit 5
echo setup-received
`
	for name, body := range map[string]string{"bin/memoh": probe, "versions/42/manifest.json": "{}"} {
		if err := tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(name), Mode: 0o700, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
