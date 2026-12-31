package cliapp

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
)

type machineHomeCase struct {
	name        string
	uid, euid   int
	accountUID  string
	accountHome string
	accountErr  error
	hasHome     bool
	envHome     string
	setenvErr   error
	wantErr     bool
	wantSet     bool
	wantValue   string
}

func TestEnsureMachineHomeWith(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	accountHome := filepath.Join(base, "alice")
	otherHome := filepath.Join(base, "bob")
	plainFile := filepath.Join(base, "not-a-dir")
	aliasHome := filepath.Join(base, "alice-alias")
	for _, dir := range []string{accountHome, otherHome} {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			t.Fatal(mkErr)
		}
	}
	if writeErr := os.WriteFile(plainFile, []byte("file"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if runtime.GOOS != "windows" {
		if linkErr := os.Symlink(accountHome, aliasHome); linkErr != nil {
			t.Fatal(linkErr)
		}
	}
	sysRoot := filepath.VolumeName(accountHome) + string(filepath.Separator)
	uid := 501
	uidText := strconv.Itoa(uid)

	t.Run("non-darwin is a no-op", func(t *testing.T) {
		called := false
		gotErr := ensureMachineHomeWith(machineHomeEnv{
			goos: "linux",
			uid:  0,
			euid: 0,
			accountFn: func() (*user.User, error) {
				called = true
				return nil, errors.New("should not run")
			},
			lookupEnv: func(string) (string, bool) {
				called = true
				return "", false
			},
			setenv: func(string, string) error {
				called = true
				return nil
			},
		})
		if gotErr != nil || called {
			t.Fatalf("non-darwin unexpectedly failed or touched account state: err=%v called=%t", gotErr, called)
		}
	})

	cases := []machineHomeCase{
		{
			name:        "matching canonical HOME",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: accountHome,
			hasHome:     true,
			envHome:     accountHome,
		},
		{
			name:        "uncleaned spelling normalized",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: accountHome,
			hasHome:     true,
			envHome:     accountHome + string(os.PathSeparator) + ".",
			wantSet:     true,
			wantValue:   accountHome,
		},
		{
			name:        "unset HOME restored",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: accountHome,
			hasHome:     false,
			wantSet:     true,
			wantValue:   accountHome,
		},
		{
			name:        "empty HOME restored",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: accountHome,
			hasHome:     true,
			envHome:     "",
			wantSet:     true,
			wantValue:   accountHome,
		},
		{
			name:        "relative HOME rejected",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: accountHome,
			hasHome:     true,
			envHome:     "alice",
			wantErr:     true,
		},
		{
			name:        "system root HOME rejected",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: accountHome,
			hasHome:     true,
			envHome:     sysRoot,
			wantErr:     true,
		},
		{
			name:        "system root account home rejected",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: sysRoot,
			hasHome:     false,
			wantErr:     true,
		},
		{
			name:        "relative account home rejected",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: "alice",
			hasHome:     false,
			wantErr:     true,
		},
		{
			name:        "missing account home rejected",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: filepath.Join(base, "missing"),
			hasHome:     false,
			wantErr:     true,
		},
		{
			name:        "non-directory account home rejected",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: plainFile,
			hasHome:     false,
			wantErr:     true,
		},
		{
			name:        "non-directory HOME rejected",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: accountHome,
			hasHome:     true,
			envHome:     plainFile,
			wantErr:     true,
		},
		{
			name:        "wrong account UID rejected",
			uid:         uid,
			euid:        uid,
			accountUID:  "502",
			accountHome: accountHome,
			hasHome:     true,
			envHome:     accountHome,
			wantErr:     true,
		},
		{
			name:        "root UID rejected",
			uid:         0,
			euid:        0,
			accountUID:  "0",
			accountHome: accountHome,
			hasHome:     true,
			envHome:     accountHome,
			wantErr:     true,
		},
		{
			name:        "different euid rejected",
			uid:         uid,
			euid:        502,
			accountUID:  uidText,
			accountHome: accountHome,
			hasHome:     true,
			envHome:     accountHome,
			wantErr:     true,
		},
		{
			name:        "account lookup error rejected",
			uid:         uid,
			euid:        uid,
			accountErr:  errors.New("lookup failed"),
			accountHome: accountHome,
			hasHome:     true,
			envHome:     accountHome,
			wantErr:     true,
		},
		{
			name:        "different physical HOME rejected",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: accountHome,
			hasHome:     true,
			envHome:     otherHome,
			wantErr:     true,
		},
		{
			name:        "setenv error surfaced as config error",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: accountHome,
			hasHome:     false,
			setenvErr:   errors.New("boom"),
			wantErr:     true,
			wantSet:     true,
			wantValue:   accountHome,
		},
	}
	if runtime.GOOS != "windows" {
		cases = append(cases, machineHomeCase{
			name:        "symlink alias normalized to canonical HOME",
			uid:         uid,
			euid:        uid,
			accountUID:  uidText,
			accountHome: accountHome,
			hasHome:     true,
			envHome:     aliasHome,
			wantSet:     true,
			wantValue:   accountHome,
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var setCalled bool
			var setKey, setVal string
			gotErr := ensureMachineHomeWith(machineHomeEnv{
				goos: "darwin",
				uid:  tc.uid,
				euid: tc.euid,
				accountFn: func() (*user.User, error) {
					if tc.accountErr != nil {
						return nil, tc.accountErr
					}
					return &user.User{Uid: tc.accountUID, HomeDir: tc.accountHome}, nil
				},
				lookupEnv: func(key string) (string, bool) {
					if key != "HOME" {
						return "", false
					}
					return tc.envHome, tc.hasHome
				},
				setenv: func(key, value string) error {
					setCalled = true
					setKey = key
					setVal = value
					return tc.setenvErr
				},
			})
			if tc.wantErr {
				if clikit.ExitCode(gotErr) != clikit.ExitConfig {
					t.Fatalf("got err=%v, want ConfigError", gotErr)
				}
			} else if gotErr != nil {
				t.Fatalf("unexpected error: %v", gotErr)
			}
			if setCalled != tc.wantSet {
				t.Fatalf("setenv called=%t, want %t (key=%q val=%q)", setCalled, tc.wantSet, setKey, setVal)
			}
			if tc.wantSet && (setKey != "HOME" || setVal != tc.wantValue) {
				t.Fatalf("setenv(%q, %q), want (HOME, %q)", setKey, setVal, tc.wantValue)
			}
		})
	}
}
