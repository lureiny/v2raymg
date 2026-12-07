package container

import "github.com/lureiny/v2raymg/pkg/proxy/core/contracts"

// RelayTargetSpec describes the local inbound endpoint that a cluster-internal
// chain relay forwards traffic to.
type RelayTargetSpec struct {
	ContainerType  contracts.ContainerType
	InboundTag     string
	Protocol       contracts.Protocol
	TargetPort     uint32
	Network        string
	NeedsAuthToken bool
}

// ChainRelayEndpointProvider is an optional capability interface implemented
// by containers whose inbounds can act as cluster-internal chain relay
// downstream targets.
type ChainRelayEndpointProvider interface {
	ResolveRelayTarget(inboundTag string) (*RelayTargetSpec, error)
	BuildRelayURI(inboundTag, host string, bindPort uint32, authToken, remark string) (string, error)
}

// RelayLifecycleHook notifies the chain relay manager when a container is
// suspended (disabled or rolled back) or restored (enabled).
type RelayLifecycleHook interface {
	SuspendContainerRelays(ct contracts.ContainerType) error
	RestoreContainerRelays(ct contracts.ContainerType) error
}
