// Package skills embeds the two companion SKILL.md files and implements the
// install-skill CLI that copies them into an existing MCP client directory.
package skills

import (
	"embed"
	"fmt"
	"strings"
)

//go:embed 2native-ssh-mcp-agent/SKILL.md 2native-ssh-mcp-helper/SKILL.md
var embedded embed.FS

// ManagedMarkerPrefix identifies files owned by this tool. Files without it
// are treated as user content and never overwritten or removed.
const ManagedMarkerPrefix = "<!-- managed-by: 2native-ssh-mcp"

// Skill is one embedded SKILL.md document.
type Skill struct {
	Name        string
	File        string
	Description string
	Content     string
}

var skillSpecs = []struct {
	name string
	file string
}{
	{name: "2native-ssh-mcp-agent", file: "2native-ssh-mcp-agent/SKILL.md"},
	{name: "2native-ssh-mcp-helper", file: "2native-ssh-mcp-helper/SKILL.md"},
}

// All returns the embedded skills after validating their frontmatter.
func All() ([]Skill, error) {
	out := make([]Skill, 0, len(skillSpecs))
	for _, spec := range skillSpecs {
		data, err := embedded.ReadFile(spec.file)
		if err != nil {
			return nil, err
		}
		content := string(data)
		meta, err := parseFrontmatter(content)
		if err != nil {
			return nil, fmt.Errorf("embedded skill %s: %w", spec.name, err)
		}
		if meta["name"] != spec.name {
			return nil, fmt.Errorf("embedded skill %s: frontmatter name %q does not match", spec.name, meta["name"])
		}
		if strings.TrimSpace(meta["description"]) == "" {
			return nil, fmt.Errorf("embedded skill %s: frontmatter description is missing", spec.name)
		}
		if !IsManagedBy(content, spec.name) {
			return nil, fmt.Errorf("embedded skill %s: ownership marker missing", spec.name)
		}
		out = append(out, Skill{Name: spec.name, File: spec.file, Description: meta["description"], Content: content})
	}
	return out, nil
}

// ManagedMarker returns the ownership marker line for a skill.
func ManagedMarker(skillName string) string {
	return ManagedMarkerPrefix + " skill=" + skillName + " -->"
}

// IsManagedBy reports whether content carries this tool's ownership marker
// for skillName (a marker naming a different skill is not ours).
func IsManagedBy(content, skillName string) bool {
	if !strings.Contains(content, ManagedMarkerPrefix) {
		return false
	}
	if idx := strings.Index(content, "skill="); idx >= 0 {
		rest := content[idx+len("skill="):]
		if end := strings.IndexAny(rest, " \t\r\n"); end >= 0 {
			rest = rest[:end]
		}
		if rest != skillName {
			return false
		}
	}
	return true
}

// parseFrontmatter reads the simple YAML frontmatter used by SKILL.md: a
// leading --- block with name and description (plain or folded >- scalar).
func parseFrontmatter(content string) (map[string]string, error) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return nil, fmt.Errorf("missing opening frontmatter delimiter")
	}
	rest := normalized[len("---\n"):]
	end := strings.Index(rest, "\n---\n")
	if end < 0 {
		return nil, fmt.Errorf("missing closing frontmatter delimiter")
	}
	block := rest[:end]
	meta := map[string]string{}
	lines := strings.Split(block, "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			continue
		}
		colon := strings.Index(line, ":")
		if colon <= 0 {
			return nil, fmt.Errorf("malformed frontmatter line %q", line)
		}
		key := strings.TrimSpace(line[:colon])
		value := strings.TrimSpace(line[colon+1:])
		if value == ">-" || value == ">" || value == "|" || value == "|-" {
			var parts []string
			for i+1 < len(lines) && (strings.HasPrefix(lines[i+1], " ") || strings.HasPrefix(lines[i+1], "\t")) {
				i++
				if p := strings.TrimSpace(lines[i]); p != "" {
					parts = append(parts, p)
				}
			}
			if value == "|" || value == "|-" {
				value = strings.Join(parts, "\n")
			} else {
				value = strings.Join(parts, " ")
			}
		}
		meta[key] = value
	}
	return meta, nil
}
