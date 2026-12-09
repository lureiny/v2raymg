package appconfig

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadFromFile_RemovedKeysStillDecodeAndValidate guards rolling upgrades:
// configs written before only_gateway / subscription.remote_urls /
// cluster_user.sync_interval_sec / cluster_user.bootstrap_from_local were
// removed must keep loading and validating cleanly (unknown keys are ignored).
func TestLoadFromFile_RemovedKeysStillDecodeAndValidate(t *testing.T) {
	cases := map[string]string{
		"config.yaml": `
end_node:
  jwt_secret: "a-sufficiently-long-secret-value"
  only_gateway: true
  cluster:
    heartbeat_interval_sec: 7
subscription:
  remote_urls:
    - https://example.com/sub
cluster_user:
  enabled: true
  default_group: vip
  sync_interval_sec: 9
  bootstrap_from_local: false
containers:
  containers:
    - type: xray
      enabled: true
`,
		"config.json": `{
  "end_node": {"jwt_secret": "a-sufficiently-long-secret-value", "only_gateway": true,
               "cluster": {"heartbeat_interval_sec": 7}},
  "subscription": {"remote_urls": ["https://example.com/sub"]},
  "cluster_user": {"enabled": true, "default_group": "vip", "sync_interval_sec": 9, "bootstrap_from_local": false},
  "containers": {"containers": [{"type": "xray", "enabled": true}]}
}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), name)
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

			cfg, err := LoadFromFileWithValidate(path)
			require.NoError(t, err)
			require.NotNil(t, cfg)

			// Surviving keys next to the removed ones are unaffected.
			assert.Equal(t, 7, cfg.EndNode.Cluster.HeartbeatIntervalSec)
			assert.True(t, cfg.ClusterUser.Enabled)
			assert.Equal(t, "vip", cfg.ClusterUser.DefaultGroup)
		})
	}
}
