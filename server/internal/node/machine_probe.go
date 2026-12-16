package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	machineprobe "github.com/nwverse/persona/server/internal/machineops/probe"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// Keep the RPC-specific decoding here. Local callers pass the typed params directly.
func init() {
	nodeRPC(proto.MethodMachineStorage, (*Node).machineStorage)
	nodeRPC(proto.MethodMachineStorageHotspots, (*Node).machineStorageHotspots)
	nodeRPC(proto.MethodMachineToolchain, (*Node).machineToolchain)
	nodeRPC(proto.MethodMachineNetwork, (*Node).machineNetwork)
	nodeRPC(proto.MethodMachinePorts, (*Node).machinePorts)
	nodeRPC(proto.MethodMachineProcesses, (*Node).machineProcesses)
	nodeRPC(proto.MethodMachineServices, (*Node).machineServices)
	nodeRPC(proto.MethodMachineServiceLogs, (*Node).machineServiceLogs)
}

func (n *Node) localProbe() *machineprobe.Local {
	n.probeOnce.Do(func() { n.probe = machineprobe.NewLocal(n.home, n.dir, n.logger) })
	return n.probe
}

func (n *Node) machineStorage(ctx context.Context, _ json.RawMessage) (proto.MachineStorageReport, error) {
	return n.localProbe().Storage(ctx)
}

func (n *Node) machineStorageHotspots(ctx context.Context, params json.RawMessage) (proto.MachineStorageHotspotsReport, error) {
	var p proto.StorageHotspotsParams
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return proto.MachineStorageHotspotsReport{}, &rpc.Error{Code: storageCodeBadRequest, Message: err.Error()}
		}
	}

	return n.localProbe().StorageHotspots(ctx, p)
}

func (n *Node) machineToolchain(ctx context.Context, p proto.MachineToolchainParams) (proto.MachineToolchainReport, error) {
	return n.localProbe().Toolchain(ctx, p)
}

func (n *Node) machineNetwork(ctx context.Context, params json.RawMessage) (proto.MachineNetworkReport, error) {
	if err := validateMachineNetworkParams(params); err != nil {
		return proto.MachineNetworkReport{}, err
	}
	return n.localProbe().Network(ctx)
}

func validateMachineNetworkParams(params json.RawMessage) error {
	trimmed := bytes.TrimSpace(params)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var p proto.MachineNetworkParams
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return errors.New("bad machine.network params")
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("bad machine.network params")
	}
	return nil
}

func (n *Node) machinePorts(ctx context.Context, p proto.MachinePortsParams) (proto.MachinePortsResult, error) {
	return n.localProbe().Ports(ctx, p)
}

func (n *Node) machineProcesses(ctx context.Context, p proto.MachineProcessesParams) (proto.MachineProcessesResult, error) {
	return n.localProbe().Processes(ctx, p)
}

func (n *Node) machineServices(ctx context.Context, _ json.RawMessage) (proto.MachineServicesReport, error) {
	return n.localProbe().Services(ctx)
}

func (n *Node) machineServiceLogs(ctx context.Context, params json.RawMessage) (proto.MachineServiceLogsResult, error) {
	var a proto.MachineServiceLogsParams
	if len(params) > 0 {
		if err := json.Unmarshal(params, &a); err != nil {
			return proto.MachineServiceLogsResult{}, &rpc.Error{Code: "bad_request", Message: "invalid machine.service_logs params"}
		}
	}

	return n.localProbe().ServiceLogs(ctx, a)
}
