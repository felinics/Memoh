//go:build darwin

package service

import (
	"context"
	"encoding/xml"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/felinics/memoh/v2/daemon/internal/npmupdate"
)

const updateAgentPrefix = "ai.memoh.client.update."

type darwinUpdateDriver struct {
	home      string
	domain    string
	launchctl string
	plist     string
}

// UpdateDriver returns the macOS one-shot LaunchAgent updater driver.
func UpdateDriver(_ string) npmupdate.HandoffDriver {
	account, err := user.Current()
	uid := strconv.Itoa(os.Getuid())
	if err != nil || account.Uid != uid || !filepath.IsAbs(account.HomeDir) || filepath.Clean(account.HomeDir) != account.HomeDir {
		return nil
	}
	return darwinUpdateDriver{
		home:      account.HomeDir,
		domain:    "gui/" + uid,
		launchctl: "/bin/launchctl",
		plist:     filepath.Join(account.HomeDir, "Library", "LaunchAgents", agentLabel+".plist"),
	}
}

// ServiceDefPath returns the current user's LaunchAgent plist path.
func ServiceDefPath() string {
	account, err := user.Current()
	uid := strconv.Itoa(os.Getuid())
	if err != nil || account.Uid != uid || !filepath.IsAbs(account.HomeDir) {
		return ""
	}
	return filepath.Join(account.HomeDir, "Library", "LaunchAgents", agentLabel+".plist")
}

func (d darwinUpdateDriver) StartUpdater(ctx context.Context, tx npmupdate.Transaction, updaterExe string) error {
	if !npmupdate.ValidTransactionID(tx.ID) || !validLauncher(updaterExe) {
		return errInvalid
	}
	label := updateAgentPrefix + tx.ID
	text, err := encodeOneShotPlist(label, []string{updaterExe, "__npm-update", "--transaction", tx.ID})
	if err != nil {
		return err
	}
	plistPath := d.updatePlistPath(tx.ID)
	dir := filepath.Dir(plistPath)
	if !trustedDir(dir) {
		return errAgent
	}
	f, err := os.CreateTemp(dir, ".memoh-upd-*")
	if err != nil {
		return errAgent
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, wErr := f.WriteString(text)
	if f.Close() != nil || wErr != nil || unix.RenameatxNp(unix.AT_FDCWD, f.Name(), unix.AT_FDCWD, plistPath, unix.RENAME_EXCL) != nil {
		return errAgent
	}
	cmd := exec.CommandContext(ctx, d.launchctl, "bootstrap", d.domain, plistPath) //nolint:gosec // G204: fixed /bin/launchctl path and private plist path.
	cmd.Env = []string{darwinPathEnv, darwinLocaleEnv}
	if err = cmd.Run(); err != nil {
		_ = unix.Unlink(plistPath)
		return errors.New(npmupdate.ErrCodeHandoffFailed)
	}
	return nil
}

func (d darwinUpdateDriver) WaitOldExit(ctx context.Context, oldPID int) error {
	return npmupdate.DefaultWaitOldExit(ctx, oldPID)
}

func (d darwinUpdateDriver) ActivateService(ctx context.Context, _ npmupdate.Installation, oldNative, newNative string) error {
	a := launchAgent{launcher: oldNative, plist: d.plist, domain: d.domain, launchctl: d.launchctl}
	p, err := a.read()
	if err != nil || p.info == nil {
		return errAgent
	}
	if newNative != oldNative {
		if err = d.replaceAgentBinary(ctx, a, p, newNative); err != nil {
			return err
		}
		a.launcher = newNative
		p, err = a.read()
		if err != nil || p.info == nil {
			return errAgent
		}
	}
	state, err := a.state(ctx, p)
	if err != nil {
		return err
	}
	return a.start(ctx, p, state, start, false)
}

func (d darwinUpdateDriver) CleanupUpdater(ctx context.Context, txID string) error {
	if !npmupdate.ValidTransactionID(txID) {
		return nil
	}
	label := updateAgentPrefix + txID
	bootout := exec.CommandContext(ctx, d.launchctl, "bootout", d.domain+"/"+label) //nolint:gosec // G204: fixed /bin/launchctl path and validated label.
	bootout.Env = []string{darwinPathEnv, darwinLocaleEnv}
	_ = bootout.Run()
	_ = unix.Unlink(d.updatePlistPath(txID))
	return nil
}

func (d darwinUpdateDriver) updatePlistPath(txID string) string {
	return filepath.Join(d.home, "Library", "LaunchAgents", updateAgentPrefix+txID+".plist")
}

func (d darwinUpdateDriver) replaceAgentBinary(ctx context.Context, a launchAgent, p agentPlist, newNative string) error {
	if !validLauncher(newNative) {
		return errAgent
	}
	r, ok := parseRegistration(p.argv[3:])
	if !ok {
		return errAgent
	}
	nextAgent := a
	nextAgent.launcher = newNative
	if !nextAgent.safePaths(r) {
		return errAgent
	}
	text, err := encodePlist(nextAgent.command(r))
	if err != nil {
		return err
	}
	if state, stErr := a.state(ctx, p); stErr == nil && state != "" {
		_, _ = a.control(ctx, "bootout", d.domain+"/"+agentLabel)
	}
	dir := filepath.Dir(d.plist)
	f, err := os.CreateTemp(dir, ".memoh-upd-*")
	if err != nil {
		return errAgent
	}
	tmpName := f.Name()
	_, wErr := f.WriteString(text)
	if f.Close() != nil || wErr != nil || os.Chmod(tmpName, 0o600) != nil || os.Rename(tmpName, d.plist) != nil {
		_ = os.Remove(tmpName)
		return errAgent
	}
	return nil
}

func encodeOneShotPlist(label string, argv []string) (string, error) {
	var b strings.Builder
	b.WriteString(xml.Header + `<plist version="1.0">
<dict>
  <key>Label</key><string>` + label + `</string>
  <key>RunAtLoad</key><true/>
  <key>Umask</key><integer>63</integer>
  <key>ProgramArguments</key>
  <array>
`)
	for _, arg := range argv {
		if strings.ContainsAny(arg, "\ufffe\uffff") {
			return "", errAgent
		}
		b.WriteString("    <string>")
		if err := xml.EscapeText(&b, []byte(arg)); err != nil {
			return "", errAgent
		}
		b.WriteString("</string>\n")
	}
	b.WriteString("  </array>\n</dict>\n</plist>\n")
	if b.Len() > maxPlistSize {
		return "", errAgent
	}
	return b.String(), nil
}
