package wiring

// The credential resolver expands a stored credential reference with a KDF
// (Argon2id, ~194 MiB). channelFor re-built the target descriptor on every
// step even when the host's channel was already cached and connected — one
// KDF run per step for a value the connected session never re-reads. The
// run-scoped descriptors are cached now, aligning with design-engine-wiring R3
// (credentials cached per run).

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/state"
)

type countingCredResolver struct{ calls atomic.Int32 }

func (r *countingCredResolver) ResolveTargetCredential(_ context.Context, ref string) (*channel.CredentialRef, error) {
	r.calls.Add(1)
	return &channel.CredentialRef{Username: "root", Password: "secret"}, nil
}

func TestChannelForReusesResolvedCredentialForCachedChannel(t *testing.T) {
	ctx := context.Background()
	rec := &loopRecorder{}
	res := &countingCredResolver{}
	eng, store := newLoopEngine(t, rec, WithCredentialResolver(res))
	require.NoError(t, store.UpsertTarget(ctx, &state.Target{
		ID:            "tgt-cred",
		Hostname:      "cred-host",
		Port:          2222,
		ChannelType:   "local",
		CredentialRef: "cred-1",
		Status:        "active",
		CreatedAt:     time.Now().UTC(),
	}))

	rx, err := newRunExec(ctx, eng, nil)
	require.NoError(t, err)

	ch1, ct1, err := rx.channelFor(ctx, "cred-host")
	require.NoError(t, err)
	ch2, ct2, err := rx.channelFor(ctx, "cred-host")
	require.NoError(t, err)

	assert.Same(t, ch1, ch2, "the run must reuse the cached channel")
	assert.Same(t, ct1, ct2, "the target descriptor (with the expanded credential) must be reused")
	assert.Equal(t, int32(1), res.calls.Load(),
		"the credential KDF must run once per target/run, not once per step")
}
