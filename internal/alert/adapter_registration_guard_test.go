package alert_test

// adapter_registration_guard_test.go — the Nagios and Zabbix
// alert adapters are exported, fully implemented, and
// exercised by their own tests, but production registers
// ONLY the prometheus and custom adapters
// (cmd/levee/cmd_alert.go RegisterAdapter calls).
//
// Why this guard exists: ~470 lines of production adapter
// code that no deployment path reaches reads as "supported"
// to a reader scanning the package. It is not — a workflow
// that named a nagios or zabbix adapter would fail at
// registration time, not silently. This guard pins the
// unregistered state so it cannot silently revive: the
// moment a production registration appears, the guard goes
// red and the adapters are either real (keep, update this
// guard's claim) or removed.
//
// Registering the adapters (wiring Nagios/Zabbix alerting
// into serve) is a product decision and is NOT done here.
// cmd/levee/cmd_alert.go is owned by the alert CLI line
// (PR #505) and is not touched.
//
// The scan is textual on purpose: it looks for the
// constructor call shape `NewNagiosAdapter(` /
// `NewZabbixAdapter(` in every non-test Go source. The
// definitions themselves (`func NewNagiosAdapter()
// *NagiosAdapter`) live in their own files and are the only
// expected hits.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deadAdapterCtors maps the unregistered adapter constructor
// to the file that legitimately defines it.
var deadAdapterCtors = map[string]string{
	"NewNagiosAdapter(": "adapter_nagios.go",
	"NewZabbixAdapter(": "adapter_zabbix.go",
}

// registeredAnchor is a constructor that IS registered in
// production, so the scan is proven to be able to see a
// registration when one exists (a scan that matched nothing
// because it read no files would otherwise pass vacuously).
const registeredAnchor = "NewPrometheusAdapter("

func alertGoSources(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..")
	var files []string
	for _, dir := range []string{"cmd", "internal"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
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

func TestNagiosAndZabbixAdaptersAreNotRegistered(t *testing.T) {
	files := alertGoSources(t)
	// ctor -> list of files that mention the call shape.
	hits := map[string][]string{}
	joined := ""
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoErrorf(t, err, "read %s", f)
		joined += string(b) + "\n"
		for ctor := range deadAdapterCtors {
			if strings.Contains(string(b), ctor) {
				hits[ctor] = append(hits[ctor], filepath.Base(f))
			}
		}
	}

	// Non-vacuous: the anchor proves the scan sees a real
	// registration.
	assert.Contains(t, joined, registeredAnchor,
		"the scan must be able to see a production adapter registration "+
			"(prometheus) — a scan that matches nothing here would pass vacuously")

	for ctor, defFile := range deadAdapterCtors {
		for _, f := range hits[ctor] {
			assert.Equalf(t, defFile, f,
				"%s is referenced outside its own definition file (%s) — "+
					"a production registration or call of an adapter that serve "+
					"never wires. Register it deliberately (a product decision) "+
					"or remove it; until then this guard keeps the gap visible",
				ctor, defFile)
		}
	}
}
