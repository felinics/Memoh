package authority

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	// DefaultStartYieldMS applies only when the caller omits yield_time_ms.
	DefaultStartYieldMS int64 = 10_000
	// MaxStartYieldMS limits the initial wait, not the lifetime of the command.
	MaxStartYieldMS int64 = 30_000
	// DefaultAwaitYieldMS applies when an explicit wait omits yield_time_ms.
	DefaultAwaitYieldMS int64 = 30_000
	// MaxAwaitYieldMS bounds one tool wait independently of the turn safety window.
	MaxAwaitYieldMS int64 = 300_000
)

// StartArgs contains only model-selectable fields.
type StartArgs struct {
	Script       string
	Env          map[string]string
	Name         string
	YieldTimeMS  int64
	NotifyOnExit bool
}

// AwaitArgs describes a bounded wait for one execution, not a general event subscription.
type AwaitArgs struct {
	ExecutionID string
	Message     string
	YieldTimeMS int64
	Offset      int64
}

// ReadOutputArgs selects a byte position without waiting for exit.
type ReadOutputArgs struct {
	ExecutionID string
	Name        string
	Offset      int64
}

// StopArgs identifies the original execution, never a process or an actor.
type StopArgs struct {
	ExecutionID string `json:"execution_id"`
	Name        string `json:"name"`
}

type outputRequest struct {
	ExecutionID string `json:"execution_id"`
	Offset      *int64 `json:"offset"`
}

// ParseStart validates the same script request before registration and before dispatch.
func ParseStart(raw jsontext.Value) (StartArgs, error) {
	// Omitted fields retain their defaults; explicit null clears the pointer.
	var defaultEnv map[string]*string
	args := struct {
		Script       string              `json:"script"`
		Env          *map[string]*string `json:"env"`
		Name         *string             `json:"name"`
		YieldTimeMS  *int64              `json:"yield_time_ms"`
		NotifyOnExit *bool               `json:"notify_on_exit"`
	}{Env: &defaultEnv, YieldTimeMS: new(DefaultStartYieldMS), NotifyOnExit: new(true)}
	if json.Unmarshal(raw, &args, json.RejectUnknownMembers(true)) != nil ||
		strings.TrimSpace(args.Script) == "" || strings.ContainsRune(args.Script, 0) ||
		args.Env == nil || args.Name == nil || args.NotifyOnExit == nil ||
		args.YieldTimeMS == nil || *args.YieldTimeMS < 0 {
		return StartArgs{}, errors.New("invalid spawn_script arguments")
	}
	name, err := domain.ValidateToolTitle(*args.Name)
	if err != nil {
		return StartArgs{}, errors.New("invalid spawn_script arguments")
	}
	if *args.YieldTimeMS > MaxStartYieldMS {
		return StartArgs{}, fmt.Errorf("spawn_script yield_time_ms cannot exceed %d", MaxStartYieldMS)
	}
	var env map[string]string
	if len(*args.Env) > 0 {
		var err error
		env, err = parseStartEnv(*args.Env)
		if err != nil {
			return StartArgs{}, err
		}
	}
	return StartArgs{
		Script: args.Script, Env: env, Name: name,
		YieldTimeMS: *args.YieldTimeMS, NotifyOnExit: *args.NotifyOnExit,
	}, nil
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
	return outputRequest{Offset: new(int64)}
}

func (r outputRequest) valid() bool {
	return validExecutionID(r.ExecutionID) && r.Offset != nil && *r.Offset >= 0
}

// ParseAwait requires a positive wait in milliseconds for one execution.
func ParseAwait(raw jsontext.Value) (AwaitArgs, error) {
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
		ExecutionID: args.ExecutionID, Message: message, YieldTimeMS: *args.YieldTimeMS,
		Offset: *args.Offset,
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
		ExecutionID: args.ExecutionID, Name: name, Offset: *args.Offset,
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
