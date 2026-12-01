package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/config"
)

func TestPluginRegistryProbeFailsClosedOnStatError(t *testing.T) {
	cfg := &config.Config{}
	cfg.Server.DataDir = "invalid\x00data-dir"
	ctx := context.Background()

	t.Run("notifiers", func(t *testing.T) {
		_, err := buildServePluginNotifiers(ctx, cfg)
		require.Error(t, err)
	})
	t.Run("modules", func(t *testing.T) {
		require.Error(t, installPluginModules(ctx, cfg))
	})
	t.Run("channels", func(t *testing.T) {
		require.Error(t, installPluginChannels(ctx, cfg))
	})
	t.Run("action policy", func(t *testing.T) {
		_, err := declaredPluginActionPolicy(ctx, cfg)
		require.Error(t, err)
	})
}
