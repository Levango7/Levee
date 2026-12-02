package aichange

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/dsl"
)

// The shape emitted by OpsMesh's remediation builder for one restart command.
func TestOpsMeshWorkflowDraftParsesAsLEVEELang(t *testing.T) {
	draft := `name: "重启 nginx"
version: "1.0"
target:
  name: ai-remediation-targets
  type: host
  hosts: ["a1"]
  min_count: 1
  max_count: 1
steps:
  - name: "cmd-0"
    action: shell.exec
    args:
      cmd: "systemctl restart nginx"
`
	workflow, err := dsl.NewParser().ParseBytes([]byte(draft))
	require.NoError(t, err)
	require.Len(t, workflow.Steps, 1)
	require.Equal(t, "systemctl restart nginx", workflow.Steps[0].Args["cmd"])
}
