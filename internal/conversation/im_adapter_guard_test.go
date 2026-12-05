package conversation_test

// im_adapter_guard_test.go — IMAdapter's
// BroadcastToChannel and SendCardToChannel are exported
// but have ZERO production callers. The production
// conversation path uses HandleIMMessage and the session
// lifecycle; nothing broadcasts a message or card to a
// channel proactively.
//
// Why this guard exists: an exported push method that no
// production code calls reads as "the platform can
// broadcast to a channel" to a reader. It cannot — the
// methods compile and are tested but never run in serve.
// This guard pins that state so it cannot silently
// revive: the moment a production caller appears, the
// guard goes red and the method is either real (keep,
// update this guard's claim) or removed.
//
// Wiring proactive broadcast/card delivery is a product
// decision and is NOT done here.
//
// The scan is textual on purpose: it looks for the
// dot-prefixed call shape in every non-test Go source.
// The definitions (`func (a *IMAdapter)
// BroadcastToChannel(...)`) carry no leading dot, so they
// are not callers. Test files are excluded because a
// test caller is exactly what we expect.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deadIMAdapterMethods are the exported, caller-less
// methods this guard polices.
var deadIMAdapterMethods = []string{
	".BroadcastToChannel(", ".SendCardToChannel(",
}

// usedIMAdapterAnchor is a sibling method that IS called
// in production, so the scan is proven to be able to see
// a call when one exists.
const usedIMAdapterAnchor = ".CloseSession("

func conversationGoSources(t *testing.T) []string {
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

func TestIMAdapterBroadcastAndSendCardHaveNoProductionCaller(t *testing.T) {
	files := conversationGoSources(t)
	contents := make([]string, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoErrorf(t, err, "read %s", f)
		contents = append(contents, string(b))
	}
	joined := strings.Join(contents, "\n")

	// Non-vacuous: the anchor proves the scan sees a real
	// IMAdapter call.
	assert.Contains(t, joined, usedIMAdapterAnchor,
		"the scan must be able to see a production call of the used "+
			"sibling CloseSession — a scan that matches nothing here "+
			"would pass vacuously")

	for _, method := range deadIMAdapterMethods {
		assert.NotContains(t, joined, method,
			"%s is exported but has no production caller — the platform "+
				"does not proactively broadcast to a channel. Wire it (a "+
				"real caller) or remove it; until then this guard keeps "+
				"the gap visible", method)
	}
}
