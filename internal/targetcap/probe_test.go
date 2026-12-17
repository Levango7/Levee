package targetcap

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/executor"
	"github.com/nexus/levee/internal/executor/modules/file"
	"github.com/nexus/levee/internal/executor/modules/mysql"
	"github.com/nexus/levee/internal/executor/modules/pg"
	"github.com/nexus/levee/internal/executor/modules/pkg"
	"github.com/nexus/levee/internal/executor/modules/shell"
	"github.com/nexus/levee/internal/executor/modules/svc"
	"github.com/nexus/levee/internal/executor/modules/user"
)

type probeChannel struct {
	responses map[string]channel.ExecResult
	execs     []string
}

func (c *probeChannel) Connect(context.Context) error                   { return nil }
func (c *probeChannel) IsConnected() bool                               { return true }
func (c *probeChannel) Close() error                                    { return nil }
func (c *probeChannel) Upload(context.Context, string, io.Reader) error { return nil }
func (c *probeChannel) Download(context.Context, string) (io.Reader, error) {
	return nil, io.EOF
}
func (c *probeChannel) Exec(_ context.Context, command string) (*channel.ExecResult, error) {
	c.execs = append(c.execs, command)
	if response, ok := c.responses[command]; ok {
		result := response
		return &result, nil
	}
	return &channel.ExecResult{ExitCode: 1}, nil
}

func TestProbeReportsObservedCapabilitiesWithoutMutating(t *testing.T) {
	ch := &probeChannel{responses: map[string]channel.ExecResult{
		"uname -s":                     {ExitCode: 0, Stdout: "Linux\n"},
		"cat /etc/os-release":          {ExitCode: 0, Stdout: "ID=alpine\nVERSION_ID=3.23.0\n"},
		"which apt":                    {ExitCode: 1},
		"which dnf":                    {ExitCode: 1},
		"which yum":                    {ExitCode: 1},
		"which apk":                    {ExitCode: 0},
		"which systemctl":              {ExitCode: 1},
		"which service":                {ExitCode: 0},
		"which psql":                   {ExitCode: 0},
		"psql --version":               {ExitCode: 0, Stdout: "psql (PostgreSQL) 16.15\n"},
		"which pg_dump":                {ExitCode: 0},
		"pg_dump --version":            {ExitCode: 0, Stdout: "pg_dump (PostgreSQL) 16.15\n"},
		"pg_dump --help":               {ExitCode: 0, Stdout: "--restrict-key=KEY\n"},
		"which sh":                     {ExitCode: 0},
		"test -d /tmp && test -w /tmp": {ExitCode: 0},
		"which sha256sum":              {ExitCode: 0},
		"which chmod":                  {ExitCode: 0},
		"which chown":                  {ExitCode: 0},
		"which rm":                     {ExitCode: 0},
	}}
	report, err := Probe(context.Background(), ch, "alpine-1")
	require.NoError(t, err)
	assert.Equal(t, SchemaVersion, report.SchemaVersion)
	assert.Equal(t, "apk", report.PackageManager)
	assert.Equal(t, "sysvinit", report.InitSystem)
	assert.Equal(t, "alpine", report.OS["ID"])
	assert.Contains(t, report.Evidence, "not an acceptance verdict")

	byName := map[string]Action{}
	for _, action := range report.Actions {
		byName[action.Name] = action
	}
	assert.Equal(t, Supported, byName["pkg.install"].Status)
	assert.Equal(t, Supported, byName["svc.start"].Status)
	assert.Equal(t, Supported, byName["pg.schema_restore"].Status)
	assert.Equal(t, Unsupported, byName["mysql.query"].Status)
	assert.Equal(t, Unknown, byName["mysql.replica_switch"].Status)
	assert.Equal(t, Unsupported, byName["user.add"].Status)
	assert.Equal(t, 26, report.Summary.Supported)
	assert.Equal(t, 9, report.Summary.Unsupported)
	assert.Equal(t, 1, report.Summary.Unknown)
	assert.Len(t, report.Actions, 36)

	for _, command := range ch.execs {
		for _, forbidden := range []string{"apk add", "apk del", "apk upgrade", "DROP ", "systemctl start", "service "} {
			assert.NotContains(t, command, forbidden, "probe must not mutate the target")
		}
	}
}

func TestProbeRejectsNilChannel(t *testing.T) {
	_, err := Probe(context.Background(), nil, "x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nil channel")
}

func TestCommandOutputFailsClosedToEmpty(t *testing.T) {
	ch := &probeChannel{responses: map[string]channel.ExecResult{
		"uname -s": {ExitCode: 1, Stdout: "not-a-kernel"},
	}}
	assert.Empty(t, commandOutput(context.Background(), ch, "uname -s"))
	assert.False(t, strings.Contains(commandOutput(context.Background(), ch, "uname -s"), "not-a-kernel"))
}

// TestProbeCoversEveryRegisteredAction is the drift guard for the
// action-count surface: the probe must report exactly the action set
// the executor registry knows about. A module that gains an action
// without the probe learning its name (the pg.schema_snapshot_full
// omission this test was written for) makes the self-diagnosis
// under-report capability and desynchronises the "N actions" prose
// in docs/cli-reference.md and docs/compatibility-matrix.md.
func TestProbeCoversEveryRegisteredAction(t *testing.T) {
	e := executor.NewExecutor()
	e.RegisterModule(&file.Module{})
	e.RegisterModule(&mysql.Module{})
	e.RegisterModule(&pg.Module{})
	e.RegisterModule(&pkg.Module{})
	e.RegisterModule(&shell.Module{})
	e.RegisterModule(&svc.Module{})
	e.RegisterModule(&user.Module{})

	expected := map[string]bool{}
	for _, name := range e.Modules() {
		m, ok := e.Module(name)
		require.True(t, ok, "module %q should be retrievable", name)
		for _, action := range m.Actions() {
			expected[name+"."+action] = true
		}
	}
	require.NotEmpty(t, expected, "registry must enumerate the built-in modules")

	ch := &probeChannel{responses: map[string]channel.ExecResult{}}
	report, err := Probe(context.Background(), ch, "drift-guard")
	require.NoError(t, err)

	reported := map[string]bool{}
	for _, action := range report.Actions {
		reported[action.Name] = true
	}
	assert.Equal(t, expected, reported, "probe action set must equal the executor registry action set")
}
