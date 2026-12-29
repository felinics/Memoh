package proc

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

const (
	osWindows         = "windows"
	defaultPosixShell = "/bin/sh"
	interpPwsh        = "pwsh"
	interpPowerShell  = "powershell"
	interpCmd         = "cmd"
	interpCmdExe      = "cmd.exe"
	interpPython      = "python"
	interpPython3     = "python3"
	interpNode        = "node"
	interpNodeJS      = "nodejs"
	interpBash        = "bash"
	interpZsh         = "zsh"
	interpSh          = "sh"
	interpFish        = "fish"
	flagNoLogo        = "-NoLogo"
	flagNoProfile     = "-NoProfile"
	flagCommand       = "-Command"
)

var (
	detectedMu           sync.RWMutex
	detectedReady        bool
	detectedInterpreters []InterpreterSpec
)

// InterpreterSpec describes one resolved script interpreter on this host.
type InterpreterSpec struct {
	Name       string
	Executable string
	Args       []string
}

type interpreterCandidate struct {
	name    string
	aliases []string
	bins    []string
	args    []string
}

func interpreterCandidates(goos string) []interpreterCandidate {
	if goos == osWindows {
		return []interpreterCandidate{
			{name: interpPwsh, aliases: []string{interpPwsh, "powershell7"}, bins: []string{"pwsh.exe", interpPwsh}, args: []string{flagNoLogo, flagNoProfile, flagCommand}},
			{name: interpPowerShell, aliases: []string{interpPowerShell}, bins: []string{"powershell.exe", interpPowerShell}, args: []string{flagNoLogo, flagNoProfile, flagCommand}},
			{name: interpCmd, aliases: []string{interpCmd, interpCmdExe}, bins: []string{interpCmdExe}, args: []string{"/D", "/S", "/C"}},
			{name: interpPython, aliases: []string{interpPython, interpPython3}, bins: []string{"python3.exe", "python.exe", interpPython3, interpPython}, args: []string{"-c"}},
			{name: interpNode, aliases: []string{interpNode, interpNodeJS}, bins: []string{"node.exe", interpNode}, args: []string{"-e"}},
		}
	}
	return []interpreterCandidate{
		{name: interpBash, aliases: []string{interpBash}, bins: []string{interpBash}, args: []string{"-c"}},
		{name: interpZsh, aliases: []string{interpZsh}, bins: []string{interpZsh}, args: []string{"-c"}},
		{name: interpSh, aliases: []string{interpSh}, bins: []string{defaultPosixShell, interpSh}, args: []string{"-c"}},
		{name: interpFish, aliases: []string{interpFish}, bins: []string{interpFish}, args: []string{"-c"}},
		{name: "nu", aliases: []string{"nu", "nushell"}, bins: []string{"nu"}, args: []string{"-c"}},
		{name: interpPwsh, aliases: []string{interpPwsh, interpPowerShell}, bins: []string{interpPwsh}, args: []string{flagNoLogo, flagNoProfile, flagCommand}},
		{name: interpPython, aliases: []string{interpPython, interpPython3}, bins: []string{interpPython3, interpPython}, args: []string{"-c"}},
		{name: interpNode, aliases: []string{interpNode, interpNodeJS}, bins: []string{interpNode, interpNodeJS}, args: []string{"-e"}},
	}
}

// DiscoverInterpreters returns cached available interpreters, probing the host
// on first call and ordering the host's default shell first.
func DiscoverInterpreters() []InterpreterSpec {
	detectedMu.RLock()
	if detectedReady {
		out := slices.Clone(detectedInterpreters)
		detectedMu.RUnlock()
		return out
	}
	detectedMu.RUnlock()
	return RefreshInterpreters()
}

// RefreshInterpreters re-probes the host for available builtin interpreters,
// updates the process cache, and returns the freshly detected list.
func RefreshInterpreters() []InterpreterSpec {
	found := discoverInterpretersFor(runtime.GOOS, os.Getenv, exec.LookPath)
	detectedMu.Lock()
	detectedInterpreters = found
	detectedReady = true
	out := slices.Clone(detectedInterpreters)
	detectedMu.Unlock()
	return out
}

// DiscoverInterpreterNames returns the canonical names of available interpreters,
// ordered with the host's default shell first.
func DiscoverInterpreterNames() []string {
	specs := DiscoverInterpreters()
	names := make([]string, len(specs))
	for i, s := range specs {
		names[i] = s.Name
	}
	return names
}

// RefreshInterpreterNames re-probes the host and returns the canonical names of
// available builtin interpreters, default first.
func RefreshInterpreterNames() []string {
	specs := RefreshInterpreters()
	names := make([]string, len(specs))
	for i, s := range specs {
		names[i] = s.Name
	}
	return names
}

func discoverInterpretersFor(goos string, getenv func(string) string, lookPath func(string) (string, error)) []InterpreterSpec {
	candidates := interpreterCandidates(goos)
	found := make(map[string]InterpreterSpec, len(candidates))
	order := make([]string, 0, len(candidates))

	for _, c := range candidates {
		exe := lookupCandidate(c.bins, goos, getenv, lookPath)
		if exe == "" {
			continue
		}
		found[c.name] = InterpreterSpec{
			Name:       c.name,
			Executable: exe,
			Args:       slices.Clone(c.args),
		}
		order = append(order, c.name)
	}
	if len(found) == 0 {
		return nil
	}

	defaultName := pickDefaultInterpreter(goos, getenv, found)
	result := make([]InterpreterSpec, 0, len(found))
	if defaultName != "" {
		if spec, ok := found[defaultName]; ok {
			result = append(result, spec)
		}
	}
	for _, name := range order {
		if name == defaultName {
			continue
		}
		result = append(result, found[name])
	}
	return result
}

func pickDefaultInterpreter(goos string, getenv func(string) string, found map[string]InterpreterSpec) string {
	if goos != osWindows {
		if shell := strings.TrimSpace(getenv("SHELL")); shell != "" {
			base := strings.ToLower(filepath.Base(shell))
			if _, ok := found[base]; ok {
				return base
			}
		}
	}
	var preferred []string
	switch goos {
	case osWindows:
		preferred = []string{interpPwsh, interpPowerShell, interpCmd}
	case "darwin":
		preferred = []string{interpZsh, interpBash, interpSh}
	default:
		preferred = []string{interpBash, interpZsh, interpSh}
	}
	for _, name := range preferred {
		if _, ok := found[name]; ok {
			return name
		}
	}
	return ""
}

func lookupCandidate(bins []string, goos string, getenv func(string) string, lookPath func(string) (string, error)) string {
	for _, bin := range bins {
		if filepath.IsAbs(bin) {
			if isExecutableFile(bin) {
				return bin
			}
			continue
		}
		if p, err := lookPath(bin); err == nil && p != "" && !isWindowsAppStub(goos, p) {
			return p
		}
		for _, dir := range commonInterpreterDirs(goos, getenv) {
			candidate := filepath.Join(dir, bin)
			if !isWindowsAppStub(goos, candidate) && isExecutableFile(candidate) {
				return candidate
			}
		}
	}
	return ""
}

func commonInterpreterDirs(goos string, getenv func(string) string) []string {
	if goos == osWindows {
		root := strings.TrimSpace(getenv("SystemRoot"))
		if root == "" {
			root = `C:\Windows`
		}
		dirs := []string{
			filepath.Join(root, "System32"),
			filepath.Join(root, "System32", "WindowsPowerShell", "v1.0"),
		}
		if pf := strings.TrimSpace(getenv("ProgramFiles")); pf != "" {
			dirs = append(dirs, filepath.Join(pf, "PowerShell", "7"))
		}
		return dirs
	}
	dirs := []string{"/bin", "/usr/bin", "/opt/homebrew/bin", "/usr/local/bin"}
	if home := strings.TrimSpace(getenv("HOME")); home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
	}
	return dirs
}

func isWindowsAppStub(goos, path string) bool {
	if goos != osWindows {
		return false
	}
	lower := strings.ToLower(strings.ReplaceAll(path, "/", `\`))
	return strings.Contains(lower, `\microsoft\windowsapps\`) && strings.HasPrefix(filepath.Base(lower), interpPython)
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == osWindows {
		return info.Mode().IsRegular()
	}
	return info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

// ResolveInterpreter resolves a requested interpreter name (or empty for the
// default interpreter) to an executable and invocation flags.
func ResolveInterpreter(requested string) (InterpreterSpec, error) {
	return resolveInterpreterWith(requested, runtime.GOOS, DiscoverInterpreters())
}

func resolveInterpreterWith(requested, goos string, available []InterpreterSpec) (InterpreterSpec, error) {
	req := strings.TrimSpace(requested)
	if req == "" {
		if len(available) > 0 {
			return available[0], nil
		}
		if goos == osWindows {
			return InterpreterSpec{Name: interpCmd, Executable: interpCmdExe, Args: []string{"/D", "/S", "/C"}}, nil
		}
		return InterpreterSpec{Name: interpSh, Executable: defaultPosixShell, Args: []string{"-c"}}, nil
	}
	normalized := normalizeInterpreterAlias(req, goos)
	for _, spec := range available {
		if strings.EqualFold(spec.Name, normalized) {
			return spec, nil
		}
	}
	names := make([]string, len(available))
	for i, s := range available {
		names[i] = s.Name
	}
	return InterpreterSpec{}, &StartError{
		Reason: ReasonProgramNotFound,
		Err:    fmt.Errorf("proc: interpreter %q is not available (available: %s)", req, strings.Join(names, ", ")),
	}
}

func normalizeInterpreterAlias(raw, goos string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.ContainsAny(trimmed, `/\`) {
		trimmed = filepath.Base(trimmed)
	}
	lower := strings.ToLower(strings.TrimSuffix(trimmed, ".exe"))
	for _, c := range interpreterCandidates(goos) {
		if slices.Contains(c.aliases, lower) {
			return c.name
		}
	}
	return lower
}
