// Package jsonshape compares the shape of two JSON documents: which member
// paths exist and what kind of value each holds. It enables the 1.x
// compatibility tests (docs/compatibility.md, D-108): a frozen 1.0 sample
// of a stable output is compared with what the current code produces, so a
// removed, renamed or retyped member fails while an added one passes.
// Only tests use it.
package jsonshape

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"slices"
	"strings"
)

// Missing returns, sorted, each "path kind" of old that cur lacks; nil
// means cur keeps the whole shape of old. A path names object members with
// "." ("$.daemon.socket"). Where the elements of an array of old have a
// string member "name", each element is addressed by it in both documents
// ("$.services[web].pid"), so each named element keeps its own members;
// elsewhere elements share "[]" ("$.events[].source"), so a sample shows
// each variant once. Old decides: a "name" that cur adds is an addition.
// In a path, ".", "[", "]" and "\" of a member name are escaped with "\".
// The kind is one of object, array, string, number, bool and null.
func Missing(old, cur []byte) ([]string, error) {
	named := map[string]bool{}
	was, err := shape(old, named, true)
	if err != nil {
		return nil, fmt.Errorf("old: %w", err)
	}
	is, err := shape(cur, named, false)
	if err != nil {
		return nil, fmt.Errorf("current: %w", err)
	}
	var missing []string
	for p := range was {
		if !is[p] {
			missing = append(missing, p)
		}
	}
	slices.Sort(missing)
	return missing, nil
}

// MissingFrom is Missing with old read from the file sample.
func MissingFrom(sample string, cur []byte) ([]string, error) {
	old, err := os.ReadFile(sample) //nolint:gosec // G304: only tests call it, with a fixture path they chose
	if err != nil {
		return nil, err
	}
	missing, err := Missing(old, cur)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sample, err)
	}
	return missing, nil
}

// shape returns the set of "path kind" of one document. named holds the
// array paths whose elements are addressed by name; decide records them
// (the old document) instead of only using them.
func shape(data []byte, named map[string]bool, decide bool) (map[string]bool, error) {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	w := walker{set: map[string]bool{}, named: named, decide: decide}
	w.walk("$", v)
	return w.set, nil
}

type walker struct {
	set    map[string]bool
	named  map[string]bool
	decide bool
}

// escaper keeps a member name from reading as a path step or selector.
var escaper = strings.NewReplacer(`\`, `\\`, `.`, `\.`, `[`, `\[`, `]`, `\]`)

func (w walker) walk(path string, v any) {
	switch v := v.(type) {
	case map[string]any:
		w.set[path+" object"] = true
		for name, member := range v {
			w.walk(path+"."+escaper.Replace(name), member)
		}
	case []any:
		w.set[path+" array"] = true
		for _, elem := range v {
			name, ok := nameOf(elem)
			if ok && w.decide {
				w.named[path] = true
			}
			key := "[]"
			if ok && w.named[path] {
				key = "[" + escaper.Replace(name) + "]"
			}
			w.walk(path+key, elem)
		}
	case string:
		w.set[path+" string"] = true
	case float64:
		w.set[path+" number"] = true
	case bool:
		w.set[path+" bool"] = true
	case nil:
		w.set[path+" null"] = true
	}
}

// nameOf returns the string member "name" of an object element.
func nameOf(elem any) (string, bool) {
	m, ok := elem.(map[string]any)
	if !ok {
		return "", false
	}
	name, ok := m["name"].(string)
	return name, ok
}
