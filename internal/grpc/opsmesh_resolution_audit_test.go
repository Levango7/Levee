package grpc

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
)

// A Change created over gRPC records audit rows owned by the default tenant so
// the tenant-scoped audit evidence lookup in buildOpsMeshResolution finds them
// instead of reporting an all-zero record hash with Verified=false.
func TestOpsMeshResolutionAuditEvidenceVerifiesGRPCAuditRows(t *testing.T) {
	engine := &racingEngine{runID: "unused", runSuccess: true}
	svc, store := newTestChangeServiceWithEngine(t, engine.adapter())
	ctx := context.Background()
	created, err := svc.CreateChange(ctx, &pb.CreateChangeRequest{
		Label:        "p1-audit-evidence",
		WorkflowFile: "name: test\nversion: \"1.0\"\n",
		Environment:  "lab",
		Params:       map[string]string{"alert_id": "alert-demo-1", "proposal_id": "proposal-1"},
	})
	require.NoError(t, err)

	rows, err := store.ListAudits(ctx, state.AuditFilter{
		RunID: created.GetId(), TenantID: state.DefaultTenantID,
	})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, state.DefaultTenantID, rows[0].TenantID)
	assert.NotEmpty(t, rows[0].CurrHash)

	run, err := store.GetRun(ctx, created.GetId())
	require.NoError(t, err)
	require.NotNil(t, run)
	resolution, err := svc.buildOpsMeshResolution(ctx, run, runstatus.StatusCompleted, nil)
	require.NoError(t, err)
	require.NotNil(t, resolution)
	assert.True(t, resolution.Audit.Verified)
	assert.NotEqual(t, strings.Repeat("0", 64), resolution.Audit.RecordHash)
}
