package grpc_test

// proto_dead_fields_guard_test.go — six proto fields are
// declared in proto/levee.proto but have ZERO Go readers
// and ZERO Go writers outside the generated pb code:
//
//   - ListChangesRequest.sort_by / sort_order
//     (the gateway deliberately does not parse sortBy/sortOrder
//     query parameters — internal/grpc/rest.go)
//   - RetryHostRequest.clear_state
//     (cmd_retry.go builds the request without it)
//   - Plan.estimated_duration / Plan.potential_conflicts
//   - Batch.wait_after
//
// Why this guard exists: a declared-but-unconsumed contract
// field reads as "the client can sort / clear state / read the
// estimate" to a reader of the proto. It cannot — the fields
// compile into the wire message but nothing fills or reads
// them, so a client that sets them gets silence. The proto now
// carries a DEAD CONTRACT SURFACE comment on each; this guard
// pins that state so the fields cannot silently revive: the
// moment a production reader or writer appears, the guard goes
// red and the field is either real (keep, retire this guard's
// claim) or removed.
//
// DELETING the dead fields is an owner decision (a wire
// contract change that must regenerate wire.json and the
// frontend guard in the same commit) and is NOT done here.
//
// The scan is textual on purpose: it looks for the field
// identifier in every non-test Go source under cmd/ and
// internal/, excluding internal/grpc/pb (the generated
// definitions would match every field name). A production
// reader/writer would be a non-pb reference.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deadProtoFields are the six declared-but-unconsumed field
// identifiers this guard polices.
var deadProtoFields = []string{
	"SortBy", "SortOrder", "ClearState",
	"EstimatedDuration", "PotentialConflicts", "WaitAfter",
}

// usedProtoFieldAnchor is a pb field that IS referenced in
// production code, so the scan is proven to reach pb consumer
// code (a scan that matched nothing because it read no files
// would otherwise pass vacuously).
const usedProtoFieldAnchor = "RunId"

func protoConsumerGoSources(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..")
	var files []string
	for _, dir := range []string{"cmd", "internal"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				// Skip the generated pb code: its definitions
				// would match every field name.
				if d.Name() == "pb" && filepath.Base(filepath.Dir(path)) == "grpc" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			files = append(files, path)
			return nil
		}))
	}
	require.NotEmpty(t, files, "the scan found no production Go source — the probe would prove nothing")
	return files
}

func TestDeadProtoFieldsHaveNoGoConsumer(t *testing.T) {
	files := protoConsumerGoSources(t)
	contents := make([]string, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoErrorf(t, err, "read %s", f)
		contents = append(contents, string(b))
	}
	joined := strings.Join(contents, "\n")

	// Non-vacuous: the anchor proves the scan sees a real pb
	// field reference in production code.
	assert.Contains(t, joined, usedProtoFieldAnchor,
		"the scan must be able to see a production reference to a used "+
			"pb field (RunId) — a scan that matches nothing here would "+
			"pass vacuously")

	for _, field := range deadProtoFields {
		assert.NotContains(t, joined, field,
			"proto field %q is declared but has no Go reader or writer — "+
				"a client that sets it gets silence. Wire it (a real reader "+
				"or writer) or delete it (an owner decision that must "+
				"regenerate wire.json and the frontend guard in the same "+
				"commit); until then this guard keeps the gap visible", field)
	}
}
