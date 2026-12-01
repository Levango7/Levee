package main

// codescale.go renders the code-size census that both README.md and
// docs/product-positioning.md state.
//
// Why it is generated rather than written by hand: the numbers drift on every
// commit that touches internal/, and a hand-written count is wrong from the
// moment the next commit lands. It had already drifted twice — README claimed
// 96,358 / 15.8% while product-positioning.md claimed "about three times
// that", on the same tree, in documents that are supposed to be the single
// reference for the product's shape. A generated block cannot drift and
// cannot disagree with itself: both documents embed the SAME body, rendered
// by one function from one measurement.
//
// The measurement is deliberately narrow, and the numbers say so:
//   - Go source only (.go), under internal/, excluding _test.go files.
//   - RECURSIVE, because several packages hold real sub-packages
//     (channel/ssh, channel/winrm, diagnosis/topology, executor/sqlguard,
//     grpc/pb, itsm/jira, notify/chatopsbridge, recommend/feedback) and
//     counting only the packages' own files would leave a fifth of the tree
//     uncounted.
//   - Physical lines, blank ones included. That is the count the previous
//     hand-written figure used (measured against this tree at commit
//     378f186: 96,125 recursive physical lines against the 96,358 the
//     README claimed, and 15,211 against the 15,256 it claimed for the
//     orchestration packages — the same 15.8% share). Counting blank lines
//     away would silently switch metrics and make the new numbers
//     incomparable with the old ones.
//   - The orchestration package set is named here, not inferred: whether a
//     package counts as "orchestration" is a product-structure judgement, and
//     a judgement belongs in one readable list rather than in a heuristic that
//     nobody can audit.

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// orchestrationPackages are the packages that make up the change-orchestration
// subsystem — the part of internal/ whose job is to turn a declared change
// into an approved, batched, verified, reversible execution.
//
// It is the same list the README and the positioning document name. If the
// set changes, this list is the single place to change it, and the rendered
// block follows.
var orchestrationPackages = []string{
	"batch",
	"cluster",
	"dispatch",
	"dsl",
	"engine",
	"executor",
	"plan",
	"wiring",
}

// codeScale is the measured shape of the tree.
type codeScale struct {
	// Orchestration is the non-blank, non-test Go line count across the
	// orchestration packages.
	Orchestration int
	// Internal is the non-blank, non-test Go line count across all of
	// internal/.
	Internal int
	// Packages is how many packages were counted, so the rendered text can
	// say "N packages" without the reader having to count them.
	Packages int
}

// share is the orchestration share of internal/, as a percentage with one
// decimal. It is 0 when there is nothing to divide by, and the renderer says
// so rather than printing a division by zero.
func (c codeScale) share() float64 {
	if c.Internal == 0 {
		return 0
	}
	return float64(c.Orchestration) / float64(c.Internal) * 100
}

// renderCodeScale renders the code-size census.
func renderCodeScale(root string) string {
	scale, err := measureCodeScale(root)
	if err != nil {
		// A census that cannot be measured must not be rendered as a
		// plausible-looking number. Failing loudly beats printing a stale
		// figure that nobody can trace.
		fail("measure code scale: %v", err)
	}

	var b strings.Builder
	b.WriteString("<!-- 本块由 internal/docgen 实测 internal/ 下的 Go 源码生成，请勿手工编辑。 -->\n")
	b.WriteString("<!-- 口径：internal/ 下全部 .go 文件（含子包），排除 _test.go，物理行含空行。 -->\n")
	b.WriteString("<!-- 刷新：go run ./internal/docgen -->\n")
	fmt.Fprintf(&b, "与编排直接相关的包（%s）共 **%d** 行非测试代码，\n",
		strings.Join(orchestrationPackages, " / "), scale.Orchestration)
	fmt.Fprintf(&b, "`internal/` 非测试代码合计 **%d** 行 —— 编排占 **%.1f%%**。\n",
		scale.Internal, scale.share())
	return b.String()
}

// blockBody returns the text between the BEGIN and END markers of the named
// managed block.
//
// It is the read-only counterpart of replaceBlockMarked: it says what a
// document currently carries, without touching it.
func blockBody(doc string, name string) (string, error) {
	begin := fmt.Sprintf(beginFmt, name)
	end := fmt.Sprintf(endFmt, name)

	i := strings.Index(doc, begin)
	if i < 0 {
		return "", fmt.Errorf("missing %s marker", begin)
	}
	j := strings.Index(doc[i:], end)
	if j < 0 {
		return "", fmt.Errorf("missing %s marker after %s", end, begin)
	}
	j += i
	return doc[i+len(begin) : j], nil
}

// measureCodeScale counts non-blank, non-test Go lines under internal/ and
// the orchestration subset.
//
// It walks the tree rather than trusting a checked-in count, and it refuses
// to return a partial answer: a package that exists but cannot be read is an
// error, not a smaller number.
func measureCodeScale(root string) (codeScale, error) {
	var scale codeScale

	internalDir := filepath.Join(root, "internal")
	entries, err := os.ReadDir(internalDir)
	if err != nil {
		return codeScale{}, fmt.Errorf("read internal/: %w", err)
	}

	orchestration := make(map[string]bool, len(orchestrationPackages))
	for _, p := range orchestrationPackages {
		orchestration[p] = true
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pkg := entry.Name()
		lines, err := countGoLines(filepath.Join(internalDir, pkg))
		if err != nil {
			return codeScale{}, fmt.Errorf("count %s: %w", pkg, err)
		}
		scale.Internal += lines
		scale.Packages++
		if orchestration[pkg] {
			scale.Orchestration += lines
		}
	}

	return scale, nil
}

// countGoLines counts the lines of every non-test .go file in dir and
// its subdirectories.
//
// The recursion is not optional: internal/channel/ssh, internal/diagnosis/
// topology and their siblings are separate packages whose code belongs to
// the tree, and a count that skipped them would understate the tree by
// roughly a fifth.
func countGoLines(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}

	names := make([]string, 0, len(entries))
	dirs := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	total := 0
	for _, name := range names {
		n, err := countLines(filepath.Join(dir, name))
		if err != nil {
			return 0, err
		}
		total += n
	}
	for _, sub := range dirs {
		n, err := countGoLines(filepath.Join(dir, sub))
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// countLines counts the physical lines of one file, blank ones included.
//
// A file that ends without a trailing newline still contributes its last
// line: bufio.Scanner yields it, and a Go file that does not end in a newline
// is still a file with that line in it. A file ending in a newline does NOT
// contribute an extra empty line, which is what makes this count agree with
// the file's line count as an editor displays it.
func countLines(path string) (int, error) {
	f, err := os.Open(path) // #nosec G304 -- path is built from the repository root and a directory name read from that tree
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	count := 0
	for scanner.Scan() {
		count++
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	return count, nil
}
