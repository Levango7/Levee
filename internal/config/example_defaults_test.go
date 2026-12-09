// config.example.yaml tells operators two things that used to drift without
// any test noticing: that it mirrors Config key-for-key (the file's own header
// and docs/deployment.md §4 both say so), and that each `默认: X` comment
// matches the default the binary actually registers. When #528 moved lock.ttl
// from 1h to 5m the sample kept saying 1h, and the whole tracing section was
// missing (95 leaf keys against the struct's 98) — both found by a one-off
// audit script, not by CI. This file is the gate that audit wished existed.
//
// It lives in package config (not config_test) so it can drive setDefaults
// directly: going through Load("") would also read the developer's own
// ~/.levee/config.yaml and LEVEE_* environment, and the gate must compare the
// sample against the *built-in* defaults, not against this machine.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"
)

var exampleSamplePath = filepath.Join("..", "..", "config.example.yaml")

// structLeafPaths flattens Config into dotted leaf paths using the
// mapstructure tags — the same keys viper reads. Structs recurse; everything
// else (including time.Duration, slices and maps) is a leaf, because that is
// how the sample file writes them.
func structLeafPaths() map[string]bool {
	out := map[string]bool{}
	walkConfigStruct(reflect.TypeOf(Config{}), "", out)
	return out
}

func walkConfigStruct(typ reflect.Type, prefix string, out map[string]bool) {
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		tag := field.Tag.Get("mapstructure")
		if tag == "" || tag == "-" {
			continue
		}
		name := strings.Split(tag, ",")[0]
		if name == "" {
			continue
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		typ := field.Type
		if typ.Kind() == reflect.Struct {
			walkConfigStruct(typ, path, out)
			continue
		}
		out[path] = true
	}
}

type sampleLeaf struct {
	path    string
	comment string
}

// sampleLeaves flattens the sample YAML the same way. An empty mapping
// (`role_map: {}`) is a leaf, not a section — otherwise the empty-map keys the
// struct declares would read as "missing from the sample".
func sampleLeaves(t *testing.T) []sampleLeaf {
	t.Helper()
	raw, err := os.ReadFile(exampleSamplePath)
	if err != nil {
		t.Fatalf("read %s: %v", exampleSamplePath, err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse %s: %v", exampleSamplePath, err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		t.Fatalf("%s: empty YAML document", exampleSamplePath)
	}
	var leaves []sampleLeaf
	walkSampleNode(doc.Content[0], "", &leaves)
	return leaves
}

func walkSampleNode(node *yaml.Node, prefix string, out *[]sampleLeaf) {
	if node.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		path := key.Value
		if prefix != "" {
			path = prefix + "." + key.Value
		}
		if value.Kind == yaml.MappingNode && len(value.Content) > 0 {
			walkSampleNode(value, path, out)
			continue
		}
		*out = append(*out, sampleLeaf{path: path, comment: sampleComments(key, value)})
	}
}

func sampleComments(key, value *yaml.Node) string {
	return strings.Join([]string{
		key.HeadComment, key.LineComment, key.FootComment,
		value.HeadComment, value.LineComment, value.FootComment,
	}, "\n")
}

func TestExampleSampleKeysMatchConfigStruct(t *testing.T) {
	want := structLeafPaths()
	leaves := sampleLeaves(t)
	// Airbag: a parser that silently stopped walking would make every
	// assertion below vacuous. The struct currently has 98 leaves.
	if len(want) < 90 || len(leaves) < 90 {
		t.Fatalf("suspiciously few keys: struct=%d sample=%d — the walkers are broken, not the sample", len(want), len(leaves))
	}

	got := map[string]bool{}
	for _, leaf := range leaves {
		got[leaf.path] = true
	}
	for path := range want {
		if !got[path] {
			t.Errorf("%s exists in Config but not in config.example.yaml — the sample claims to mirror config.go", path)
		}
	}
	for path := range got {
		if !want[path] {
			t.Errorf("%s appears in config.example.yaml but has no Config field — a knob the binary never reads", path)
		}
	}
}

func TestExampleSampleDefaultCommentsMatchRegisteredDefaults(t *testing.T) {
	v := viper.New()
	setDefaults(v)

	checked := 0
	for _, leaf := range sampleLeaves(t) {
		claim, ok := declaredDefault(leaf.comment)
		if !ok {
			continue
		}
		// Keys without a registered viper default are deliberately skipped:
		// their "default" is decided by a consumer (log.level falls back to
		// the server.log_* aliases, diagnosis.topology.timeout to 10s), and
		// comparing those against v.Get would invent a mismatch.
		if !v.IsSet(leaf.path) {
			continue
		}
		actual := normalizeDefaultValue(v.Get(leaf.path))
		if claim != actual {
			t.Errorf("%s: sample comment declares default %q, but setDefaults registers %q", leaf.path, claim, actual)
		}
		checked++
	}
	// The sample currently carries ~60 comparable claims; a much smaller
	// number means the comment parser broke and the gate stopped proving
	// anything.
	if checked < 40 {
		t.Fatalf("only %d default claims were compared — the comment parser is broken, not the sample", checked)
	}
}

// declaredDefault reads the first `默认:` / `默认：` claim out of a comment
// block. Prose after the value is cut off: the sample writes things like
// `默认: 0（30s` and `默认: ~/.levee/data；显式置空会校验失败。`.
func declaredDefault(comment string) (string, bool) {
	// Only the line that carries the marker: HeadComment covers every comment
	// line above the key, and joining the block would glue the next section's
	// `# ----` separator onto the value.
	for _, line := range strings.Split(comment, "\n") {
		for _, marker := range []string{"默认:", "默认："} {
			idx := strings.Index(line, marker)
			if idx < 0 {
				continue
			}
			rest := strings.TrimSpace(line[idx+len(marker):])
			if cut := strings.IndexAny(rest, " \t（(；;，,"); cut >= 0 {
				rest = rest[:cut]
			}
			rest = strings.TrimSpace(rest)
			switch rest {
			case `""`, "''":
				return "", true
			case "{}":
				return "map[]", true
			case "[]":
				return "[]", true
			}
			return rest, true
		}
	}
	return "", false
}

// normalizeDefaultValue renders a viper default the way the sample writes it:
// empty collections become the same tokens declaredDefault produces.
func normalizeDefaultValue(value any) string {
	if value == nil {
		return ""
	}
	switch v := value.(type) {
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	}
	return fmt.Sprint(value)
}
