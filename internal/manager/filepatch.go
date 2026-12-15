package manager

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// unifiedHunkHeader matches @@ -oldStart[,oldCount] +newStart[,newCount] @@.
var unifiedHunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

type patchHunk struct {
	oldStart int
	oldCount int
	newStart int
	newCount int
	oldLines []string
	newLines []string
}

// applyUnifiedPatch applies a single-file unified diff to src using exact
// line matching (no fuzzy context). Hunk offset drift caused by earlier
// hunks is tracked, but every context/removal line must match byte-for-byte;
// a mismatch returns FILE_CONFLICT. Malformed or multi-file patches are
// rejected before touching the content.
func applyUnifiedPatch(src []byte, patch string) ([]byte, error) {
	hunks, err := parseUnifiedPatch(patch)
	if err != nil {
		return nil, err
	}
	lines := splitLinesKeepEnds(string(src))
	delta := 0
	for i, h := range hunks {
		idx := h.oldStart - 1 + delta
		if h.oldCount == 0 {
			idx = h.oldStart + delta
		}
		if idx < 0 || idx > len(lines) || idx+h.oldCount > len(lines) {
			return nil, newToolError(CodeFileConflict,
				fmt.Sprintf("patch hunk %d is out of range for this file (line %d, count %d, file has %d lines)", i+1, h.oldStart, h.oldCount, len(lines)), false)
		}
		for j, want := range h.oldLines {
			if lines[idx+j] != want {
				return nil, newToolError(CodeFileConflict,
					fmt.Sprintf("patch hunk %d context does not match at file line %d: expected %q, found %q (re-read the file and regenerate the patch)", i+1, idx+j+1, truncateForError(want), truncateForError(lines[idx+j])), false)
			}
		}
		next := make([]string, 0, len(lines)-h.oldCount+len(h.newLines))
		next = append(next, lines[:idx]...)
		next = append(next, h.newLines...)
		next = append(next, lines[idx+h.oldCount:]...)
		lines = next
		delta += len(h.newLines) - len(h.oldLines)
	}
	return []byte(strings.Join(lines, "")), nil
}

func truncateForError(s string) string {
	s = strings.TrimSuffix(s, "\n")
	if len(s) > 80 {
		return s[:80] + "..."
	}
	return s
}

type patchParser struct {
	hunks      []patchHunk
	cur        *patchHunk
	seenHunk   bool
	prevHasOld bool
	prevHasNew bool
}

func (p *patchParser) flush() error {
	if p.cur == nil {
		return nil
	}
	if len(p.cur.oldLines) != p.cur.oldCount || len(p.cur.newLines) != p.cur.newCount {
		return newToolError(CodeCommandValidationFailed,
			fmt.Sprintf("malformed patch hunk: header declares -%d,%d +%d,%d but body has %d old/%d new lines",
				p.cur.oldStart, p.cur.oldCount, p.cur.newStart, p.cur.newCount, len(p.cur.oldLines), len(p.cur.newLines)), false)
	}
	p.hunks = append(p.hunks, *p.cur)
	p.cur = nil
	return nil
}

func (p *patchParser) startHunk(line string, lineNo int) error {
	if err := p.flush(); err != nil {
		return err
	}
	m := unifiedHunkHeader.FindStringSubmatch(line)
	if m == nil {
		return newToolError(CodeCommandValidationFailed,
			fmt.Sprintf("malformed patch hunk header on patch line %d: %q", lineNo, line), false)
	}
	p.cur = parseHunkHeader(m)
	p.seenHunk = true
	p.prevHasOld, p.prevHasNew = false, false
	return nil
}

func isPatchFileHeader(line string) bool {
	return strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") ||
		strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "index ")
}

func (p *patchParser) feed(line string, lineNo int) error {
	if strings.HasPrefix(line, "@@ ") {
		return p.startHunk(line, lineNo)
	}
	if isPatchFileHeader(line) {
		if p.seenHunk {
			return newToolError(CodeCommandValidationFailed,
				"file-edit accepts a single-file patch only; multiple file headers or trailing headers are not supported", false)
		}
		return nil
	}
	if !p.seenHunk || p.cur == nil {
		return nil
	}
	return p.bodyLine(line, lineNo)
}

func (p *patchParser) bodyLine(line string, lineNo int) error {
	if line == "" {
		return nil
	}
	if strings.HasPrefix(line, `\ No newline at end of file`) {
		if p.prevHasOld && len(p.cur.oldLines) > 0 {
			p.cur.oldLines[len(p.cur.oldLines)-1] = strings.TrimSuffix(p.cur.oldLines[len(p.cur.oldLines)-1], "\n")
		}
		if p.prevHasNew && len(p.cur.newLines) > 0 {
			p.cur.newLines[len(p.cur.newLines)-1] = strings.TrimSuffix(p.cur.newLines[len(p.cur.newLines)-1], "\n")
		}
		p.prevHasOld, p.prevHasNew = false, false
		return nil
	}
	prefix, text := line[0], line[1:]
	entry := text + "\n"
	switch prefix {
	case ' ':
		p.cur.oldLines = append(p.cur.oldLines, entry)
		p.cur.newLines = append(p.cur.newLines, entry)
		p.prevHasOld, p.prevHasNew = true, true
	case '-':
		p.cur.oldLines = append(p.cur.oldLines, entry)
		p.prevHasOld, p.prevHasNew = true, false
	case '+':
		p.cur.newLines = append(p.cur.newLines, entry)
		p.prevHasOld, p.prevHasNew = false, true
	default:
		return newToolError(CodeCommandValidationFailed,
			fmt.Sprintf("malformed patch line %d (expected ' ', '+', '-' or '\\'): %q", lineNo, line), false)
	}
	return nil
}

func parseUnifiedPatch(patch string) ([]patchHunk, error) {
	if strings.TrimSpace(patch) == "" {
		return nil, newToolError(CodeCommandValidationFailed, "patch must be a non-empty unified diff", false)
	}
	rawLines := strings.Split(strings.ReplaceAll(patch, "\r\n", "\n"), "\n")
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}
	var p patchParser
	for lineNo, line := range rawLines {
		if err := p.feed(line, lineNo+1); err != nil {
			return nil, err
		}
	}
	if err := p.flush(); err != nil {
		return nil, err
	}
	if len(p.hunks) == 0 {
		return nil, newToolError(CodeCommandValidationFailed, "patch contains no @@ hunks", false)
	}
	return p.hunks, nil
}

func parseHunkHeader(m []string) *patchHunk {
	oldStart, _ := strconv.Atoi(m[1])
	oldCount := 1
	if m[2] != "" {
		oldCount, _ = strconv.Atoi(m[2])
	}
	newStart, _ := strconv.Atoi(m[3])
	newCount := 1
	if m[4] != "" {
		newCount, _ = strconv.Atoi(m[4])
	}
	return &patchHunk{oldStart: oldStart, oldCount: oldCount, newStart: newStart, newCount: newCount}
}

// splitLinesKeepEnds splits s into lines that retain their trailing "\n".
// The final line without a newline stays without one.
func splitLinesKeepEnds(s string) []string {
	if s == "" {
		return nil
	}
	var lines []string
	for len(s) > 0 {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			lines = append(lines, s)
			break
		}
		lines = append(lines, s[:i+1])
		s = s[i+1:]
	}
	return lines
}
