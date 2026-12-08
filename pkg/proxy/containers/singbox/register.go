package singbox

import (
	"fmt"

	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

func init() {
	container.RegisterFactory(contracts.ContainerSingbox, &singboxFactory{})
}

type singboxFactory struct{}

func (f *singboxFactory) NewConfigObj() container.ContainerConfig {
	return &SingboxConfig{}
}

func (f *singboxFactory) New(opts container.BuildOptions) (container.Container, error) {
	cfg, ok := opts.Config.(*SingboxConfig)
	if !ok || cfg == nil {
		return nil, fmt.Errorf("singbox: invalid config type, expected *SingboxConfig")
	}
	var options []SingboxOption
	if opts.StoreMgr != nil {
		options = append(options, WithStoreMgr(opts.StoreMgr))
	}
	if opts.UserManager != nil {
		options = append(options, WithUserManager(opts.UserManager))
	}
	if opts.PortClaimer != nil {
		options = append(options, WithPortClaimer(opts.PortClaimer))
	}
	return NewSingboxContainer(*cfg, options...)
}
