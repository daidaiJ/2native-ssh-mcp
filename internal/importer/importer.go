package importer

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"2native-ssh-mcp/internal/config"
	"2native-ssh-mcp/internal/sshconfig"
)

// Conflict handling modes for existing connection names/aliases.
const (
	ConflictSkip      = "skip"
	ConflictOverwrite = "overwrite"
	ConflictRename    = "rename"

	actionAdd       = "add"
	actionOverwrite = "overwrite"
	actionRename    = "rename"
	actionSkip      = "skip"
)

// Options configures one import-ssh-config invocation.
type Options struct {
	SSHConfigFile string
	ConfigFile    string
	Hosts         []string
	Write         bool
	Conflict      string
	Out           io.Writer
}

// Plan is the resolved import decision for one SSH config host alias.
type Plan struct {
	Alias          string
	FinalName      string
	Action         string
	ExistingName   string
	Host           string
	Port           int
	User           string
	PrivateKey     string
	Identities     []string
	IdentitiesOnly bool
	Via            string
	Hops           []sshconfig.Hop
	Notes          []string
	SkipReason     string
	Config         *config.SSHConfig
}

// Run executes the import preview or write. It returns an error for invalid
// inputs or an invalid target config (with a pasteable JSON snippet).
func Run(opts Options) error {
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	conflict, err := normalizeConflict(opts.Conflict)
	if err != nil {
		return err
	}
	if opts.Write && strings.TrimSpace(opts.ConfigFile) == "" {
		return errors.New("--config-file is required with --write")
	}
	sshPath, entries, err := loadSSHConfigEntries(opts.SSHConfigFile)
	if err != nil {
		return err
	}
	selected := filterHosts(entries, opts.Hosts)
	existing := loadExisting(opts.ConfigFile)
	plans, err := buildPlans(selected, existing, conflict)
	if err != nil {
		return err
	}
	if existing.invalidErr != nil {
		snippet := plannedSnippet(plans)
		return fmt.Errorf("config file %s is not valid JSON (%v); refusing to write. Importable JSON snippet:\n%s",
			opts.ConfigFile, existing.invalidErr, snippet)
	}
	printPreview(opts.Out, sshPath, opts.ConfigFile, plans)
	if len(selected) == 0 || !opts.Write {
		if !opts.Write {
			fmt.Fprintln(opts.Out, "Preview only: no files were written.")
		}
		return nil
	}
	skipped, active := countPlanOutcomes(plans)
	if active == 0 {
		fmt.Fprintf(opts.Out, "Nothing written: all %d host(s) were skipped.\n", skipped)
		return nil
	}
	return writeImportedConfig(opts, existing, plans, active, skipped)
}

func normalizeConflict(raw string) (string, error) {
	conflict := strings.ToLower(strings.TrimSpace(raw))
	if conflict == "" {
		return ConflictSkip, nil
	}
	switch conflict {
	case ConflictSkip, ConflictOverwrite, ConflictRename:
		return conflict, nil
	default:
		return "", fmt.Errorf("invalid --conflict %q: must be skip, overwrite, or rename", raw)
	}
}

func loadSSHConfigEntries(sshPath string) (string, []sshconfig.HostEntry, error) {
	if sshPath == "" {
		p, err := sshconfig.DefaultPath()
		if err != nil {
			return "", nil, err
		}
		sshPath = p
	}
	if _, err := os.Stat(sshPath); err != nil {
		return "", nil, fmt.Errorf("SSH config file %s: %w", sshPath, err)
	}
	entries, err := sshconfig.ListHosts(sshPath)
	if err != nil {
		return "", nil, err
	}
	return sshPath, entries, nil
}

func countPlanOutcomes(plans []*Plan) (skipped, active int) {
	for _, p := range plans {
		if p.SkipReason != "" {
			skipped++
		} else {
			active++
		}
	}
	return skipped, active
}

func writeImportedConfig(opts Options, existing *existingConfig, plans []*Plan, active, skipped int) error {
	data, err := mergeAndRender(existing, plans)
	if err != nil {
		return err
	}
	if err := validateFinalConfig(data); err != nil {
		return fmt.Errorf("refusing to write %s: %w", opts.ConfigFile, err)
	}
	backup, err := writeConfigAtomic(opts.ConfigFile, data, existing.rawBytes, existing.exists)
	if err != nil {
		return err
	}
	fmt.Fprintf(opts.Out, "Wrote %d connection(s) to %s; skipped %d.\n", active, opts.ConfigFile, skipped)
	if backup != "" {
		fmt.Fprintf(opts.Out, "Backup: %s\n", backup)
	} else {
		fmt.Fprintln(opts.Out, "Backup: (new file; none needed)")
	}
	return nil
}

func filterHosts(entries []sshconfig.HostEntry, patterns []string) []sshconfig.HostEntry {
	if len(patterns) == 0 {
		return entries
	}
	var out []sshconfig.HostEntry
	for _, e := range entries {
		for _, pattern := range patterns {
			if sshconfig.MatchAlias(pattern, e.Alias) {
				out = append(out, e)
				break
			}
		}
	}
	return out
}

func buildPlans(entries []sshconfig.HostEntry, existing *existingConfig, conflict string) ([]*Plan, error) {
	reserved := reservedNames(entries, existing)
	plans := make([]*Plan, 0, len(entries))
	for _, he := range entries {
		p := planFromEntry(he, existing, conflict, reserved)
		if p.FinalName != "" {
			reserved[p.FinalName] = true
		}
		plans = append(plans, p)
	}
	importedByAlias := map[string]string{}
	for _, p := range plans {
		if p.SkipReason == "" && p.FinalName != "" {
			importedByAlias[p.Alias] = p.FinalName
		}
	}
	if err := resolvePlanVias(plans, importedByAlias, existing); err != nil {
		return nil, err
	}
	for _, p := range plans {
		populatePlanConfig(p)
	}
	return plans, nil
}

func reservedNames(entries []sshconfig.HostEntry, existing *existingConfig) map[string]bool {
	reserved := map[string]bool{}
	for alias := range existing.nameByAlias {
		reserved[alias] = true
	}
	for _, e := range entries {
		reserved[e.Alias] = true
	}
	return reserved
}

func planFromEntry(he sshconfig.HostEntry, existing *existingConfig, conflict string, reserved map[string]bool) *Plan {
	p := &Plan{Alias: he.Alias, Port: he.Entry.Port}
	if p.Port == 0 {
		p.Port = 22
	}
	p.Host = he.Entry.HostName
	if p.Host == "" {
		p.Host = he.Alias
	}
	p.User = he.Entry.User
	if p.User == "" {
		p.fillLocalUsername()
	}
	p.Identities = he.Entry.IdentityFiles
	p.IdentitiesOnly = he.Entry.IdentitiesOnly
	p.Hops = he.Entry.Hops
	mapIdentityFiles(p, he.Entry.IdentityFiles)
	for _, u := range he.Entry.Unsupported {
		p.Notes = append(p.Notes, fmt.Sprintf("skipped directive %s (value %q) at %s:%d: %s",
			u.Key, truncateForNote(u.Value, 80), u.File, u.Line, u.Reason))
	}
	if p.User == "" {
		p.SkipReason = "no User directive and no local username fallback; add username manually"
	}
	resolveConflict(p, existing, conflict, reserved)
	if p.ExistingName != "" && p.Action == actionOverwrite {
		existing.applyOverwrite(p.ExistingName)
	}
	return p
}

func (p *Plan) fillLocalUsername() {
	if u := localUsername(); u != "" {
		p.User = u
		p.Notes = append(p.Notes, fmt.Sprintf("no User directive; using local username %q", u))
	}
}

func populatePlanConfig(p *Plan) {
	if p.SkipReason != "" {
		p.Config = nil
		return
	}
	p.Config = &config.SSHConfig{
		Name:       p.FinalName,
		Host:       p.Host,
		Port:       p.Port,
		Username:   p.User,
		PrivateKey: p.PrivateKey,
		Via:        p.Via,
	}
}

func localUsername() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	if v := os.Getenv("USER"); v != "" {
		return v
	}
	return os.Getenv("USERNAME")
}

func mapIdentityFiles(p *Plan, files []string) {
	if len(files) == 0 {
		return
	}
	for i, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			abs = f
		}
		if p.PrivateKey == "" && readableRegularFile(abs) {
			p.PrivateKey = abs
			continue
		}
		p.Notes = append(p.Notes, fmt.Sprintf("IdentityFile #%d not imported: %s", i+1, abs))
	}
	if p.PrivateKey == "" {
		p.Notes = append(p.Notes, "no readable IdentityFile found; privateKey left empty (set credentials manually)")
	}
	if p.IdentitiesOnly {
		p.Notes = append(p.Notes, "IdentitiesOnly=yes recorded; connections map a single privateKey")
	}
}

func readableRegularFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func resolveConflict(p *Plan, existing *existingConfig, conflict string, reserved map[string]bool) {
	if p.SkipReason != "" {
		p.FinalName = p.Alias
		return
	}
	existingName, hasConflict := existing.nameByAlias[p.Alias]
	if !hasConflict {
		p.FinalName = p.Alias
		p.Action = actionAdd
		return
	}
	p.ExistingName = existingName
	switch conflict {
	case ConflictOverwrite:
		p.FinalName = p.Alias
		p.Action = actionOverwrite
		if existingName != p.Alias {
			p.Notes = append(p.Notes, fmt.Sprintf("overwriting existing connection %q with new name %q", existingName, p.Alias))
		}
	case ConflictRename:
		p.FinalName = uniqueName(p.Alias, reserved)
		p.Action = actionRename
		p.Notes = append(p.Notes, fmt.Sprintf("conflicts with existing connection %q; renamed to %q", existingName, p.FinalName))
	default:
		p.FinalName = p.Alias
		p.Action = actionSkip
		p.SkipReason = fmt.Sprintf("conflicts with existing connection %q (--conflict skip)", existingName)
	}
}

func uniqueName(base string, reserved map[string]bool) string {
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d", base, i)
		if !reserved[candidate] {
			return candidate
		}
	}
}

func resolvePlanVias(plans []*Plan, importedByAlias map[string]string, existing *existingConfig) error {
	planByFinal := indexPlansByFinal(plans)
	resolvedByPlan := resolvePlanHops(plans, importedByAlias, existing)
	validateViaChains(resolvedByPlan, planByFinal, existing)
	return nil
}

func indexPlansByFinal(plans []*Plan) map[string]*Plan {
	planByFinal := map[string]*Plan{}
	for _, p := range plans {
		if p.SkipReason != "" || p.FinalName == "" {
			continue
		}
		if _, dup := planByFinal[p.FinalName]; dup {
			p.SkipReason = fmt.Sprintf("duplicate connection name %q after import", p.FinalName)
			continue
		}
		planByFinal[p.FinalName] = p
	}
	return planByFinal
}

func resolvePlanHops(plans []*Plan, importedByAlias map[string]string, existing *existingConfig) map[*Plan][]string {
	resolvedByPlan := map[*Plan][]string{}
	for _, p := range plans {
		if p.SkipReason != "" || len(p.Hops) == 0 {
			continue
		}
		resolved := resolveHopNames(p, importedByAlias, existing)
		if resolved == nil {
			continue
		}
		if self := firstSelfReference(resolved, p.FinalName); self != "" {
			p.SkipReason = fmt.Sprintf("ProxyJump chain references itself via %q", self)
			continue
		}
		resolvedByPlan[p] = resolved
		p.Via = resolved[len(resolved)-1]
	}
	return resolvedByPlan
}

func resolveHopNames(p *Plan, imported map[string]string, existing *existingConfig) []string {
	resolved := make([]string, 0, len(p.Hops))
	for _, hop := range p.Hops {
		name, ok := resolveHop(hop, imported, existing)
		if !ok {
			p.SkipReason = fmt.Sprintf("ProxyJump hop %q does not resolve to an existing or imported connection", hop.Raw)
			return nil
		}
		resolved = append(resolved, name)
	}
	return resolved
}

func firstSelfReference(names []string, want string) string {
	for _, name := range names {
		if name == want {
			return name
		}
	}
	return ""
}

func validateViaChains(resolvedByPlan map[*Plan][]string, planByFinal map[string]*Plan, existing *existingConfig) {
	for p, resolved := range resolvedByPlan {
		if p.SkipReason != "" {
			continue
		}
		if reason := firstInvalidVia(resolved, planByFinal, existing); reason != "" {
			p.SkipReason = reason
			p.Via = ""
		}
	}
}

func firstInvalidVia(resolved []string, planByFinal map[string]*Plan, existing *existingConfig) string {
	for i := 1; i < len(resolved); i++ {
		if reason := ensureHopVia(resolved[i], resolved[i-1], planByFinal, existing); reason != "" {
			return reason
		}
	}
	return ""
}

func resolveHop(hop sshconfig.Hop, imported map[string]string, existing *existingConfig) (string, bool) {
	if name, ok := imported[hop.Alias]; ok {
		return name, true
	}
	if name, ok := existing.nameByAlias[hop.Alias]; ok {
		return name, true
	}
	for name, meta := range existing.metaByName {
		host := meta.Host
		if host == "" {
			continue
		}
		port := meta.Port
		if port == 0 {
			port = 22
		}
		if !strings.EqualFold(host, hop.Alias) {
			continue
		}
		if hop.Port != 0 && hop.Port != port {
			continue
		}
		if hop.User != "" && hop.User != meta.Username {
			continue
		}
		return name, true
	}
	return "", false
}

func ensureHopVia(curr, prev string, planByFinal map[string]*Plan, existing *existingConfig) string {
	if curr == prev {
		return fmt.Sprintf("ProxyJump chain repeats hop %q", curr)
	}
	if hp, ok := planByFinal[curr]; ok {
		if hp.SkipReason != "" {
			return fmt.Sprintf("ProxyJump hop %q was skipped", curr)
		}
		if hp.Via == "" {
			hp.Via = prev
			hp.Notes = append(hp.Notes, fmt.Sprintf("via set to %q to complete an imported ProxyJump chain", prev))
			return ""
		}
		if hp.Via == prev {
			return ""
		}
		return fmt.Sprintf("ProxyJump hop connection %q already has via %q (chain needs %q)", curr, hp.Via, prev)
	}
	if exVia, ok := existing.viaByName[curr]; ok {
		if exVia == prev {
			return ""
		}
		return fmt.Sprintf("intermediate hop %q is an existing connection without via %q", curr, prev)
	}
	return fmt.Sprintf("ProxyJump hop %q cannot be chained", curr)
}

func plannedSnippet(plans []*Plan) string {
	obj := map[string]config.SSHConfig{}
	for _, p := range plans {
		if p.SkipReason == "" && p.Config != nil {
			obj[p.FinalName] = *p.Config
		}
	}
	data, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(data)
}

func printPreview(w io.Writer, sshPath, configFile string, plans []*Plan) {
	fmt.Fprintf(w, "SSH config: %s\n", sshPath)
	if configFile != "" {
		fmt.Fprintf(w, "Config file: %s\n", configFile)
	} else {
		fmt.Fprintln(w, "Config file: (none; preview only)")
	}
	if len(plans) == 0 {
		fmt.Fprintln(w, "No hosts matched.")
		return
	}
	for _, p := range plans {
		status := previewStatus(p)
		fmt.Fprintf(w, "- %s -> %q [%s]\n", p.Alias, p.FinalName, status)
		via := p.Via
		if via == "" {
			via = "-"
		}
		key := p.PrivateKey
		if key == "" {
			key = "(none)"
		}
		fmt.Fprintf(w, "  host=%s port=%d user=%s privateKey=%s identityFiles=%d via=%s identitiesOnly=%t\n",
			p.Host, p.Port, p.User, key, len(p.Identities), via, p.IdentitiesOnly)
		if len(p.Hops) > 0 {
			raws := make([]string, len(p.Hops))
			for i, h := range p.Hops {
				raws[i] = h.Raw
			}
			fmt.Fprintf(w, "  jumpChain: %s\n", strings.Join(raws, " -> "))
		}
		for _, note := range p.Notes {
			fmt.Fprintf(w, "  warning: %s\n", note)
		}
	}
}

func previewStatus(p *Plan) string {
	if p.SkipReason != "" {
		return "skip: " + p.SkipReason
	}
	switch p.Action {
	case actionOverwrite:
		if p.ExistingName != "" && p.ExistingName != p.FinalName {
			return fmt.Sprintf("overwrite %q as %q", p.ExistingName, p.FinalName)
		}
		return "overwrite"
	case actionRename:
		return fmt.Sprintf("rename (conflicts with %q)", p.ExistingName)
	default:
		return "add"
	}
}

func truncateForNote(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}
