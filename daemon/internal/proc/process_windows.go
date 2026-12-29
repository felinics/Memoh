//go:build windows

package proc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// PROC_THREAD_ATTRIBUTE_JOB_LIST is not exported by x/sys/windows. Assign
// the job at creation: a crash before a separate assignment would orphan
// a suspended process whose identity has not yet been recorded.
const procThreadAttributeJobList = 0x0002000d

// Process is a user-command process created by Start.
//
// The job keeps JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE for the whole life of the
// process: when the daemon exits, its job handles close and Windows stops
// every process in the job, whether or not it was released.
type Process struct {
	job     windows.Handle
	process windows.Handle
	id      Identity
	pty     *PTY
	stdin   *os.File

	mu sync.Mutex
	// thread is the suspended main thread; zero once the process has been
	// released or killed.
	thread windows.Handle

	done    chan struct{}
	waitErr error
	exit    ExitStatus
}

// stdHandles are inheritable duplicates of the standard handles of a
// command that writes its output to files.
type stdHandles struct {
	stdin, stdout, stderr windows.Handle
	list                  []windows.Handle
	owned                 []windows.Handle
}

// createArgs holds the UTF-16 arguments of CreateProcess.
type createArgs struct {
	app, cmdLine, dir, env *uint16
}

// Start creates the user command suspended inside a new Job Object. The
// user command does not run until Release.
//
// The program and the working directory are checked here, so a missing or
// non-executable program and a missing working directory are reported by
// Start as a *StartError; Release only resumes a process whose image is
// already loaded.
func Start(_ context.Context, spec Spec) (*Process, error) {
	if len(spec.Args) == 0 {
		return nil, errEmptyCommand
	}
	if err := checkWorkDir(spec.Dir); err != nil {
		return nil, err
	}
	cmd := exec.Cmd{Env: spec.Env}
	cmd.Env = append(cmd.Environ(), spec.Overrides...)
	spec.Env = cmd.Environ()
	path, err := commandPath(spec)
	if err != nil {
		return nil, &StartError{Reason: startReasonOf(err), Err: err}
	}
	var pty *PTY
	if spec.TTY != nil {
		if pty, err = openPTY(*spec.TTY); err != nil {
			return nil, err
		}
	}
	var child, stdin *os.File
	if spec.Stdin && pty == nil {
		child, stdin, err = os.Pipe()
		if err != nil {
			return nil, err
		}
		defer func() { _ = child.Close() }()
	}
	p, err := createSuspended(path, spec, pty, child, stdin)
	if err != nil {
		if stdin != nil {
			_ = stdin.Close()
		}
		if pty != nil {
			_ = pty.Close()
		}
		return nil, err
	}
	return p, nil
}

// CreateProcess resolves the application before switching directories. Use
// the command's directory and PATH, never an implicit daemon working directory.
func commandPath(spec Spec) (string, error) {
	name := spec.Args[0]
	if filepath.IsAbs(name) {
		return exec.LookPath(name)
	}
	if name == "" || filepath.VolumeName(name) != "" || os.IsPathSeparator(name[0]) {
		return "", os.ErrInvalid
	}
	if strings.ContainsAny(name, `\/`) {
		path, err := filepath.Abs(filepath.Join(spec.Dir, name))
		if err != nil {
			return "", err
		}
		return exec.LookPath(path)
	}
	for _, entry := range spec.Env {
		key, value, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(key, "PATH") {
			continue
		}
		for _, dir := range filepath.SplitList(value) {
			if filepath.IsAbs(dir) {
				if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
					return path, nil
				}
			}
		}
	}
	return "", exec.ErrNotFound
}

// Identity returns the PID and creation time of the process.
func (p *Process) Identity() Identity {
	return p.id
}

// Release resumes the main thread so that the user command runs.
func (p *Process) Release() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.thread == 0 {
		return errReleased
	}
	count, err := windows.ResumeThread(p.thread)
	_ = windows.CloseHandle(p.thread)
	p.thread = 0
	if err != nil {
		return &StartError{Reason: startReasonOf(err), Err: fmt.Errorf("proc: resume process %d: %w", p.id.PID, err)}
	}
	if count != 1 {
		return fmt.Errorf("proc: unexpected suspend count %d for process %d", count, p.id.PID)
	}
	return nil
}

// PTY returns the pseudo console of an interactive process, or nil.
func (p *Process) PTY() *PTY {
	return p.pty
}

// Kill terminates every process in the Job Object, which includes the
// processes the user command started, and waits for the user command to
// exit. It closes the pseudo console.
func (p *Process) Kill() error {
	err := p.terminate()
	if p.pty != nil {
		_ = p.pty.Close()
	}
	return err
}

// KillGroup closes the console writer while the feed drains its last bytes.
// The feed closes the read end after observing EOF.
func (p *Process) KillGroup() error {
	err := p.terminate()
	if p.pty != nil {
		p.pty.closeConsole()
	}
	return err
}

// Wait waits for the process to exit. A non-zero exit code is reported as an
// error. It may be called more than once and from several goroutines.
func (p *Process) Wait() error {
	<-p.done
	return p.waitErr
}

// ExitStatus returns the exit code of the process. It is meaningful only
// after Wait returns. Windows has no terminating signals, so Signal is
// always empty.
func (p *Process) ExitStatus() ExitStatus {
	select {
	case <-p.done:
		return p.exit
	default:
		return ExitStatus{Code: -1}
	}
}

func (p *Process) terminate() error {
	p.mu.Lock()
	if p.thread != 0 {
		_ = windows.CloseHandle(p.thread)
		p.thread = 0
	}
	var err error
	if p.job != 0 {
		err = windows.TerminateJobObject(p.job, 1)
		if err != nil {
			_ = windows.CloseHandle(p.job)
			p.job = 0
		}
	}
	p.mu.Unlock()
	<-p.done
	if err != nil {
		return fmt.Errorf("proc: terminate job of %d: %w", p.id.PID, err)
	}
	return nil
}

// Lookup returns the identity of the live process with pid. The start time is
// the creation time from GetProcessTimes, in nanoseconds since the Unix epoch.
func Lookup(pid int) (Identity, error) {
	h, err := openProcess(pid, windows.SYNCHRONIZE)
	if err != nil {
		return Identity{}, err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	start, err := liveStartTime(h)
	if err != nil {
		return Identity{}, err
	}
	return Identity{PID: pid, StartTime: start}, nil
}

func openProcess(pid int, access uint32) (windows.Handle, error) {
	if pid <= 0 || pid > math.MaxUint32 {
		return 0, ErrNotFound
	}
	h, err := windows.OpenProcess(access|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("proc: open process %d: %w", pid, err)
	}
	return h, nil
}

// Terminate terminates the process named by id when a live process still has
// both its PID and its creation time. A process that exits before termination
// is not reported as killed.
// The Job Object of the previous daemon run is gone, so processes that the
// command started are not reached; the job's kill-on-close limit normally
// ended them when that daemon exited.
func Terminate(id Identity) (bool, error) {
	// A different process may allow queries but deny both wait and termination.
	probe, err := openProcess(id.PID, 0)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = windows.CloseHandle(probe) }()
	if start, queryErr := processStartTime(probe); queryErr != nil || start != id.StartTime {
		return false, queryErr
	}

	h, err := openProcess(id.PID, windows.SYNCHRONIZE|windows.PROCESS_TERMINATE)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// The process may have exited while we were acquiring terminate rights.
		live, lookupErr := Lookup(id.PID)
		if errors.Is(lookupErr, ErrNotFound) || lookupErr == nil && live != id {
			return false, nil
		}
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return terminateIfMatching(h, id)
}

// Recheck creation time on the very handle used to terminate and wait.
func terminateIfMatching(h windows.Handle, id Identity) (bool, error) {
	start, err := liveStartTime(h)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil || start != id.StartTime {
		return false, err
	}
	return terminateAndWait(h, id.PID)
}

func terminateAndWait(h windows.Handle, pid int) (bool, error) {
	if err := windows.TerminateProcess(h, 1); err != nil {
		// TerminateProcess also returns access denied for an already exited process.
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			state, waitErr := windows.WaitForSingleObject(h, 0)
			if waitErr == nil && state == windows.WAIT_OBJECT_0 {
				return false, nil
			}
			err = errors.Join(err, waitErr)
		}
		return true, fmt.Errorf("proc: terminate process %d: %w", pid, err)
	}
	state, err := windows.WaitForSingleObject(h, windows.INFINITE)
	if err != nil {
		return true, fmt.Errorf("proc: wait for process %d: %w", pid, err)
	}
	if state != windows.WAIT_OBJECT_0 {
		return true, fmt.Errorf("proc: unexpected wait state %d for process %d", state, pid)
	}
	return true, nil
}

// RunLaunch is not used on Windows, where the held process is the user
// command itself.
func RunLaunch(_ []string) int {
	_, _ = fmt.Fprintln(os.Stderr, "memohd: the launch subcommand is not used on Windows")
	return ExitLaunchFailed
}

// createSuspended creates path suspended inside a new Job Object, attached to
// pty when it is not nil.
func createSuspended(path string, spec Spec, pty *PTY, child, stdin *os.File) (*Process, error) {
	args, err := encodeCreateArgs(path, spec)
	if err != nil {
		return nil, err
	}
	attrs, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return nil, fmt.Errorf("proc: allocate attribute list: %w", err)
	}
	defer attrs.Delete()
	si := &windows.StartupInfoEx{}
	si.Cb = uint32(unsafe.Sizeof(*si))
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_UNICODE_ENVIRONMENT | windows.EXTENDED_STARTUPINFO_PRESENT)
	if pty == nil {
		flags |= windows.CREATE_NO_WINDOW
	}
	inherit, cleanup, err := setupStdio(spec, pty, child, attrs, si)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	si.ProcThreadAttributeList = attrs.List()

	job, err := newKillOnCloseJob()
	if err != nil {
		return nil, err
	}
	if err = attachHandles(attrs, procThreadAttributeJobList, []windows.Handle{job}); err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("proc: attach job to process creation: %w", err)
	}
	var pi windows.ProcessInformation
	err = windows.CreateProcess(args.app, args.cmdLine, nil, nil, inherit, flags, args.env, args.dir, &si.StartupInfo, &pi)
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, createProcessError(err)
	}
	return track(job, pi, pty, stdin)
}

// setupStdio sets the standard handles of the process created with attrs
// and si: the pseudo console when pty is set, otherwise the optional input
// pipe and output files of spec. It reports whether handles are
// inherited and returns a function that releases the daemon's copies once
// the process exists.
func setupStdio(spec Spec, pty *PTY, child *os.File, attrs *windows.ProcThreadAttributeListContainer, si *windows.StartupInfoEx) (bool, func(), error) {
	if pty != nil {
		// Let the console initialize all three streams. STARTF_USESTDHANDLES
		// would explicitly supply three null handles instead.
		// The attribute value is the console handle itself, not its address.
		value := *(*unsafe.Pointer)(unsafe.Pointer(&pty.console)) //nolint:gosec // G103: UpdateProcThreadAttribute takes the handle value as its pointer argument.
		if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, value, unsafe.Sizeof(pty.console)); err != nil {
			return false, nil, fmt.Errorf("proc: attach pseudo console: %w", err)
		}
		return false, func() {}, nil
	}
	if child == nil && spec.Stdout == nil && spec.Stderr == nil {
		return false, func() {}, nil
	}
	std, err := newStdHandles(spec, child)
	if err != nil {
		return false, nil, err
	}
	if err := std.attach(attrs, si); err != nil {
		std.close()
		return false, nil, err
	}
	return true, std.close, nil
}

// track records the suspended job member and waits for it in the background.
func track(job windows.Handle, pi windows.ProcessInformation, pty *PTY, stdin *os.File) (*Process, error) {
	p := &Process{job: job, process: pi.Process, thread: pi.Thread, pty: pty, stdin: stdin, done: make(chan struct{})}
	start, err := liveStartTime(pi.Process)
	if err != nil {
		// Closing the last job handle terminates the suspended process.
		p.closeHandles()
		return nil, err
	}
	p.id = Identity{PID: int(pi.ProcessId), StartTime: start}
	go p.reap()
	return p, nil
}

// createProcessError maps a CreateProcess failure to a *StartError. An
// invalid working directory is reported as ERROR_DIRECTORY.
func createProcessError(err error) error {
	reason := startReasonOf(err)
	if errors.Is(err, windows.ERROR_DIRECTORY) {
		reason = ReasonWorkDirNotFound
	}
	return &StartError{Reason: reason, Err: fmt.Errorf("proc: create process: %w", err)}
}

func (p *Process) reap() {
	p.exit = ExitStatus{Code: -1}
	_, err := windows.WaitForSingleObject(p.process, windows.INFINITE)
	if err == nil {
		var code uint32
		err = windows.GetExitCodeProcess(p.process, &code)
		if err == nil {
			// NTSTATUS exit codes read as negative numbers, as cmd.exe shows them.
			p.exit = ExitStatus{Code: int(int32(code))}
		}
		if err == nil && code != 0 {
			err = fmt.Errorf("proc: process %d exited with code %d", p.id.PID, code)
		}
	}
	p.waitErr = err
	// The leader may exit before its descendants. Close the last job handle
	// before waiting on any pipe that a descendant might still be holding.
	p.mu.Lock()
	p.closeHandles()
	p.mu.Unlock()
	p.closeStdin()
	close(p.done)
}

func (p *Process) closeHandles() {
	if p.thread != 0 {
		_ = windows.CloseHandle(p.thread)
		p.thread = 0
	}
	_ = windows.CloseHandle(p.process)
	if p.job != 0 {
		_ = windows.CloseHandle(p.job)
		p.job = 0
	}
}

func newKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("proc: create job object: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))) //nolint:gosec // G103: the Win32 call reads the limit structure in place.
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("proc: set job limits: %w", err)
	}
	return job, nil
}

// liveStartTime returns the creation time of a running process.
func liveStartTime(h windows.Handle) (int64, error) {
	// STILL_ACTIVE (259) is also a valid user exit code. Only a signaled
	// process handle proves that a process has exited.
	state, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		return 0, fmt.Errorf("proc: check process state: %w", err)
	}
	switch state {
	case windows.WAIT_OBJECT_0:
		return 0, ErrNotFound
	case uint32(windows.WAIT_TIMEOUT):
		return processStartTime(h)
	default:
		return 0, fmt.Errorf("proc: unexpected process state %d", state)
	}
}

func processStartTime(h windows.Handle) (int64, error) {
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return 0, fmt.Errorf("proc: get process times: %w", err)
	}
	return creation.Nanoseconds(), nil
}

func encodeCreateArgs(path string, spec Spec) (createArgs, error) {
	var a createArgs
	var err error
	if a.app, err = windows.UTF16PtrFromString(path); err != nil {
		return a, fmt.Errorf("proc: encode path: %w", err)
	}
	cmdLine := spec.RawCmdLine
	if cmdLine == "" {
		cmdLine = windows.ComposeCommandLine(spec.Args)
	}
	if a.cmdLine, err = windows.UTF16PtrFromString(cmdLine); err != nil {
		return a, fmt.Errorf("proc: encode command line: %w", err)
	}
	if spec.Dir != "" {
		if a.dir, err = windows.UTF16PtrFromString(spec.Dir); err != nil {
			return a, fmt.Errorf("proc: encode directory: %w", err)
		}
	}
	a.env, err = envBlock(spec.Env)
	return a, err
}

// envBlock encodes env as a UTF-16 environment block: NUL-terminated entries
// followed by an extra NUL.
func envBlock(env []string) (*uint16, error) {
	var block []uint16
	for _, kv := range env {
		u, err := windows.UTF16FromString(kv)
		if err != nil {
			return nil, fmt.Errorf("proc: encode environment: %w", err)
		}
		block = append(block, u...)
	}
	if len(block) == 0 {
		block = append(block, 0)
	}
	block = append(block, 0)
	return &block[0], nil
}

// newStdHandles duplicates only the child ends of the standard streams.
// Missing streams use the null device.
func newStdHandles(spec Spec, child *os.File) (*stdHandles, error) {
	h := &stdHandles{}
	null, err := openNullDevice()
	if err != nil {
		return nil, err
	}
	h.owned = append(h.owned, null)
	h.stdin = null
	h.stdout, h.stderr = null, null
	for _, stream := range []struct {
		f   *os.File
		dst *windows.Handle
	}{{child, &h.stdin}, {spec.Stdout, &h.stdout}, {spec.Stderr, &h.stderr}} {
		if stream.f == nil {
			continue
		}
		dup, dupErr := duplicateInheritable(windows.Handle(stream.f.Fd()))
		if dupErr != nil {
			h.close()
			return nil, dupErr
		}
		h.owned = append(h.owned, dup)
		*stream.dst = dup
	}
	h.list = h.owned
	return h, nil
}

// The attribute list retains the array until CreateProcess returns.
func attachHandles(attrs *windows.ProcThreadAttributeListContainer, attribute uintptr, handles []windows.Handle) error {
	return attrs.Update(attribute,
		unsafe.Pointer(&handles[0]), uintptr(len(handles))*unsafe.Sizeof(handles[0])) //nolint:gosec // G103: UpdateProcThreadAttribute reads the handle array in place.
}

// attach makes the handles the standard handles of the process created with
// attrs and si. Only these handles are inherited, so the command gets its
// output files and nothing else the daemon holds.
func (h *stdHandles) attach(attrs *windows.ProcThreadAttributeListContainer, si *windows.StartupInfoEx) error {
	if err := attachHandles(attrs, windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, h.list); err != nil {
		return fmt.Errorf("proc: set inherited handles: %w", err)
	}
	si.Flags = windows.STARTF_USESTDHANDLES
	si.StdInput, si.StdOutput, si.StdErr = h.stdin, h.stdout, h.stderr
	return nil
}

func (h *stdHandles) close() {
	for _, handle := range h.owned {
		_ = windows.CloseHandle(handle)
	}
	h.owned = nil
}

func openNullDevice() (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString("NUL")
	if err != nil {
		return 0, fmt.Errorf("proc: encode null device name: %w", err)
	}
	sa := &windows.SecurityAttributes{InheritHandle: 1}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, sa, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return 0, fmt.Errorf("proc: open null device: %w", err)
	}
	return h, nil
}

func duplicateInheritable(h windows.Handle) (windows.Handle, error) {
	self := windows.CurrentProcess()
	var dup windows.Handle
	if err := windows.DuplicateHandle(self, h, self, &dup, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return 0, fmt.Errorf("proc: duplicate output handle: %w", err)
	}
	return dup, nil
}
