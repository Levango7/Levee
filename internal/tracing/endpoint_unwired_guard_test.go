package tracing

// endpoint_unwired_guard_test.go — Config.Endpoint is reserved
// for a future OTLP exporter and is ignored today (tracing.go:80-82:
// "Endpoint is reserved for the future OTLP exporter and ignored
// by the stdout exporter"). cmd/levee/cmd_serve.go plumbs
// cfg.Tracing.Endpoint into tracing.Config, so the field LOOKS
// wired from the operator's side — but no code inside this package
// ever reads it.
//
// Why this guard exists: a field that is plumbed but ignored is
// the worst shape a setting can have. The operator sets
// tracing.endpoint, the config loads it, the struct carries it —
// and nothing happens. The package doc and docs/deployment.md
// both present endpoint as a live knob.
//
// This guard pins the current honesty gap: the moment someone
// implements the OTLP exporter and reads Endpoint, the guard goes
// red and docs/deployment.md must be updated to match (and this
// guard's claim retired). It does NOT decide whether to implement
// OTLP — that is a product decision.
//
// The scan is textual on purpose: it looks for `.Endpoint` (a
// field access) in every non-test Go source of this package. The
// struct declaration (`Endpoint string`) and the doc comment have
// no leading dot, so they are not readers. Test files are excluded
// because a test reader is exactly what we expect.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigEndpointHasNoReader(t *testing.T) {
	entries, err := os.ReadDir(".")
	require.NoError(t, err, "the guard must be able to read the tracing package")

	var readers []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		b, rerr := os.ReadFile(filepath.Join(".", e.Name()))
		require.NoErrorf(t, rerr, "read %s", e.Name())
		for i, line := range strings.Split(string(b), "\n") {
			if strings.Contains(line, ".Endpoint") {
				readers = append(readers, fmt.Sprintf("%s:%d: %s", e.Name(), i+1, strings.TrimSpace(line)))
			}
		}
	}
	assert.Empty(t, readers,
		"Config.Endpoint must have no reader inside internal/tracing: it is "+
			"reserved for a future OTLP exporter and ignored today. If you "+
			"implemented the OTLP exporter, update docs/deployment.md and retire "+
			"this guard's claim.")
}
