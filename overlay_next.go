package bcl

// Overlays with provenance (roadmap §7).
//
// Authoring syntax (parsed by ParseOverlays from a BCL document):
//
//	overlay "base" {
//	  server { workers 2 timeout 5s }
//	  features ["search", "billing"]
//	  endpoints [ { id "api" url "https://api.example.com" } ]
//	}
//
//	overlay "production" {
//	  extends "base"                  // or: extends ["base", "eu"]
//	  server { workers 16 }           // deep-merged by default
//	  features ["audit-log"]
//	  endpoints [ { id "api" timeout 2s } ]
//	  merge {
//	    features append_unique        // merge strategy per dotted path
//	    endpoints by_id
//	    legacy delete
//	  }
//	}
//
// The merge block may also be spelled `_merge { ... }`. Strategies:
// replace, deep, append, append_unique, by_id, delete. Without a declared
// strategy, maps deep-merge and everything else replaces.
//
// ApplyOverlays applies every overlay passed, resolving extends first
// (each overlay applied once, parents before dependents). ApplyOverlay
// applies one named overlay plus its extends chain from a registry.
// Neither mutates the base map or the overlays' values.
//
// Provenance records, per leaf path, the base value and every overlay that
// set it, so Explain can answer "which layer set this, and what did it
// override?".

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// Overlay is one named layer of configuration values.
type Overlay struct {
	Name    string
	Extends []string
	Values  map[string]any
	// Merge maps dotted paths to merge strategies:
	// replace | deep | append | append_unique | by_id | delete.
	Merge map[string]string
}

// ProvenanceEntry is one layer's contribution to a path.
type ProvenanceEntry struct {
	Overlay  string // "" / "<base>" for the base value
	Value    any
	Strategy string
	Deleted  bool
}

// Provenance tracks where every effective value came from.
type Provenance struct {
	entries map[string][]ProvenanceEntry
	result  map[string]any
	order   []string // overlay application order
}

// Order returns the overlay names in application order.
func (p *Provenance) Order() []string {
	if p == nil {
		return nil
	}
	return append([]string(nil), p.order...)
}

// Entries returns the layer history for an exact dotted path.
func (p *Provenance) Entries(path string) []ProvenanceEntry {
	if p == nil {
		return nil
	}
	return append([]ProvenanceEntry(nil), p.entries[path]...)
}

// Explain describes the winning layer for path and what it overrode, e.g.
//
//	server.workers = 16, set by overlay "production" (replace), overriding 2 from overlay "base"
//
// For a map path it summarises the leaves beneath it. Unknown paths say so
// instead of guessing.
func (p *Provenance) Explain(path string) string {
	if p == nil {
		return fmt.Sprintf("%s: no provenance recorded", path)
	}
	if hist := p.entries[path]; len(hist) > 0 {
		return explainHistory(path, hist)
	}
	// Summarise leaves under a map path.
	var leaves []string
	for leaf := range p.entries {
		if strings.HasPrefix(leaf, path+".") {
			leaves = append(leaves, leaf)
		}
	}
	if len(leaves) > 0 {
		sort.Strings(leaves)
		parts := make([]string, 0, len(leaves))
		for _, leaf := range leaves {
			parts = append(parts, explainHistory(leaf, p.entries[leaf]))
		}
		return strings.Join(parts, "; ")
	}
	if v, ok := lookupPath(p.result, path); ok {
		return fmt.Sprintf("%s = %v (base value, no overlay set it)", path, v)
	}
	return fmt.Sprintf("%s: not set by base or any overlay", path)
}

func explainHistory(path string, hist []ProvenanceEntry) string {
	win := hist[len(hist)-1]
	var b strings.Builder
	if win.Deleted {
		fmt.Fprintf(&b, "%s deleted by overlay %q", path, win.Overlay)
	} else {
		fmt.Fprintf(&b, "%s = %v, set by overlay %q", path, win.Value, win.Overlay)
		if win.Strategy != "" && win.Strategy != "replace" {
			fmt.Fprintf(&b, " (%s)", win.Strategy)
		}
	}
	for i := len(hist) - 2; i >= 0; i-- {
		e := hist[i]
		name := e.Overlay
		if name == "" {
			name = "<base>"
		}
		if e.Deleted {
			fmt.Fprintf(&b, ", overriding deletion by %q", name)
		} else {
			fmt.Fprintf(&b, ", overriding %v from %q", e.Value, name)
		}
	}
	return b.String()
}

// ParseOverlays extracts overlay blocks from a BCL document. Values are
// taken from the compiled normalized form, so constants and expressions
// that compile to plain values are already resolved; unresolved references
// remain $ref/$expr maps (a documented limit). The `extends` and `merge` /
// `_merge` keys are consumed as overlay metadata, not values.
func ParseOverlays(src []byte) ([]Overlay, error) {
	n, err := CompileBytes(src, &Options{})
	if err != nil && n == nil {
		return nil, err
	}
	var overlays []Overlay
	seen := map[string]bool{}
	for _, block := range n.Blocks {
		if block["type"] != "overlay" {
			continue
		}
		name, _ := block["id"].(string)
		if name == "" {
			return nil, fmt.Errorf("bcl: overlay block without a name: use overlay \"name\" { ... }")
		}
		if seen[name] {
			return nil, fmt.Errorf("bcl: duplicate overlay %q", name)
		}
		seen[name] = true
		body, _ := block["body"].(map[string]any)
		ov := Overlay{Name: name, Values: map[string]any{}, Merge: map[string]string{}}
		for key, value := range body {
			switch key {
			case "extends":
				ov.Extends = overlayStringList(value)
			case "merge", "_merge":
				mergeMap, ok := value.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("bcl: overlay %q: merge must be a block of path -> strategy", name)
				}
				for path, strategy := range mergeMap {
					s, ok := strategy.(string)
					if !ok {
						return nil, fmt.Errorf("bcl: overlay %q: merge strategy for %q must be a name", name, path)
					}
					ov.Merge[path] = s
				}
			default:
				ov.Values[key] = value
			}
		}
		overlays = append(overlays, ov)
	}
	// Deterministic order: source order is already preserved in Blocks, but
	// extends resolution does not depend on it.
	return overlays, nil
}

func overlayStringList(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return append([]string(nil), x...)
	}
	return nil
}

// ApplyOverlays applies all overlays over base, parents (extends) first,
// each exactly once. Unknown extends targets and extends cycles are errors.
func ApplyOverlays(base map[string]any, overlays ...Overlay) (map[string]any, *Provenance, error) {
	registry := make(map[string]Overlay, len(overlays))
	names := make([]string, 0, len(overlays))
	for _, ov := range overlays {
		if ov.Name == "" {
			return nil, nil, fmt.Errorf("bcl: overlay without a name")
		}
		if _, dup := registry[ov.Name]; dup {
			return nil, nil, fmt.Errorf("bcl: duplicate overlay %q", ov.Name)
		}
		registry[ov.Name] = ov
		names = append(names, ov.Name)
	}
	return applyOverlaySet(base, registry, names)
}

// ApplyOverlay applies the named overlay and its extends chain, resolved
// from the registry overlays. Unknown names are errors.
func ApplyOverlay(base map[string]any, name string, overlays ...Overlay) (map[string]any, *Provenance, error) {
	registry := make(map[string]Overlay, len(overlays))
	for _, ov := range overlays {
		if _, dup := registry[ov.Name]; dup {
			return nil, nil, fmt.Errorf("bcl: duplicate overlay %q", ov.Name)
		}
		registry[ov.Name] = ov
	}
	if _, ok := registry[name]; !ok {
		return nil, nil, fmt.Errorf("bcl: unknown overlay %q", name)
	}
	return applyOverlaySet(base, registry, []string{name})
}

func applyOverlaySet(base map[string]any, registry map[string]Overlay, roots []string) (map[string]any, *Provenance, error) {
	// Topological order: extends before dependents, cycle detection.
	var order []string
	state := map[string]int{} // 1 = visiting, 2 = done
	var visit func(name string, chain []string) error
	visit = func(name string, chain []string) error {
		ov, ok := registry[name]
		if !ok {
			return fmt.Errorf("bcl: unknown overlay %q (extended by %s)", name, strings.Join(chain, " -> "))
		}
		switch state[name] {
		case 2:
			return nil
		case 1:
			return fmt.Errorf("bcl: overlay extends cycle: %s -> %s", strings.Join(chain, " -> "), name)
		}
		state[name] = 1
		for _, parent := range ov.Extends {
			if err := visit(parent, append(chain, name)); err != nil {
				return err
			}
		}
		state[name] = 2
		order = append(order, name)
		return nil
	}
	for _, root := range roots {
		if err := visit(root, nil); err != nil {
			return nil, nil, err
		}
	}

	result := cloneOverlayMap(base)
	if result == nil {
		result = map[string]any{}
	}
	prov := &Provenance{entries: map[string][]ProvenanceEntry{}, order: order}
	recordLeaves(prov, "", base, "<base>", "")
	for _, name := range order {
		ov := registry[name]
		if err := applyOverlayValues(result, ov.Values, "", ov, prov); err != nil {
			return nil, nil, err
		}
		// A delete strategy acts even when the overlay carries no value at
		// that path (the common authoring form).
		for _, path := range sortedOverlayKeys(stringMapToAny(ov.Merge)) {
			if ov.Merge[path] != "delete" {
				continue
			}
			if _, present := lookupPath(ov.Values, path); present {
				continue // handled during value application
			}
			deletePath(result, path)
			prov.entries[path] = append(prov.entries[path], ProvenanceEntry{
				Overlay: ov.Name, Strategy: "delete", Deleted: true,
			})
		}
	}
	prov.result = result
	return result, prov, nil
}

func recordLeaves(prov *Provenance, prefix string, values map[string]any, overlay, strategy string) {
	for _, key := range sortedOverlayKeys(values) {
		path := joinOverlayPath(prefix, key)
		if child, ok := values[key].(map[string]any); ok && len(child) > 0 {
			recordLeaves(prov, path, child, overlay, strategy)
			continue
		}
		prov.entries[path] = append(prov.entries[path], ProvenanceEntry{
			Overlay: overlay, Value: cloneValue(values[key]), Strategy: strategy,
		})
	}
}

func applyOverlayValues(dst map[string]any, values map[string]any, prefix string, ov Overlay, prov *Provenance) error {
	for _, key := range sortedOverlayKeys(values) {
		path := joinOverlayPath(prefix, key)
		value := values[key]
		strategy := ov.Merge[path]
		existing, exists := dst[key]
		if strategy == "" {
			// Default: maps deep-merge, everything else replaces.
			if _, isMap := value.(map[string]any); isMap {
				if _, existingIsMap := existing.(map[string]any); existingIsMap || !exists {
					strategy = "deep"
				} else {
					strategy = "replace"
				}
			} else {
				strategy = "replace"
			}
		}
		switch strategy {
		case "delete":
			delete(dst, key)
			prov.entries[path] = append(prov.entries[path], ProvenanceEntry{
				Overlay: ov.Name, Strategy: strategy, Deleted: true,
			})
		case "replace":
			dst[key] = cloneValue(value)
			recordOverlayValue(prov, path, value, ov.Name, strategy)
		case "deep":
			child, ok := value.(map[string]any)
			if !ok {
				return fmt.Errorf("bcl: overlay %q: deep merge at %s requires a map value, got %T", ov.Name, path, value)
			}
			target, ok := existing.(map[string]any)
			if !ok {
				target = map[string]any{}
				dst[key] = target
			}
			if err := applyOverlayValues(target, child, path, ov, prov); err != nil {
				return err
			}
		case "append", "append_unique":
			merged, err := appendMerge(existing, exists, value, strategy == "append_unique")
			if err != nil {
				return fmt.Errorf("bcl: overlay %q: %s merge at %s: %w", ov.Name, strategy, path, err)
			}
			dst[key] = merged
			prov.entries[path] = append(prov.entries[path], ProvenanceEntry{
				Overlay: ov.Name, Value: cloneValue(merged), Strategy: strategy,
			})
		case "by_id":
			merged, err := byIDMerge(existing, exists, value)
			if err != nil {
				return fmt.Errorf("bcl: overlay %q: by_id merge at %s: %w", ov.Name, path, err)
			}
			dst[key] = merged
			prov.entries[path] = append(prov.entries[path], ProvenanceEntry{
				Overlay: ov.Name, Value: cloneValue(merged), Strategy: strategy,
			})
		default:
			return fmt.Errorf("bcl: overlay %q: unknown merge strategy %q at %s (want replace, deep, append, append_unique, by_id or delete)", ov.Name, strategy, path)
		}
	}
	return nil
}

func recordOverlayValue(prov *Provenance, path string, value any, overlay, strategy string) {
	if child, ok := value.(map[string]any); ok && len(child) > 0 {
		recordLeaves(prov, path, child, overlay, strategy)
		return
	}
	prov.entries[path] = append(prov.entries[path], ProvenanceEntry{
		Overlay: overlay, Value: cloneValue(value), Strategy: strategy,
	})
}

func appendMerge(existing any, exists bool, value any, unique bool) ([]any, error) {
	incoming, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("value must be a list, got %T", value)
	}
	var out []any
	if exists {
		current, ok := existing.([]any)
		if !ok {
			return nil, fmt.Errorf("existing value must be a list, got %T", existing)
		}
		out = append(out, cloneList(current)...)
	}
	for _, item := range incoming {
		if unique && overlayContainsValue(out, item) {
			continue
		}
		out = append(out, cloneValue(item))
	}
	return out, nil
}

func overlayContainsValue(list []any, item any) bool {
	for _, existing := range list {
		if reflect.DeepEqual(existing, item) {
			return true
		}
		// Numeric width-insensitive equality (int vs int64 vs float64).
		if eh, err1 := ContentHash(existing); err1 == nil {
			if ih, err2 := ContentHash(item); err2 == nil && eh == ih {
				return true
			}
		}
	}
	return false
}

// byIDMerge merges two lists of maps keyed by "id" (falling back to
// "name"): matching entries deep-merge in place, new entries append in
// order, entries without an id/name always append.
func byIDMerge(existing any, exists bool, value any) ([]any, error) {
	incoming, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("value must be a list, got %T", value)
	}
	var out []any
	if exists {
		current, ok := existing.([]any)
		if !ok {
			return nil, fmt.Errorf("existing value must be a list, got %T", existing)
		}
		out = append(out, cloneList(current)...)
	}
	index := map[string]int{}
	for i, item := range out {
		if id := overlayItemID(item); id != "" {
			if _, dup := index[id]; !dup {
				index[id] = i
			}
		}
	}
	for _, item := range incoming {
		id := overlayItemID(item)
		if id != "" {
			if at, ok := index[id]; ok {
				baseMap, _ := out[at].(map[string]any)
				inMap, _ := item.(map[string]any)
				merged := cloneOverlayMap(baseMap)
				deepMergeMaps(merged, inMap)
				out[at] = merged
				continue
			}
			index[id] = len(out)
		}
		out = append(out, cloneValue(item))
	}
	return out, nil
}

func overlayItemID(item any) string {
	m, ok := item.(map[string]any)
	if !ok {
		return ""
	}
	for _, key := range []string{"id", "name"} {
		if s, ok := m[key].(string); ok && s != "" {
			return key + ":" + s
		}
	}
	return ""
}

func deepMergeMaps(dst, src map[string]any) {
	for key, value := range src {
		if child, ok := value.(map[string]any); ok {
			if target, ok := dst[key].(map[string]any); ok {
				deepMergeMaps(target, child)
				continue
			}
		}
		dst[key] = cloneValue(value)
	}
}

func stringMapToAny(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func deletePath(m map[string]any, path string) {
	parts := strings.Split(path, ".")
	cur := m
	for _, part := range parts[:len(parts)-1] {
		next, ok := cur[part].(map[string]any)
		if !ok {
			return
		}
		cur = next
	}
	delete(cur, parts[len(parts)-1])
}

func joinOverlayPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func sortedOverlayKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func cloneOverlayMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneValue(v)
	}
	return out
}

func cloneList(list []any) []any {
	out := make([]any, len(list))
	for i, item := range list {
		out[i] = cloneValue(item)
	}
	return out
}

func cloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneOverlayMap(x)
	case []any:
		return cloneList(x)
	case []string:
		return append([]string(nil), x...)
	default:
		return v
	}
}
