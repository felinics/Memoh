package authority

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	// DefaultStartYieldMS applies only when the caller omits yield_time_ms.
	DefaultStartYieldMS int64 = 10_000
	// MaxStartYieldMS limits the initial wait, not the lifetime of the command.
	MaxStartYieldMS int64 = 300_000
	// DefaultAwaitYieldMS applies when an explicit wait omits yield_time_ms.
	DefaultAwaitYieldMS int64 = 30_000
	// MaxAwaitYieldMS bounds one tool wait independently of the turn safety window.
	MaxAwaitYieldMS int64 = 300_000
	// MaxStartTimeoutSeconds is the seconds-unit equivalent of MaxStartYieldMS.
	MaxStartTimeoutSeconds int64 = MaxStartYieldMS / 1000
)

// StartArgs contains only model-selectable fields.
type StartArgs struct {
	Script          string
	Interpreter     string
	TTY             bool
	Workdir         string
	Env             map[string]string
	Name            string
	YieldTimeMS     int64
	NotifyOnExit    bool
	MaxOutputTokens int64
}

// AwaitArgs describes a bounded wait for one execution, not a general event subscription.
type AwaitArgs struct {
	ExecutionID     string
	Message         string
	YieldTimeMS     int64
	Offset          int64
	MaxOutputTokens int64
}

// ReadOutputArgs selects a byte position without waiting for exit.
type ReadOutputArgs struct {
	ExecutionID     string
	Name            string
	Offset          int64
	MaxOutputTokens int64
}

// StopArgs identifies the original execution, never a process or an actor.
type StopArgs struct {
	ExecutionID string `json:"execution_id"`
	Name        string `json:"name"`
}

type outputRequest struct {
	ExecutionID     string `json:"execution_id"`
	Offset          *int64 `json:"offset"`
	MaxOutputTokens *int64 `json:"max_output_tokens"`
}

type rawStartArgs struct {
	Script          string              `json:"script"`
	Interpreter     *string             `json:"interpreter"`
	Executor        *string             `json:"executor"`
	Shell           *string             `json:"shell"`
	TTY             *bool               `json:"tty"`
	Workdir         *string             `json:"workdir"`
	Env             *map[string]*string `json:"env"`
	Name            *string             `json:"name"`
	YieldTimeMS     *int64              `json:"yield_time_ms"`
	Timeout         *int64              `json:"timeout"`
	NotifyOnExit    *bool               `json:"notify_on_exit"`
	MaxOutputTokens *int64              `json:"max_output_tokens"`
}

// ParseStart validates the same script request before registration and before dispatch.
func ParseStart(raw jsontext.Value) (StartArgs, error) {
	var rawMap map[string]jsontext.Value
	if json.Unmarshal(raw, &rawMap) != nil || rawMap == nil {
		return StartArgs{}, errors.New("invalid spawn_script arguments")
	}
	_, hasYield := rawMap["yield_time_ms"]
	_, hasTimeout := rawMap["timeout"]
	if hasYield && hasTimeout {
		return StartArgs{}, errors.New("spawn_script cannot specify both yield_time_ms and timeout")
	}
	args, err := decodeRawStartArgs(raw)
	if err != nil {
		return StartArgs{}, err
	}
	name, err := domain.ValidateToolTitle(*args.Name)
	if err != nil {
		return StartArgs{}, errors.New("invalid spawn_script arguments")
	}
	interpreter, err := resolveStartInterpreter(*args.Interpreter, *args.Executor, *args.Shell)
	if err != nil {
		return StartArgs{}, err
	}
	yieldMS, err := resolveStartYieldMS(hasTimeout, *args.Timeout, *args.YieldTimeMS)
	if err != nil {
		return StartArgs{}, err
	}
	var env map[string]string
	if len(*args.Env) > 0 {
		env, err = parseStartEnv(*args.Env)
		if err != nil {
			return StartArgs{}, err
		}
	}
	return StartArgs{
		Script:          args.Script,
		Interpreter:     interpreter,
		TTY:             *args.TTY,
		Workdir:         strings.TrimSpace(*args.Workdir),
		Env:             env,
		Name:            name,
		YieldTimeMS:     yieldMS,
		NotifyOnExit:    *args.NotifyOnExit,
		MaxOutputTokens: clampOutputTokens(*args.MaxOutputTokens),
	}, nil
}

func decodeRawStartArgs(raw jsontext.Value) (rawStartArgs, error) {
	var defaultEnv map[string]*string
	args := rawStartArgs{
		Interpreter:     new(string),
		Executor:        new(string),
		Shell:           new(string),
		TTY:             new(bool),
		Workdir:         new(string),
		Env:             &defaultEnv,
		YieldTimeMS:     new(DefaultStartYieldMS),
		Timeout:         new(int64),
		NotifyOnExit:    new(true),
		MaxOutputTokens: new(public.DefaultMaxOutputTokens),
	}
	if json.Unmarshal(raw, &args, json.RejectUnknownMembers(true)) != nil || !validRawStartStrings(args) || !validRawStartNumbers(args) {
		return rawStartArgs{}, errors.New("invalid spawn_script arguments")
	}
	return args, nil
}

func validRawStartStrings(args rawStartArgs) bool {
	return strings.TrimSpace(args.Script) != "" && !strings.ContainsRune(args.Script, 0) &&
		validOptionalString(args.Interpreter, 64) &&
		validOptionalString(args.Executor, 64) &&
		validOptionalString(args.Shell, 64) &&
		validOptionalString(args.Workdir, 4096) &&
		validOptionalString(args.Name, 0) &&
		args.Env != nil
}

func validOptionalString(ptr *string, maxLen int) bool {
	if ptr == nil || strings.ContainsRune(*ptr, 0) {
		return false
	}
	return maxLen <= 0 || len(*ptr) <= maxLen
}

func validRawStartNumbers(args rawStartArgs) bool {
	return args.TTY != nil && args.YieldTimeMS != nil && *args.YieldTimeMS >= 0 &&
		args.Timeout != nil && *args.Timeout >= 0 &&
		args.NotifyOnExit != nil &&
		args.MaxOutputTokens != nil && *args.MaxOutputTokens >= 1
}

func resolveStartInterpreter(rawInterpreter, rawExecutor, rawShell string) (string, error) {
	var selected string
	for _, raw := range []string{rawInterpreter, rawExecutor, rawShell} {
		val := strings.TrimSpace(raw)
		if val == "" {
			continue
		}
		if selected != "" && selected != val {
			return "", errors.New("spawn_script cannot specify conflicting interpreter, executor, and shell values")
		}
		selected = val
	}
	return selected, nil
}

func resolveStartYieldMS(hasTimeout bool, timeoutSec, yieldMS int64) (int64, error) {
	if hasTimeout {
		if timeoutSec > MaxStartTimeoutSeconds {
			return 0, fmt.Errorf("spawn_script timeout cannot exceed %d seconds", MaxStartTimeoutSeconds)
		}
		return timeoutSec * 1000, nil
	}
	if yieldMS > MaxStartYieldMS {
		return 0, fmt.Errorf("spawn_script yield_time_ms cannot exceed %d", MaxStartYieldMS)
	}
	return yieldMS, nil
}

func clampOutputTokens(tokens int64) int64 {
	if tokens <= 0 {
		return public.DefaultMaxOutputTokens
	}
	return min(tokens, public.MaxOutputTokensLimit)
}

// ResolveWorkdir resolves an optional per-script workdir within the session's bound workspace directory.
func ResolveWorkdir(boundDir, workdir string) (string, error) {
	base := strings.TrimSpace(boundDir)
	req := strings.TrimSpace(workdir)
	if req == "" || req == "." {
		return base, nil
	}
	if strings.ContainsRune(req, 0) || strings.ContainsRune(req, '\\') {
		return "", errors.New("invalid workdir: must be a POSIX relative subpath or path within the bound workspace directory")
	}
	cleanBase := path.Clean(base)
	cleanReq := path.Clean(req)
	if strings.HasPrefix(cleanReq, "/") {
		return resolveAbsWorkdir(cleanBase, cleanReq)
	}
	return resolveRelWorkdir(cleanBase, cleanReq)
}

func resolveAbsWorkdir(cleanBase, cleanReq string) (string, error) {
	if !strings.HasPrefix(cleanBase, "/") {
		return "", errors.New("workdir must be relative to the bound workspace directory")
	}
	if withinPosixRoot(cleanBase, cleanReq) {
		return cleanReq, nil
	}
	return "", errors.New("workdir escapes the bound workspace directory")
}

func resolveRelWorkdir(cleanBase, cleanReq string) (string, error) {
	if cleanReq == ".." || strings.HasPrefix(cleanReq, "../") {
		return "", errors.New("workdir cannot escape the bound workspace directory")
	}
	if cleanBase == "." {
		return cleanReq, nil
	}
	joined := path.Join(cleanBase, cleanReq)
	if strings.HasPrefix(cleanBase, "/") && !withinPosixRoot(cleanBase, joined) {
		return "", errors.New("workdir escapes the bound workspace directory")
	}
	if !strings.HasPrefix(cleanBase, "/") && (joined == ".." || strings.HasPrefix(joined, "../")) {
		return "", errors.New("workdir escapes the bound workspace directory")
	}
	return joined, nil
}

func withinPosixRoot(base, target string) bool {
	return target == base || base == "/" || strings.HasPrefix(target, base+"/")
}

func parseStartEnv(raw map[string]*string) (map[string]string, error) {
	env := make(map[string]string, len(raw))
	seen := make(map[string]bool, len(raw))
	for k, v := range raw {
		key := strings.ToUpper(k)
		if k == "" || strings.ContainsAny(k, "=\x00") || v == nil || strings.ContainsRune(*v, 0) || seen[key] || toolipc.ReservedEnv(key) {
			return nil, errors.New("invalid spawn_script arguments")
		}
		seen[key] = true
		env[k] = *v
	}
	return env, nil
}

func newOutputRequest() outputRequest {
	return outputRequest{Offset: new(int64), MaxOutputTokens: new(public.DefaultMaxOutputTokens)}
}

func (r outputRequest) valid() bool {
	return validExecutionID(r.ExecutionID) && r.Offset != nil && *r.Offset >= 0 && r.MaxOutputTokens != nil && *r.MaxOutputTokens >= 1
}

// ParseAwait requires a positive wait in milliseconds for one execution.
func ParseAwait(raw jsontext.Value) (AwaitArgs, error) {
	var fields map[string]jsontext.Value
	if json.Unmarshal(raw, &fields) == nil && fields != nil {
		var mixed []string
		for _, k := range []string{"timeout", "events"} {
			if _, ok := fields[k]; ok {
				mixed = append(mixed, k)
			}
		}
		if len(mixed) > 0 {
			return AwaitArgs{}, fmt.Errorf("await_event cannot mix execution_id with event-wait fields (%s): use either {message, execution_id, offset?, yield_time_ms?, max_output_tokens?} or {message, timeout, events?}", strings.Join(mixed, ", "))
		}
	}
	args := struct {
		outputRequest
		Message     *string `json:"message"`
		YieldTimeMS *int64  `json:"yield_time_ms"`
	}{outputRequest: newOutputRequest(), YieldTimeMS: new(DefaultAwaitYieldMS)}
	if json.Unmarshal(raw, &args, json.RejectUnknownMembers(true)) != nil || !args.valid() ||
		args.Message == nil || args.YieldTimeMS == nil || *args.YieldTimeMS <= 0 {
		return AwaitArgs{}, errors.New("invalid await_event arguments")
	}
	message, err := domain.ValidateToolTitle(*args.Message)
	if err != nil {
		return AwaitArgs{}, errors.New("invalid await_event arguments")
	}
	if *args.YieldTimeMS > MaxAwaitYieldMS {
		return AwaitArgs{}, fmt.Errorf("await_event yield_time_ms cannot exceed %d", MaxAwaitYieldMS)
	}
	return AwaitArgs{
		ExecutionID:     args.ExecutionID,
		Message:         message,
		YieldTimeMS:     *args.YieldTimeMS,
		Offset:          *args.Offset,
		MaxOutputTokens: clampOutputTokens(*args.MaxOutputTokens),
	}, nil
}

// ParseReadOutput accepts only an execution TypeID, public title, and optional byte offset.
func ParseReadOutput(raw jsontext.Value) (ReadOutputArgs, error) {
	args := struct {
		outputRequest
		Name *string `json:"name"`
	}{outputRequest: newOutputRequest()}
	if json.Unmarshal(raw, &args, json.RejectUnknownMembers(true)) != nil || !args.valid() || args.Name == nil {
		return ReadOutputArgs{}, errors.New("invalid read_output arguments")
	}
	name, err := domain.ValidateToolTitle(*args.Name)
	if err != nil {
		return ReadOutputArgs{}, errors.New("invalid read_output arguments")
	}
	return ReadOutputArgs{
		ExecutionID:     args.ExecutionID,
		Name:            name,
		Offset:          *args.Offset,
		MaxOutputTokens: clampOutputTokens(*args.MaxOutputTokens),
	}, nil
}

// ParseWriteStdin delegates to the shared domain parser used before JSONB storage.
func ParseWriteStdin(raw jsontext.Value) (domain.WriteStdinArgs, error) {
	return domain.ParseWriteStdinArguments(raw)
}

// ParseStop accepts only a single execution TypeID and public title.
func ParseStop(raw jsontext.Value) (StopArgs, error) {
	var args struct {
		ExecutionID string  `json:"execution_id"`
		Name        *string `json:"name"`
	}
	if json.Unmarshal(raw, &args, json.RejectUnknownMembers(true)) != nil || !validExecutionID(args.ExecutionID) || args.Name == nil {
		return StopArgs{}, errors.New("invalid stop_execution arguments")
	}
	name, err := domain.ValidateToolTitle(*args.Name)
	if err != nil {
		return StopArgs{}, errors.New("invalid stop_execution arguments")
	}
	return StopArgs{ExecutionID: args.ExecutionID, Name: name}, nil
}

func validExecutionID(value string) bool {
	_, err := workspace.ParseExecutionID(value)
	return err == nil
}
