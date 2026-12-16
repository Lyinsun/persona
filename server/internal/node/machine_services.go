package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	machineprobe "github.com/nwverse/persona/server/internal/machineops/probe"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

const (
	serviceListTimeout   = 10 * time.Second
	serviceActionTimeout = 20 * time.Second
)

type machineServiceRunner struct {
	goos     string
	uid      func() int
	lookPath func(string) (string, error)
	run      func(ctx context.Context, maxBytes int, name string, args ...string) ([]byte, bool, error)
}

func (n *Node) servicesRunner() *machineServiceRunner {
	if n.serviceRunner != nil {
		return n.serviceRunner
	}
	return &machineServiceRunner{
		goos:     runtime.GOOS,
		uid:      os.Getuid,
		lookPath: exec.LookPath,
		run:      runBoundedCommand,
	}
}

func runBoundedCommand(ctx context.Context, maxBytes int, name string, args ...string) ([]byte, bool, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	w := machineprobe.NewServiceTailBuffer(maxBytes)
	cmd.Stdout = w
	cmd.Stderr = w
	err := cmd.Run()
	return w.Bytes(), w.Truncated(), err
}

func init() {
	nodeRPC(proto.MethodMachineServiceAction, (*Node).machineServiceAction)
}

func (n *Node) machineServiceAction(ctx context.Context, params json.RawMessage) (any, error) {
	var a proto.MachineServiceActionParams
	if len(params) == 0 || json.Unmarshal(params, &a) != nil {
		return nil, &rpc.Error{Code: "bad_request", Message: "invalid machine.service_action params"}
	}
	if err := proto.ValidateServiceID(a.Kind, a.ID); err != nil {
		return nil, &rpc.Error{Code: "bad_request", Message: err.Error()}
	}
	if err := proto.ValidateServiceAction(a.Action); err != nil {
		return nil, &rpc.Error{Code: "bad_request", Message: err.Error()}
	}
	if !a.Confirmed {
		return nil, &rpc.Error{Code: "bad_request", Message: "explicit confirmation is required"}
	}

	r := n.servicesRunner()
	if protected, note := machineprobe.IsProtectedService(a.Kind, a.ID, a.ID.String()); protected {
		return nil, &rpc.Error{Code: proto.CodeServiceProtected, Message: note}
	}

	switch a.Kind {
	case proto.ServiceKindSystemd:
		if r.goos != "linux" {
			return nil, &rpc.Error{Code: "bad_request", Message: "systemd is only available on Linux"}
		}
		return r.systemdAction(ctx, a.ID, a.Action)
	case proto.ServiceKindLaunchd:
		if r.goos != "darwin" {
			return nil, &rpc.Error{Code: "bad_request", Message: "launchd is only available on macOS"}
		}
		return r.launchdAction(ctx, a.ID, a.Action)
	case proto.ServiceKindDocker:
		return r.dockerAction(ctx, a.ID, a.Action)
	default:
		return nil, &rpc.Error{Code: "bad_request", Message: "invalid service kind"}
	}
}

func (r *machineServiceRunner) systemdAction(ctx context.Context, unit proto.ServiceID, action string) (proto.MachineServiceActionResult, error) {
	if _, err := r.lookPath("systemctl"); err != nil {
		return proto.MachineServiceActionResult{}, errors.New("systemctl not found")
	}
	cctx, cancel := context.WithTimeout(ctx, serviceActionTimeout)
	defer cancel()
	out, _, err := r.run(cctx, 16*1024, "systemctl", "--user", action, "--", unit.String())
	if err != nil {
		if cctx.Err() != nil {
			return proto.MachineServiceActionResult{}, &rpc.Error{Code: "timeout", Message: "systemctl timed out"}
		}
		return proto.MachineServiceActionResult{}, errors.New(machineprobe.FirstErrorLine(out, err))
	}
	return proto.MachineServiceActionResult{
		Kind:   proto.ServiceKindSystemd,
		ID:     unit,
		Action: action,
		OK:     true,
		Output: strings.TrimSpace(string(out)),
	}, nil
}

func (r *machineServiceRunner) launchdAction(ctx context.Context, label proto.ServiceID, action string) (proto.MachineServiceActionResult, error) {
	if _, err := r.lookPath("launchctl"); err != nil {
		return proto.MachineServiceActionResult{}, errors.New("launchctl not found")
	}
	uid := 0
	if r.uid != nil {
		uid = r.uid()
	}
	target := fmt.Sprintf("gui/%d/%s", uid, label)
	var args []string
	switch action {
	case proto.ServiceActionStart:
		args = []string{"kickstart", target}
	case proto.ServiceActionRestart:
		args = []string{"kickstart", "-k", target}
	case proto.ServiceActionStop:
		args = []string{"kill", "SIGTERM", target}
	default:
		return proto.MachineServiceActionResult{}, &rpc.Error{Code: "bad_request", Message: "invalid service action"}
	}
	cctx, cancel := context.WithTimeout(ctx, serviceActionTimeout)
	defer cancel()
	out, _, err := r.run(cctx, 16*1024, "launchctl", args...)
	if err != nil {
		if cctx.Err() != nil {
			return proto.MachineServiceActionResult{}, &rpc.Error{Code: "timeout", Message: "launchctl timed out"}
		}
		return proto.MachineServiceActionResult{}, errors.New(machineprobe.FirstErrorLine(out, err))
	}
	return proto.MachineServiceActionResult{
		Kind:   proto.ServiceKindLaunchd,
		ID:     label,
		Action: action,
		OK:     true,
		Output: strings.TrimSpace(string(out)),
	}, nil
}

func (r *machineServiceRunner) dockerAction(ctx context.Context, id proto.ServiceID, action string) (proto.MachineServiceActionResult, error) {
	if _, err := r.lookPath("docker"); err != nil {
		return proto.MachineServiceActionResult{}, errors.New("docker not found")
	}
	rawID := id.String()
	// Resolve the container name before acting so Persona's own containers
	// (e.g. persona-postgres) cannot be controlled by passing a container ID.
	// Fail closed if the container name cannot be resolved.
	inspectCtx, inspectCancel := context.WithTimeout(ctx, serviceListTimeout)
	inspectOut, _, inspectErr := r.run(inspectCtx, 4096, "docker", "inspect", "--format", "{{.Name}}", "--", rawID)
	inspectCtxErr := inspectCtx.Err()
	inspectCancel()
	if inspectErr != nil {
		if inspectCtxErr != nil {
			return proto.MachineServiceActionResult{}, &rpc.Error{Code: "timeout", Message: "docker inspect timed out"}
		}
		return proto.MachineServiceActionResult{}, errors.New(machineprobe.FirstErrorLine(inspectOut, inspectErr))
	}
	resolvedName := strings.TrimPrefix(strings.TrimSpace(string(inspectOut)), "/")
	if resolvedName == "" {
		return proto.MachineServiceActionResult{}, errors.New("unable to resolve docker container name")
	}
	if protected, note := machineprobe.IsProtectedService(proto.ServiceKindDocker, id, resolvedName); protected {
		return proto.MachineServiceActionResult{}, &rpc.Error{Code: proto.CodeServiceProtected, Message: note}
	}

	cctx, cancel := context.WithTimeout(ctx, serviceActionTimeout)
	defer cancel()
	out, _, err := r.run(cctx, 16*1024, "docker", action, "--", rawID)
	if err != nil {
		if cctx.Err() != nil {
			return proto.MachineServiceActionResult{}, &rpc.Error{Code: "timeout", Message: "docker command timed out"}
		}
		return proto.MachineServiceActionResult{}, errors.New(machineprobe.FirstErrorLine(out, err))
	}
	return proto.MachineServiceActionResult{
		Kind:   proto.ServiceKindDocker,
		ID:     id,
		Action: action,
		OK:     true,
		Output: strings.TrimSpace(string(out)),
	}, nil
}
