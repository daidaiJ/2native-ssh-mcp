package importer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"2native-ssh-mcp/internal/config"
)

type rawMeta struct {
	Name     string   `json:"name"`
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Username string   `json:"username"`
	Aliases  []string `json:"aliases"`
	Via      string   `json:"via"`
}

// existingConfig is the parsed target config file with raw entries preserved
// so merging keeps unknown fields and untouched connections byte-for-byte
// semantically intact.
type existingConfig struct {
	path        string
	exists      bool
	rawBytes    []byte
	objectMode  bool
	invalidErr  error
	object      map[string]json.RawMessage
	array       []json.RawMessage
	nameByAlias map[string]string
	metaByName  map[string]rawMeta
	viaByName   map[string]string
}

func loadExisting(path string) *existingConfig {
	ec := &existingConfig{
		path:        path,
		objectMode:  true,
		object:      map[string]json.RawMessage{},
		nameByAlias: map[string]string{},
		metaByName:  map[string]rawMeta{},
		viaByName:   map[string]string{},
	}
	if path == "" {
		return ec
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			ec.invalidErr = err
		}
		return ec
	}
	ec.exists = true
	ec.rawBytes = data
	ec.parse(data)
	if ec.invalidErr == nil {
		ec.indexMetadata()
	}
	return ec
}

func (ec *existingConfig) parse(data []byte) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		ec.invalidErr = errors.New("config file is empty")
		return
	}
	switch trimmed[0] {
	case '{':
		ec.loadObject(data)
	case '[':
		ec.loadArray(data)
	default:
		ec.invalidErr = errors.New("top-level JSON must be an object or an array")
	}
}

func (ec *existingConfig) loadObject(data []byte) {
	if err := json.Unmarshal(data, &ec.object); err != nil {
		ec.invalidErr = err
		return
	}
	for name, raw := range ec.object {
		if name == config.GlobalConfigKey {
			continue
		}
		meta := parseRawMeta(raw)
		meta.Name = name
		ec.metaByName[name] = meta
	}
}

func (ec *existingConfig) loadArray(data []byte) {
	ec.objectMode = false
	if err := json.Unmarshal(data, &ec.array); err != nil {
		ec.invalidErr = err
		return
	}
	for i, raw := range ec.array {
		meta := parseRawMeta(raw)
		if meta.Name == "" {
			ec.invalidErr = fmt.Errorf("array item %d has no name", i)
			return
		}
		ec.metaByName[meta.Name] = meta
	}
}

func (ec *existingConfig) indexMetadata() {
	for name, raw := range ec.metaByName {
		ec.nameByAlias[name] = name
		if raw.Port == 0 {
			raw.Port = 22
			ec.metaByName[name] = raw
		}
		ec.viaByName[name] = raw.Via
	}
	for name, meta := range ec.metaByName {
		for _, alias := range meta.Aliases {
			if alias == "" {
				continue
			}
			if _, exists := ec.nameByAlias[alias]; !exists {
				ec.nameByAlias[alias] = name
			}
		}
	}
}

func parseRawMeta(raw json.RawMessage) rawMeta {
	var m rawMeta
	_ = json.Unmarshal(raw, &m)
	return m
}

// applyOverwrite updates the in-memory conflict map after an imported host
// overwrote an existing connection.
func (ec *existingConfig) applyOverwrite(existingName string) {
	delete(ec.metaByName, existingName)
	delete(ec.viaByName, existingName)
	for alias, target := range ec.nameByAlias {
		if target == existingName {
			delete(ec.nameByAlias, alias)
		}
	}
}

// mergeAndRender produces the final JSON bytes from the existing file plus the
// active plans, preserving untouched entries and $global.
func mergeAndRender(ec *existingConfig, plans []*Plan) ([]byte, error) {
	if ec.objectMode {
		return mergeObjectConfig(ec, plans)
	}
	return mergeArrayConfig(ec, plans)
}

func activePlanRaw(p *Plan) (json.RawMessage, bool, error) {
	if p.SkipReason != "" || p.Config == nil {
		return nil, false, nil
	}
	raw, err := json.Marshal(p.Config)
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

func marshalIndented(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func mergeObjectConfig(ec *existingConfig, plans []*Plan) ([]byte, error) {
	out := make(map[string]json.RawMessage, len(ec.object)+len(plans))
	for k, v := range ec.object {
		out[k] = v
	}
	for _, p := range plans {
		raw, ok, err := activePlanRaw(p)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if p.Action == actionOverwrite && p.ExistingName != "" && p.ExistingName != p.FinalName {
			delete(out, p.ExistingName)
		}
		out[p.FinalName] = raw
	}
	return marshalIndented(out)
}

func mergeArrayConfig(ec *existingConfig, plans []*Plan) ([]byte, error) {
	replacement := map[string]json.RawMessage{}
	appended := make([]json.RawMessage, 0)
	for _, p := range plans {
		raw, ok, err := activePlanRaw(p)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if p.Action == actionOverwrite && p.ExistingName != "" && arrayHasName(ec.array, p.ExistingName) {
			if _, dup := replacement[p.ExistingName]; !dup {
				replacement[p.ExistingName] = raw
				continue
			}
		}
		appended = append(appended, raw)
	}
	out := make([]json.RawMessage, 0, len(ec.array)+len(replacement)+len(appended))
	replaced := map[string]bool{}
	for _, raw := range ec.array {
		meta := parseRawMeta(raw)
		if newRaw, ok := replacement[meta.Name]; ok {
			out = append(out, newRaw)
			replaced[meta.Name] = true
			continue
		}
		out = append(out, raw)
	}
	for name, raw := range replacement {
		if !replaced[name] {
			out = append(out, raw)
		}
	}
	out = append(out, appended...)
	return marshalIndented(out)
}

func arrayHasName(items []json.RawMessage, name string) bool {
	for _, raw := range items {
		if parseRawMeta(raw).Name == name {
			return true
		}
	}
	return false
}

// validateFinalConfig checks that every via points at a connection present in
// the final JSON and that the via graph has no cycles.
func validateFinalConfig(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errors.New("merged config is empty")
	}
	viaByName := map[string]string{}
	switch trimmed[0] {
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(data, &obj); err != nil {
			return err
		}
		for name, raw := range obj {
			if name == config.GlobalConfigKey {
				continue
			}
			meta := parseRawMeta(raw)
			name = strings.TrimSpace(name)
			viaByName[name] = strings.TrimSpace(meta.Via)
		}
	case '[':
		var arr []json.RawMessage
		if err := json.Unmarshal(data, &arr); err != nil {
			return err
		}
		for i, raw := range arr {
			meta := parseRawMeta(raw)
			if strings.TrimSpace(meta.Name) == "" {
				return fmt.Errorf("array item %d has no name after merge", i)
			}
			viaByName[meta.Name] = strings.TrimSpace(meta.Via)
		}
	default:
		return errors.New("merged config is not an object or array")
	}
	for name, via := range viaByName {
		if via == "" {
			continue
		}
		if via == name {
			return fmt.Errorf("connection %q: via points at itself", name)
		}
		if _, ok := viaByName[via]; !ok {
			return fmt.Errorf("connection %q: via points at unknown connection %q", name, via)
		}
	}
	return detectViaCycle(viaByName)
}

func detectViaCycle(viaByName map[string]string) error {
	const visiting, done = 1, 2
	state := make(map[string]int, len(viaByName))
	names := make([]string, 0, len(viaByName))
	for n := range viaByName {
		names = append(names, n)
	}
	// Deterministic traversal order for stable error messages.
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	var path []string
	var visit func(string) error
	visit = func(name string) error {
		switch state[name] {
		case visiting:
			start := 0
			for i, p := range path {
				if p == name {
					start = i
					break
				}
			}
			return fmt.Errorf("via cycle: %s", strings.Join(append(append([]string{}, path[start:]...), name), " -> "))
		case done:
			return nil
		}
		state[name] = visiting
		path = append(path, name)
		if via := viaByName[name]; via != "" {
			if err := visit(via); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		state[name] = done
		return nil
	}
	for _, name := range names {
		if err := visit(name); err != nil {
			return err
		}
	}
	return nil
}

// writeConfigAtomic backs up the existing file, writes a 0600 temp file in
// the same directory and renames it into place.
func writeConfigAtomic(path string, data []byte, existing []byte, existed bool) (string, error) {
	dir := filepath.Dir(path)
	backupPath := ""
	if existed {
		stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
		backupPath = path + ".bak." + stamp
		for i := 1; ; i++ {
			if _, err := os.Stat(backupPath); errors.Is(err, os.ErrNotExist) {
				break
			}
			backupPath = fmt.Sprintf("%s.bak.%s.%d", path, stamp, i)
		}
		if err := os.WriteFile(backupPath, existing, 0o600); err != nil {
			return "", fmt.Errorf("write config backup %s: %w", backupPath, err)
		}
	}
	tmp, err := os.CreateTemp(dir, ".2native-ssh-mcp-import-*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", err
	}
	_ = tmp.Sync()
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, path); err != nil {
		if runtime.GOOS == "windows" {
			if rmErr := os.Remove(path); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
				if retryErr := os.Rename(tmpName, path); retryErr == nil {
					cleanup = false
					return backupPath, nil
				}
			}
		}
		return "", fmt.Errorf("replace config file %s: %w", path, err)
	}
	cleanup = false
	return backupPath, nil
}
