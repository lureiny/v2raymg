package ping

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/lureiny/v2raymg/pkg/log"
	"gopkg.in/yaml.v3"
)

// RemoteLoader loads ping nodes from a remote URL via HTTP.
type RemoteLoader struct {
	url     string
	client  *http.Client
	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewRemoteLoader creates a new RemoteLoader.
func NewRemoteLoader(url string) *RemoteLoader {
	return &RemoteLoader{
		url: url,
		client: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

// Load fetches and parses the YAML from the remote URL.
func (l *RemoteLoader) Load() ([]*PingNodeInfo, error) {
	return l.loadWithContext(context.Background())
}

func (l *RemoteLoader) loadWithContext(parentCtx context.Context) ([]*PingNodeInfo, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := l.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %q: %w", l.url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %q: status %d", l.url, resp.StatusCode)
	}

	var nf nodesFile
	if err := yaml.NewDecoder(resp.Body).Decode(&nf); err != nil {
		return nil, fmt.Errorf("parse yaml from %q: %w", l.url, err)
	}

	// Set defaults for nodes
	for _, node := range nf.Nodes {
		if len(node.Usage) == 0 {
			node.Usage = []string{"icmp", "tcp"}
		}
		if node.Port == 0 {
			node.Port = 80 // default TCP port for probing
		}
	}

	return nf.Nodes, nil
}

// Name returns the loader name.
func (l *RemoteLoader) Name() string {
	return "remote"
}

// StartReload starts a goroutine that periodically reloads nodes.
func (l *RemoteLoader) StartReload(interval time.Duration, onChange func([]*PingNodeInfo)) (stop func()) {
	l.mu.Lock()
	if l.running {
		l.mu.Unlock()
		return func() {}
	}

	reloadCtx, reloadCancel := context.WithCancel(context.Background())
	l.running = true
	l.cancel = reloadCancel
	l.wg.Add(1)
	l.mu.Unlock()

	go func() {
		defer l.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-reloadCtx.Done():
				log.Debug("remote loader stopped", "url", l.url)
				return
			case <-ticker.C:
				nodes, err := l.loadWithContext(reloadCtx)
				if reloadCtx.Err() != nil {
					log.Debug("remote loader stopped", "url", l.url)
					return
				}
				if err != nil {
					log.Error("reload ping nodes failed", "url", l.url, "err", err)
					continue
				}
				log.Info("reloaded ping nodes from remote", "url", l.url, "count", len(nodes))
				if onChange != nil {
					onChange(nodes)
				}
			}
		}
	}()

	return func() {
		l.mu.Lock()
		if l.running {
			l.running = false
			if l.cancel != nil {
				l.cancel()
			}
		}
		l.mu.Unlock()
		l.wg.Wait()
	}
}
