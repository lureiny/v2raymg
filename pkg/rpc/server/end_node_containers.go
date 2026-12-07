package server

import (
	context "context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

func containerInfoFromSnapshot(snap container.ContainerStateSnapshot) *proto.ContainerInfo {
	return &proto.ContainerInfo{
		Type:          string(snap.Type),
		SupportsChain: snap.SupportsChain,
		Enabled:       snap.Enabled,
		State:         snap.State,
		Version:       snap.Version,
		Source:        snap.Source,
	}
}

func (s *EndNodeServer) GetContainers(ctx context.Context, req *proto.GetContainersReq) (*proto.GetContainersRsp, error) {
	if s == nil || s.containerMgr == nil {
		return &proto.GetContainersRsp{Code: 0}, nil
	}
	snaps := s.containerMgr.ListContainerStates(req.GetIncludeDisabled())
	containers := make([]string, 0, len(snaps))
	infos := make([]*proto.ContainerInfo, 0, len(snaps))
	for _, snap := range snaps {
		if snap.Enabled {
			containers = append(containers, string(snap.Type))
		}
		infos = append(infos, containerInfoFromSnapshot(snap))
	}
	return &proto.GetContainersRsp{
		Code:           0,
		Containers:     containers,
		ContainerInfos: infos,
	}, nil
}

func (s *EndNodeServer) SetContainerEnabled(ctx context.Context, req *proto.SetContainerEnabledReq) (*proto.SetContainerEnabledRsp, error) {
	if s == nil || s.containerMgr == nil {
		return &proto.SetContainerEnabledRsp{
			Code: 600,
			Msg:  "container manager not initialized",
		}, nil
	}

	rawType := strings.TrimSpace(req.GetContainer())
	if rawType == "" {
		return &proto.SetContainerEnabledRsp{
			Code: 601,
			Msg:  "container is required",
		}, nil
	}

	rawCfg := strings.TrimSpace(req.GetConfigJson())
	var cfgOverride map[string]any
	if rawCfg != "" {
		if err := json.Unmarshal([]byte(rawCfg), &cfgOverride); err != nil {
			return &proto.SetContainerEnabledRsp{
				Code: 601,
				Msg:  fmt.Sprintf("invalid config_json: %v", err),
			}, nil
		}
		if cfgOverride == nil {
			return &proto.SetContainerEnabledRsp{
				Code: 601,
				Msg:  "invalid config_json: must be a JSON object",
			}, nil
		}
	}

	if !req.GetEnabled() && len(cfgOverride) > 0 {
		return &proto.SetContainerEnabledRsp{
			Code: 601,
			Msg:  "config_json is only supported when enabled is true",
		}, nil
	}

	var (
		snap *container.ContainerStateSnapshot
		err  error
	)
	if req.GetEnabled() {
		if len(cfgOverride) > 0 {
			if err := container.ValidateRuntimeConfigOverride(cfgOverride); err != nil {
				return &proto.SetContainerEnabledRsp{
					Code: 601,
					Msg:  err.Error(),
				}, nil
			}
		}
		snap, err = s.containerMgr.EnableContainer(ctx, rawType, cfgOverride)
	} else {
		snap, err = s.containerMgr.DisableContainer(ctx, rawType)
	}

	if err != nil {
		log.Error("set container enabled failed", "container", rawType, "enabled", req.GetEnabled(), "err", err)
		return &proto.SetContainerEnabledRsp{
			Code: 601,
			Msg:  err.Error(),
		}, nil
	}

	var info *proto.ContainerInfo
	if snap != nil {
		info = containerInfoFromSnapshot(*snap)
	}
	return &proto.SetContainerEnabledRsp{
		Code:          0,
		ContainerInfo: info,
	}, nil
}
