package skills

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// InstallOptions configures one install-skill invocation.
type InstallOptions struct {
	HomeDir string
	Target  string // claude | codex | agents | all
	Status  bool
	Remove  bool
	Out     io.Writer
}

type targetSpec struct {
	name string
	dir  string
}

func targetSpecs(target string) ([]targetSpec, error) {
	all := []targetSpec{
		{name: "claude", dir: ".claude"},
		{name: "codex", dir: ".codex"},
		{name: "agents", dir: ".agents"},
	}
	switch strings.ToLower(strings.TrimSpace(target)) {
	case "", "all":
		return all, nil
	case "claude", "codex", "agents":
		for _, spec := range all {
			if spec.name == strings.ToLower(strings.TrimSpace(target)) {
				return []targetSpec{spec}, nil
			}
		}
	}
	return nil, fmt.Errorf("invalid --target %q: must be claude, codex, agents, or all", target)
}

// Run installs, reports, or removes the embedded skills. Only client root
// directories that already exist are touched; roots are never created.
func Run(opts InstallOptions) error {
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.Status && opts.Remove {
		return errors.New("--status and --remove are mutually exclusive")
	}
	home := opts.HomeDir
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		home = h
	}
	specs, err := targetSpecs(opts.Target)
	if err != nil {
		return err
	}
	embedded, err := All()
	if err != nil {
		return err
	}
	for _, spec := range specs {
		root := filepath.Join(home, spec.dir)
		if state, ok := checkRoot(root); !ok {
			for _, skill := range embedded {
				fmt.Fprintf(opts.Out, "%s %s: unavailable (%s)\n", spec.name, skill.Name, state)
			}
			continue
		}
		for _, skill := range embedded {
			if err := processSkill(opts, spec, root, skill); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkRoot verifies the client root exists and is a real directory (not a
// symlink); it never creates it.
func checkRoot(root string) (string, bool) {
	info, err := os.Lstat(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Sprintf("root does not exist: %s", root), false
		}
		return fmt.Sprintf("cannot inspect root %s: %v", root, err), false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Sprintf("root is a symlink, refusing to follow: %s", root), false
	}
	if !info.IsDir() {
		return fmt.Sprintf("root is not a directory: %s", root), false
	}
	return "", true
}

type chainState struct {
	filePath  string
	exists    bool
	missingAt int // index into pathParts; 3 means complete
	conflict  string
	parts     []string
}

func inspectChain(root, skillName string) chainState {
	parts := []string{"skills", skillName, "SKILL.md"}
	state := chainState{filePath: filepath.Join(root, parts[0], parts[1], parts[2]), missingAt: len(parts), parts: parts}
	cur := root
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				state.missingAt = i
				return state
			}
			state.conflict = fmt.Sprintf("cannot inspect %s: %v", cur, err)
			return state
		}
		if info.Mode()&os.ModeSymlink != 0 {
			state.conflict = fmt.Sprintf("symlink not allowed at %s", cur)
			return state
		}
		isLast := i == len(parts)-1
		if isLast {
			if !info.Mode().IsRegular() {
				state.conflict = fmt.Sprintf("not a regular file: %s", cur)
				return state
			}
			state.exists = true
			state.missingAt = len(parts)
			return state
		}
		if !info.IsDir() {
			state.conflict = fmt.Sprintf("not a directory: %s", cur)
			return state
		}
	}
	return state
}

func processSkill(opts InstallOptions, spec targetSpec, root string, skill Skill) error {
	state := inspectChain(root, skill.Name)
	label := fmt.Sprintf("%s %s", spec.name, skill.Name)
	if state.conflict != "" {
		fmt.Fprintf(opts.Out, "%s: conflict (%s)\n", label, state.conflict)
		return nil
	}
	switch {
	case opts.Status:
		return reportStatus(opts.Out, label, state, skill)
	case opts.Remove:
		return removeSkill(opts.Out, label, state, skill)
	default:
		return installSkill(opts.Out, label, root, state, skill)
	}
}

func reportStatus(out io.Writer, label string, state chainState, skill Skill) error {
	if !state.exists {
		fmt.Fprintf(out, "%s: not-installed (%s)\n", label, state.filePath)
		return nil
	}
	content, err := os.ReadFile(state.filePath)
	if err != nil {
		fmt.Fprintf(out, "%s: conflict (cannot read %s: %v)\n", label, state.filePath, err)
		return nil
	}
	status := classifyContent(string(content), skill)
	fmt.Fprintf(out, "%s: %s (%s)\n", label, status, state.filePath)
	return nil
}

func classifyContent(content string, skill Skill) string {
	switch {
	case content == skill.Content:
		return "up-to-date"
	case IsManagedBy(content, skill.Name):
		return "stale"
	default:
		return "conflict"
	}
}

func removeSkill(out io.Writer, label string, state chainState, skill Skill) error {
	if !state.exists {
		fmt.Fprintf(out, "%s: not-installed (%s)\n", label, state.filePath)
		return nil
	}
	content, err := os.ReadFile(state.filePath)
	if err != nil {
		return err
	}
	if !IsManagedBy(string(content), skill.Name) {
		fmt.Fprintf(out, "%s: conflict (not managed by 2native-ssh-mcp; left untouched: %s)\n", label, state.filePath)
		return nil
	}
	if err := os.Remove(state.filePath); err != nil {
		return err
	}
	// Remove the skill directory and the skills parent if now empty (best
	// effort; never touches a directory with other files).
	_ = os.Remove(filepath.Dir(state.filePath))
	_ = os.Remove(filepath.Dir(filepath.Dir(state.filePath)))
	fmt.Fprintf(out, "%s: removed (%s)\n", label, state.filePath)
	return nil
}

func installSkill(out io.Writer, label, root string, state chainState, skill Skill) error {
	if state.exists {
		content, err := os.ReadFile(state.filePath)
		if err != nil {
			return err
		}
		status := classifyContent(string(content), skill)
		switch status {
		case "up-to-date":
			fmt.Fprintf(out, "%s: up-to-date (%s)\n", label, state.filePath)
			return nil
		case "conflict":
			fmt.Fprintf(out, "%s: conflict (existing file is not managed by 2native-ssh-mcp; not overwritten: %s)\n", label, state.filePath)
			return nil
		}
	}
	dir, err := ensureSkillDirs(root, state)
	if err != nil {
		return err
	}
	if err := writeAtomic(dir, state.filePath, []byte(skill.Content)); err != nil {
		return err
	}
	if state.exists {
		fmt.Fprintf(out, "%s: updated stale -> current (%s)\n", label, state.filePath)
	} else {
		fmt.Fprintf(out, "%s: installed (%s)\n", label, state.filePath)
	}
	return nil
}

func ensureSkillDirs(root string, state chainState) (string, error) {
	if state.missingAt >= 2 {
		// The skill directory itself exists (only SKILL.md is missing).
		return filepath.Dir(state.filePath), nil
	}
	cur := root
	for i := 0; i < 2; i++ {
		cur = filepath.Join(cur, state.parts[i])
		info, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			if mkErr := os.Mkdir(cur, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return "", mkErr
			}
			info, err = os.Lstat(cur)
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("unsafe directory component: %s", cur)
		}
	}
	return filepath.Join(root, state.parts[0], state.parts[1]), nil
}

func writeAtomic(dir, path string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".SKILL.md.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	_ = tmp.Sync()
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		if runtime.GOOS == "windows" {
			if rmErr := os.Remove(path); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
				if retryErr := os.Rename(tmpName, path); retryErr == nil {
					cleanup = false
					return nil
				}
			}
		}
		return err
	}
	cleanup = false
	return nil
}
