package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"

	"go.yaml.in/yaml/v3"
)

// Section is a mapping from a configuration file, after ${VARIABLE}
// expansion: the content of a module file, or a module's block in the
// central file. A module decodes its sections with Decode, which rejects
// unknown keys and reports problems with file and line.
//
// The zero Section is empty: Decode leaves its target unchanged.
type Section struct {
	// File is the path of the file the section comes from.
	File string
	node *yaml.Node // a mapping node, or nil
	// secrets are the environment values expanded into the file; problems
	// never quote them.
	secrets []string
}

// IsZero reports whether the section has no keys.
func (s Section) IsZero() bool { return s.node == nil || len(s.node.Content) == 0 }

// Line returns the line where the section starts, or 0 for an empty section.
func (s Section) Line() int {
	if s.node == nil {
		return 0
	}
	return s.node.Line
}

// Keys returns the top-level keys of the section in file order.
func (s Section) Keys() []string {
	if s.node == nil {
		return nil
	}
	keys := make([]string, 0, len(s.node.Content)/2)
	for i := 0; i+1 < len(s.node.Content); i += 2 {
		keys = append(keys, s.node.Content[i].Value)
	}
	return keys
}

// Equal reports whether s and o come from the same file and hold the same
// keys and values after ${VARIABLE} expansion: key order, comments,
// anchors and layout do not count. A reload restarts a module only when
// one of its sections changed (D-075).
func (s Section) Equal(o Section) bool {
	if s.File != o.File {
		return false
	}
	if s.IsZero() || o.IsZero() {
		return s.IsZero() == o.IsZero()
	}
	c := comparer{budget: maxEqualNodes}
	return c.equal(s.node, o.node)
}

// maxEqualNodes bounds the nodes Equal visits. Aliases are followed, and a
// chain of aliases that doubles at each level would otherwise take
// exponential time (checkStructure does not follow aliases; yaml.v3's
// decoder caps them only while decoding). A file is at most 4 MiB, so
// without such a chain the bound is never reached.
const maxEqualNodes = 1 << 20

// comparer compares two YAML nodes by what a decoder would see: kind,
// resolved tag and the scalar's own text, so `007` and `7` differ (a
// generic decode turned both into the integer 7: F9, 3e-6b). Aliases are
// followed, in keys too; mapping key order does not count, list order does.
// Past its budget, or with a key that is not a scalar, it reports the nodes
// as different: a module restarts, which is the safe side of a reload.
type comparer struct{ budget int }

func (c *comparer) equal(a, b *yaml.Node) bool {
	if c.budget--; c.budget < 0 {
		return false
	}
	a, b = resolveAlias(a), resolveAlias(b)
	if a == nil || b == nil {
		return a == b
	}
	if a.Kind != b.Kind || a.ShortTag() != b.ShortTag() {
		return false
	}
	switch a.Kind {
	case yaml.ScalarNode:
		return a.Value == b.Value
	case yaml.MappingNode:
		return c.mappingEqual(a, b)
	default: // sequence, document
		if len(a.Content) != len(b.Content) {
			return false
		}
		for i := range a.Content {
			if !c.equal(a.Content[i], b.Content[i]) {
				return false
			}
		}
		return true
	}
}

// mappingEqual compares two mappings key by key, in any order. Each key is
// read once into an index, charged to the budget. A key that is not a
// scalar, or two keys that read the same once aliases are resolved (the
// loader finds duplicates by their written text only), make the mapping
// count as changed.
func (c *comparer) mappingEqual(a, b *yaml.Node) bool {
	if len(a.Content) != len(b.Content) {
		return false
	}
	ak, ok := c.keys(a)
	if !ok {
		return false
	}
	bk, ok := c.keys(b)
	if !ok {
		return false
	}
	for k, av := range ak {
		bv, found := bk[k]
		if !found || !c.equal(av, bv) {
			return false
		}
	}
	return true
}

// mapKey is a mapping key as the decoder reads it.
type mapKey struct{ tag, value string }

// keys indexes the values of mapping m by their resolved keys. It reports
// false for a key that is not a scalar, a key repeated, or the budget
// spent.
func (c *comparer) keys(m *yaml.Node) (map[mapKey]*yaml.Node, bool) {
	out := make(map[mapKey]*yaml.Node, len(m.Content)/2)
	for i := 0; i+1 < len(m.Content); i += 2 {
		if c.budget--; c.budget < 0 {
			return nil, false
		}
		k := resolveAlias(m.Content[i])
		if k == nil || k.Kind != yaml.ScalarNode {
			return nil, false
		}
		key := mapKey{k.ShortTag(), k.Value}
		if _, dup := out[key]; dup {
			return nil, false
		}
		out[key] = m.Content[i+1]
	}
	return out, true
}

// Has reports whether the section has the top-level key.
func (s Section) Has(key string) bool { return slices.Contains(s.Keys(), key) }

// Decode decodes the section into v, which must be a non-nil pointer.
// Unknown keys and type mismatches are errors. The error is a
// *ValidationError listing every problem, each located by File and line.
func (s Section) Decode(v any) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("config: Section.Decode needs a non-nil pointer, got %T", v)
	}
	if s.IsZero() {
		return nil
	}
	// Unknown keys and bad values are reported together, so that one does
	// not hide the other; the decode ignores the unknown keys.
	var problems []Problem
	if err := checkKnownFields(s.node, rv.Type()); err != nil {
		problems = problemsFromYAML(s.File, err)
		if errors.Is(err, errTooComplex) {
			return &ValidationError{Problems: problems}
		}
	}
	if err := s.node.Decode(v); err != nil {
		problems = append(problems, problemsFromYAML(s.File, err)...)
	}
	if len(problems) > 0 {
		return &ValidationError{Problems: redactProblems(problems, s.secrets)}
	}
	return nil
}

// without returns a copy of mapping node m without the given top-level
// keys. The original node is not modified.
func without(m *yaml.Node, keys ...string) *yaml.Node {
	if m == nil {
		return nil
	}
	out := *m
	out.Content = nil
	for i := 0; i+1 < len(m.Content); i += 2 {
		if slices.Contains(keys, m.Content[i].Value) {
			continue
		}
		out.Content = append(out.Content, m.Content[i], m.Content[i+1])
	}
	return &out
}

// Child returns the mapping under the top-level key as a Section of the
// same file, so that a module decodes a nested block (a module's
// `settings`) and locates its problems. A key that is absent or null gives
// the zero Section; any other value that is not a mapping is a
// *ValidationError at its line.
func (s Section) Child(key string) (Section, error) {
	v, ok := lookupKey(s.node, key)
	v = resolveAlias(v)
	switch {
	case !ok || isNull(v):
		return Section{File: s.File, secrets: s.secrets}, nil
	case v.Kind != yaml.MappingNode:
		return Section{}, s.located(v, key+" must be a mapping")
	}
	return Section{File: s.File, node: v, secrets: s.secrets}, nil
}

// Items returns each mapping of the list under the top-level key as a
// Section of the same file, in order, so that a module decodes and locates
// its items (a module's `services`) one at a time. A key that is absent or
// null gives no items. A value that is not a list, and items that are not
// mappings, are reported together in a *ValidationError, returned with the
// items that are mappings.
func (s Section) Items(key string) ([]Section, error) {
	v, ok := lookupKey(s.node, key)
	v = resolveAlias(v)
	switch {
	case !ok || isNull(v):
		return nil, nil
	case v.Kind != yaml.SequenceNode:
		return nil, s.located(v, key+" must be a list")
	}
	var (
		items    []Section
		problems []Problem
	)
	for i, item := range v.Content {
		item = resolveAlias(item)
		if item.Kind != yaml.MappingNode {
			problems = append(problems, s.problem(item, fmt.Sprintf("%s[%d] must be a mapping", key, i)))
			continue
		}
		items = append(items, Section{File: s.File, node: item, secrets: s.secrets})
	}
	if len(problems) > 0 {
		return items, &ValidationError{Problems: problems}
	}
	return items, nil
}

// located returns a *ValidationError for node n of s.
func (s Section) located(n *yaml.Node, message string) error {
	return &ValidationError{Problems: []Problem{s.problem(n, message)}}
}

// problem locates message at node n of s.
func (s Section) problem(n *yaml.Node, message string) Problem {
	return Problem{File: s.File, Message: fmt.Sprintf("line %d: %s", n.Line, message)}
}

// isNull reports whether n is a YAML null (`key:` or `key: null`).
func isNull(n *yaml.Node) bool { return n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null" }

// KeyLine returns the line of the top-level key, or 0 when s lacks it.
func (s Section) KeyLine(key string) int {
	if s.node == nil {
		return 0
	}
	for i := 0; i+1 < len(s.node.Content); i += 2 {
		if s.node.Content[i].Value == key {
			return s.node.Content[i].Line
		}
	}
	return 0
}

// lookupKey returns the value node of a top-level key in mapping m.
func lookupKey(m *yaml.Node, key string) (*yaml.Node, bool) {
	if m == nil {
		return nil, false
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1], true
		}
	}
	return nil, false
}

// resolveAlias returns the node an alias refers to (`beta: *block`), or n
// itself. Anchors and aliases are allowed (D-071); an alias always points
// to an anchored node, never to another alias.
func resolveAlias(n *yaml.Node) *yaml.Node {
	if n != nil && n.Kind == yaml.AliasNode {
		return n.Alias
	}
	return n
}

// checkVersion verifies the mandatory `version: 1` of a file's root
// mapping. A plain version left unexpanded (an unset variable, B-050) is
// not judged: its problem is already reported, and its value could make it
// valid. A quoted one stays a string whatever it holds.
func checkVersion(root *yaml.Node, unresolved map[*yaml.Node]bool) error {
	v, ok := lookupKey(root, "version")
	if !ok {
		return fmt.Errorf("version is required (version: %d)", SchemaVersion)
	}
	v = resolveAlias(v)
	if unresolved[v] && v.Style == 0 {
		return nil
	}
	var n int
	if v.Kind != yaml.ScalarNode || v.ShortTag() != "!!int" || v.Decode(&n) != nil {
		return fmt.Errorf("line %d: version must be the integer %d", v.Line, SchemaVersion)
	}
	if n != SchemaVersion {
		return fmt.Errorf("line %d: unsupported configuration version %d (this release supports %d)", v.Line, n, SchemaVersion)
	}
	return nil
}

// parseDocument turns the bytes of one file into its root mapping, with
// ${VARIABLE} references expanded, and returns the expanded values. The
// file must hold exactly one YAML document whose top level is a mapping.
//
// When the only problems are unset variables, it returns the root, the
// expanded values and an *unsetVariablesError: its keys and the scalars
// without those references can still be checked; the values that hold
// them stay unexpanded (B-050). On any other error the root is nil.
func parseDocument(data []byte, lookup LookupEnv) (*yaml.Node, []string, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil, errors.New("file is empty")
		}
		return nil, nil, err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, nil, errors.New("multiple YAML documents are not allowed")
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, nil, errors.New("the top level must be a mapping (key: value)")
	}
	root := doc.Content[0]
	if err := checkStructure(root); err != nil {
		return nil, nil, err
	}
	secrets, err := expandNode(root, lookup)
	if err != nil {
		if errors.As(err, new(*unsetVariablesError)) {
			return root, secrets, err
		}
		return nil, nil, err
	}
	return root, secrets, nil
}
