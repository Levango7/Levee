// approval_expiry_e2e_test.go drives the approval-expiry
// lifecycle across the service boundary — the gap the
// unit tests leave open: expiry_test.go pins ExpirySweeper
// in isolation, but nothing pins that an expired approval
// can no longer be decided AND that the change service's
// apply gate stays refused for it.
//
// The lifecycle under test:
//   1. a pending approval whose ExpiresAt has already
//      passed;
//   2. the sweeper settles it to StatusExpired (durable);
//   3. a decision on the expired record is refused — an
//      expired approval can never become approved;
//   4. therefore the run never reaches StatusApproved and
//      the apply gate refuses.
//
// This is the honest end-to-end shape: expiry is detection,
// not a gate, so a late sweep only delays the visible truth;
// the apply gate is the enforcement, and it must stay closed
// for an expired chain.

package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/grpc/pb"
)

func TestApprovalExpiryLifecycleBlocksApply(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	as := approval.NewService(&kickoffStoreAdapter{store: store})
	runID := seedRunIn(t, store, "alice", "prod")

	// 1. A pending approval that has already aged out.
	ap, err := as.Create(ctx, approval.CreateRequest{
		RunID: runID, Level: approval.LevelHigh,
		Approvers: []string{"bob"}, MinApprovers: 1,
		ExpiresAt: time.Now().UTC().Add(-time.Minute),
		Initiator: "alice",
	})
	require.NoError(t, err)

	pre, err := as.Get(ctx, ap.ID)
	require.NoError(t, err)
	assert.Equal(t, approval.StatusPending, pre.Status,
		"the chain starts pending; expiry is detection, not an instant gate")

	// 2. The sweeper settles it durably to expired.
	sweeper := approval.NewExpirySweeper(as, time.Minute, nil)
	settled, err := sweeper.SweepOnce(ctx)
	require.NoError(t, err)
	require.Len(t, settled, 1, "exactly the aged-out record settles")
	assert.Equal(t, approval.StatusExpired, settled[0].Status)

	post, err := as.Get(ctx, ap.ID)
	require.NoError(t, err)
	assert.Equal(t, approval.StatusExpired, post.Status,
		"the settlement is durable, not a preview")

	// 3. An expired approval can no longer be decided — the
	//    quorum can never land, so the run can never reach
	//    StatusApproved.
	err = as.Approve(ctx, ap.ID, "bob")
	require.Error(t, err,
		"an expired approval must refuse a decision; otherwise a late vote could still authorise apply")

	// 4. The change service apply gate stays refused: the run
	//    never reached StatusApproved.
	svc := NewChangeService(store, nil, as, nil)
	_, err = svc.ApplyChange(ctx, &pb.ApplyChangeRequest{ChangeId: runID})
	require.Error(t, err,
		"apply must be refused for a change whose approval expired undecided")
	assert.Contains(t, err.Error(), "cannot apply")
}
