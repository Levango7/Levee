package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	sshchannel "github.com/nexus/levee/internal/channel/ssh"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/wiring"
)

func TestNewCLIChangeServiceAppliesSnapshotAndSSHConfig(t *testing.T) {
	dir := t.TempDir()
	knownHosts := filepath.Join(dir, "known_hosts")
	keyPath := filepath.Join(dir, "demo_key")
	snapshotDir := filepath.Join(dir, "snapshots")
	cfgPath := filepath.Join(dir, "config.yaml")
	raw, err := yaml.Marshal(map[string]any{
		"server": map[string]any{"data_dir": dir},
		"channel": map[string]any{"ssh": map[string]any{
			"strict_host_check": true,
			"known_hosts":       knownHosts,
			"become_method":     "sudo",
			"become_user":       "deploy",
			"auth_method":       "password",
			"port":              2222,
			"connect_timeout":   "17s",
			"key_path":          keyPath,
			"pool_size":         7,
		}},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfgPath, raw, 0o600))

	previousConfig, previousAs := optConfigPath, optAs
	optConfigPath, optAs = cfgPath, ""
	previousFactory := cliEngineFactory
	previousSSH := sshchannel.NewConfig()
	previousPool := sshchannel.DefaultPoolSize()
	t.Cleanup(func() {
		optConfigPath, optAs = previousConfig, previousAs
		cliEngineFactory = previousFactory
		sshchannel.SetDefaultConfig(
			previousSSH.StrictHostCheck,
			previousSSH.KnownHostsPath,
			previousSSH.BecomeMethod,
			previousSSH.BecomeUser,
			previousSSH.AuthMethod,
			previousSSH.Port,
			previousSSH.ConnectTimeout,
		)
		sshchannel.SetDefaultKeyPath(previousSSH.KeyPath)
		sshchannel.SetDefaultPoolSize(previousPool)
	})
	t.Setenv("LEVEE_ENGINE_SNAPSHOT_DIR", snapshotDir)
	t.Setenv("LEVEE_MASTER_PASSWORD", "")

	var assembled *wiring.Engine
	cliEngineFactory = func(store state.Store, opts ...wiring.Option) *wiring.Engine {
		assembled = wiring.NewEngine(store, opts...)
		return assembled
	}
	svc, err := newCLIChangeService(newTestStore(t))
	require.NoError(t, err)
	require.NotNil(t, svc)
	require.NotNil(t, assembled)

	engineValue := reflect.ValueOf(assembled).Elem()
	snapshotField := engineValue.FieldByName("snapshotDir")
	require.True(t, snapshotField.IsValid(), "the assembly test must observe the engine snapshot option")
	assert.Equal(t, snapshotDir, snapshotField.String())

	sshConfig := sshchannel.NewConfig()
	assert.True(t, sshConfig.StrictHostCheck)
	assert.Equal(t, knownHosts, sshConfig.KnownHostsPath)
	assert.Equal(t, "sudo", sshConfig.BecomeMethod)
	assert.Equal(t, "deploy", sshConfig.BecomeUser)
	assert.Equal(t, "password", sshConfig.AuthMethod)
	assert.Equal(t, 2222, sshConfig.Port)
	assert.Equal(t, 17*time.Second, sshConfig.ConnectTimeout)
	assert.Equal(t, keyPath, sshConfig.KeyPath)
	assert.Equal(t, 7, sshchannel.DefaultPoolSize())
}
