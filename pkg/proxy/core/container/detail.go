package container

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	proxyerrors "github.com/lureiny/v2raymg/pkg/proxy/errors"
)

// GetInboundDetail returns the unified inbound.Detail for tag across registered
// containers. When containerFilter is non-empty, it is normalized via
// contracts.NormalizeContainerType and only that container is queried. When
// containerFilter is empty, registered containers are searched in ascending
// ContainerType order without hardcoded container switches.
func (m *ContainerMgr) GetInboundDetail(tag string, containerFilter contracts.ContainerType, summarizeChain inbound.ChainSummarizer) (*inbound.Detail, error) {
	if m == nil {
		return nil, fmt.Errorf("container manager is nil")
	}

	if strings.TrimSpace(string(containerFilter)) != "" {
		ct := contracts.NormalizeContainerType(string(containerFilter))
		c, ok := m.Get(ct)
		if !ok || c == nil {
			return nil, fmt.Errorf("container %q (resolved from %q) not found or not enabled", ct, containerFilter)
		}
		inb, err := c.GetInboundConfig(tag)
		if err != nil || inb == nil {
			return nil, newInboundNotFoundError(tag, err)
		}
		return buildInboundDetail(ct, c, inb, tag, summarizeChain)
	}

	types := m.sortedTypes()
	for _, ct := range types {
		c, ok := m.Get(ct)
		if !ok || c == nil {
			continue
		}
		inb, err := c.GetInboundConfig(tag)
		if err != nil || inb == nil {
			continue
		}
		return buildInboundDetail(ct, c, inb, tag, summarizeChain)
	}

	return nil, newInboundNotFoundError(tag, nil)
}

// ListInboundDetails returns unified inbound.Detail snapshots across registered
// containers (or only the normalized containerFilter when non-empty), sorted
// deterministically by (Container, Tag).
func (m *ContainerMgr) ListInboundDetails(containerFilter contracts.ContainerType, summarizeChain inbound.ChainSummarizer) ([]*inbound.Detail, error) {
	if m == nil {
		return nil, fmt.Errorf("container manager is nil")
	}

	var targetTypes []contracts.ContainerType
	if strings.TrimSpace(string(containerFilter)) != "" {
		ct := contracts.NormalizeContainerType(string(containerFilter))
		c, ok := m.Get(ct)
		if !ok || c == nil {
			return nil, fmt.Errorf("container %q (resolved from %q) not found or not enabled", ct, containerFilter)
		}
		targetTypes = []contracts.ContainerType{ct}
	} else {
		targetTypes = m.sortedTypes()
	}

	details := make([]*inbound.Detail, 0)
	for _, ct := range targetTypes {
		c, ok := m.Get(ct)
		if !ok || c == nil {
			continue
		}
		inbs := slices.Clone(c.ListInboundConfigs())
		slices.SortFunc(inbs, func(a, b inbound.Inbound) int {
			var ta, tb string
			if a != nil {
				ta = a.Tag()
			}
			if b != nil {
				tb = b.Tag()
			}
			return cmp.Compare(ta, tb)
		})
		for _, inb := range inbs {
			detail, err := buildInboundDetail(ct, c, inb, "", summarizeChain)
			if err != nil {
				return nil, err
			}
			details = append(details, detail)
		}
	}

	slices.SortFunc(details, func(a, b *inbound.Detail) int {
		if a.Container != b.Container {
			return cmp.Compare(string(a.Container), string(b.Container))
		}
		return cmp.Compare(a.Tag, b.Tag)
	})

	return details, nil
}

func (m *ContainerMgr) sortedTypes() []contracts.ContainerType {
	types := m.Types()
	slices.SortFunc(types, func(a, b contracts.ContainerType) int {
		return cmp.Compare(string(a), string(b))
	})
	return types
}

func buildInboundDetail(ct contracts.ContainerType, c Container, inb inbound.Inbound, fallbackTag string, summarizeChain inbound.ChainSummarizer) (*inbound.Detail, error) {
	var metaPtr *contracts.InboundMeta
	if inb != nil {
		metaTag := inb.Tag()
		if metaTag == "" {
			metaTag = fallbackTag
		}
		if mp, ok := c.(InboundMetaProvider); ok {
			if meta, found := mp.GetInboundMeta(metaTag); found {
				metaPtr = &meta
			}
		}
	}
	return inbound.BuildDetail(ct, inb, metaPtr, summarizeChain)
}

func newInboundNotFoundError(tag string, cause error) error {
	var wrappedCause error = ErrInboundNotFound
	if cause != nil {
		wrappedCause = errors.Join(ErrInboundNotFound, cause)
	}
	return proxyerrors.Wrap(
		proxyerrors.ErrInboundNotFound,
		fmt.Sprintf("inbound with tag(%s) is not exist", tag),
		wrappedCause,
	)
}
