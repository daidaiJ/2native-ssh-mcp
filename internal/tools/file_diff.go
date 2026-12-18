package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"2native-ssh-mcp/internal/config"
	"2native-ssh-mcp/internal/manager"
)

const (
	diffContextLines = 3
	maxDiffCells     = 250000
	previewMaxRunes  = 6000
)

// diffStats are the only parts of a diff that reach the audit log. The diff
// body itself is never logged.
type diffStats struct {
	Sha256  string
	Added   int
	Removed int
}

type diffOp struct {
	kind byte // ' ', '-', '+'
	text string
}

func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

func sha256HexString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func statsForDiff(text string, added, removed int) diffStats {
	return diffStats{Sha256: sha256HexString(text), Added: added, Removed: removed}
}

// buildUnifiedDiff produces a 3-line-context unified diff. Above the LCS cell
// ceiling it degrades to a block-level replacement and reports complete=false
// so the preview can label itself incomplete.
func buildUnifiedDiff(oldText, newText, label string) (string, diffStats, bool) {
	a := splitDiffLines(oldText)
	b := splitDiffLines(newText)
	if int64(len(a)+1)*int64(len(b)+1) > maxDiffCells {
		text := blockDiff(a, b, label)
		return text, statsForDiff(text, len(b), len(a)), false
	}
	ops := lcsOps(a, b)
	added, removed := countDiffOps(ops)
	text := renderUnified(ops, label)
	return text, statsForDiff(text, added, removed), true
}

func lcsOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	stride := m + 1
	dp := make([]int32, (n+1)*stride)
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			switch {
			case a[i] == b[j]:
				dp[i*stride+j] = dp[(i+1)*stride+j+1] + 1
			case dp[(i+1)*stride+j] >= dp[i*stride+j+1]:
				dp[i*stride+j] = dp[(i+1)*stride+j]
			default:
				dp[i*stride+j] = dp[i*stride+j+1]
			}
		}
	}
	ops := make([]diffOp, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, diffOp{' ', a[i]})
			i++
			j++
		case dp[(i+1)*stride+j] >= dp[i*stride+j+1]:
			ops = append(ops, diffOp{'-', a[i]})
			i++
		default:
			ops = append(ops, diffOp{'+', b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{'-', a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{'+', b[j]})
	}
	return ops
}

func countDiffOps(ops []diffOp) (added, removed int) {
	for _, op := range ops {
		switch op.kind {
		case '+':
			added++
		case '-':
			removed++
		}
	}
	return added, removed
}

func renderUnified(ops []diffOp, label string) string {
	var b strings.Builder
	writeDiffHeaders(&b, label)
	ranges := hunkRanges(ops)
	if len(ranges) == 0 {
		b.WriteString("(no line changes)\n")
		return b.String()
	}
	oldBefore, newBefore := positionPrefixes(ops)
	for _, r := range ranges {
		writeHunk(&b, ops[r[0]:r[1]], oldBefore[r[0]], newBefore[r[0]])
	}
	return b.String()
}

func writeDiffHeaders(b *strings.Builder, label string) {
	path := strings.TrimPrefix(label, "/")
	fmt.Fprintf(b, "--- a/%s\n+++ b/%s\n", path, path)
}

func blockDiff(a, b []string, label string) string {
	var out strings.Builder
	writeDiffHeaders(&out, label)
	fmt.Fprintf(&out, "@@ -1,%d +1,%d @@ (preview incomplete: content is too large for an exact diff; block-level replacement shown)\n", len(a), len(b))
	for _, line := range a {
		fmt.Fprintf(&out, "-%s\n", line)
	}
	for _, line := range b {
		fmt.Fprintf(&out, "+%s\n", line)
	}
	return out.String()
}

func positionPrefixes(ops []diffOp) (oldBefore, newBefore []int) {
	oldBefore = make([]int, len(ops)+1)
	newBefore = make([]int, len(ops)+1)
	for i, op := range ops {
		oldBefore[i+1] = oldBefore[i]
		newBefore[i+1] = newBefore[i]
		if op.kind != '+' {
			oldBefore[i+1]++
		}
		if op.kind != '-' {
			newBefore[i+1]++
		}
	}
	return oldBefore, newBefore
}

func hunkRanges(ops []diffOp) [][2]int {
	var ranges [][2]int
	start, end := -1, -1
	for i, op := range ops {
		if op.kind == ' ' {
			continue
		}
		s := max(0, i-diffContextLines)
		e := min(len(ops), i+diffContextLines+1)
		if start < 0 {
			start, end = s, e
			continue
		}
		if s <= end {
			if e > end {
				end = e
			}
			continue
		}
		ranges = append(ranges, [2]int{start, end})
		start, end = s, e
	}
	if start >= 0 {
		ranges = append(ranges, [2]int{start, end})
	}
	return ranges
}

func writeHunk(b *strings.Builder, ops []diffOp, oldBefore, newBefore int) {
	oldCount, newCount := 0, 0
	for _, op := range ops {
		if op.kind != '+' {
			oldCount++
		}
		if op.kind != '-' {
			newCount++
		}
	}
	oldStart, newStart := oldBefore, newBefore
	if oldCount > 0 {
		oldStart++
	}
	if newCount > 0 {
		newStart++
	}
	fmt.Fprintf(b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
	for _, op := range ops {
		fmt.Fprintf(b, "%c%s\n", op.kind, op.text)
	}
}

// truncatePreview caps a preview for the elicitation message and explicitly
// says the preview is incomplete when it clips.
func truncatePreview(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "\n... [preview truncated: the preview is incomplete; it does not show the complete change]"
}

// buildFileEditPreview produces the bounded human preview and optional diff
// statistics for a file-edit action. It reads the current remote file only
// for overwrite/replace previews; failures fall back to content snippets with
// an explicit note that no exact diff could be built.
func buildFileEditPreview(ctx context.Context, m *manager.Manager, cfg *config.SSHConfig, action, connectionName string, args map[string]any) (string, *diffStats) {
	remotePath, _ := args["remotePath"].(string)
	var preview string
	var stats *diffStats
	switch action {
	case "write":
		preview, stats = writeEditPreview(ctx, m, connectionName, remotePath, args)
	case "replace":
		preview, stats = replaceEditPreview(ctx, m, connectionName, remotePath, args)
	default:
		return "", nil
	}
	if cfg != nil && cfg.GetRedactSecrets() && preview != "" {
		redacted := manager.RedactSensitiveOutput(preview)
		if redacted != preview {
			preview = redacted + "\n(preview redacted: secret patterns were masked)"
		}
	}
	return preview, stats
}

func writeEditPreview(ctx context.Context, m *manager.Manager, connectionName, remotePath string, args map[string]any) (string, *diffStats) {
	content, _ := args["content"].(string)
	ifSha, _ := args["ifSha256"].(string)
	if ifSha == "" {
		diff, st, _ := buildUnifiedDiff("", content, remotePath)
		_ = diff
		return truncatePreview("New file content:\n"+content, previewMaxRunes), &st
	}
	current, err := m.ReadRawFileForPreview(ctx, remotePath, connectionName)
	if err != nil {
		return fmt.Sprintf(
			"New content for %s (could not read the current file, so no exact diff could be built: %v):\n%s",
			remotePath, err, truncatePreview(content, previewMaxRunes)), nil
	}
	diff, st, complete := buildUnifiedDiff(current, content, remotePath)
	label := "Unified diff (current file -> new content):\n"
	if !complete {
		label = "Unified diff (block-level only; preview is incomplete):\n"
	}
	return truncatePreview(label+diff, previewMaxRunes), &st
}

func replaceEditPreview(ctx context.Context, m *manager.Manager, connectionName, remotePath string, args map[string]any) (string, *diffStats) {
	oldText, _ := args["oldText"].(string)
	newText, _ := args["newText"].(string)
	snippet := "Replace old:\n" + oldText + "\nWith new:\n" + newText
	current, err := m.ReadRawFileForPreview(ctx, remotePath, connectionName)
	if err != nil {
		return truncatePreview(snippet+"\n(no exact diff: could not read the current file: "+err.Error()+")", previewMaxRunes), nil
	}
	if occurrences := strings.Count(current, oldText); occurrences != 1 {
		return truncatePreview(fmt.Sprintf("%s\n(no exact diff: oldText occurs %d times in the current file; replace requires exactly one)", snippet, occurrences), previewMaxRunes), nil
	}
	after := strings.Replace(current, oldText, newText, 1)
	diff, st, complete := buildUnifiedDiff(current, after, remotePath)
	label := "Unified diff (current file -> after replace):\n"
	if !complete {
		label = "Unified diff (block-level only; preview is incomplete):\n"
	}
	return truncatePreview(label+diff, previewMaxRunes), &st
}
