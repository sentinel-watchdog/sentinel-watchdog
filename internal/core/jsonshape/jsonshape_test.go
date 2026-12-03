package jsonshape

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestMissing(t *testing.T) {
	const v1 = `{"version":1,"modules":[{"name":"a","up":true},{"name":"b","pid":7}],` +
		`"events":[{"id":"1","x":1},{"id":"2","y":"z"}],"meta":{"k":null}}`
	tests := []struct {
		name string
		cur  string
		want []string
	}{
		{"same", v1, nil},
		{"member added", `{"version":1,"modules":[{"name":"a","up":true,"new":"x"},{"name":"b","pid":7}],` +
			`"events":[{"id":"9","x":2,"y":"w"}],"meta":{"k":null},"extra":[]}`, nil},
		{"member order and values differ", `{"meta":{"k":null},"events":[{"y":"q","x":3,"id":"7"}],` +
			`"modules":[{"pid":9,"name":"b"},{"up":false,"name":"a"}],"version":2}`, nil},
		{"top member removed", `{"modules":[{"name":"a","up":true},{"name":"b","pid":7}],"events":[{"id":"1","x":1,"y":"z"}],"meta":{"k":null}}`,
			[]string{"$.version number"}},
		{"kind changed", `{"version":"1","modules":[{"name":"a","up":true},{"name":"b","pid":7}],"events":[{"id":"1","x":1,"y":"z"}],"meta":{"k":null}}`,
			[]string{"$.version number"}},
		{"member of a named element lost", `{"version":1,"modules":[{"name":"a","up":true},{"name":"b"}],"events":[{"id":"1","x":1,"y":"z"}],"meta":{"k":null}}`,
			[]string{"$.modules[b].pid number"}},
		// Named elements are compared one by one: b's pid is not covered by a's.
		{"member moved to another named element", `{"version":1,"modules":[{"name":"a","up":true,"pid":7},{"name":"b"}],"events":[{"id":"1","x":1,"y":"z"}],"meta":{"k":null}}`,
			[]string{"$.modules[b].pid number"}},
		{"named element gone", `{"version":1,"modules":[{"name":"a","up":true}],"events":[{"id":"1","x":1,"y":"z"}],"meta":{"k":null}}`,
			[]string{"$.modules[b] object", "$.modules[b].name string", "$.modules[b].pid number"}},
		{"unnamed elements share their shape", `{"version":1,"modules":[{"name":"a","up":true},{"name":"b","pid":7}],"events":[{"id":"1","x":1}],"meta":{"k":null}}`,
			[]string{"$.events[].y string"}},
		{"empty array loses element shape", `{"version":1,"modules":[{"name":"a","up":true},{"name":"b","pid":7}],"events":[],"meta":{"k":null}}`,
			[]string{"$.events[] object", "$.events[].id string", "$.events[].x number", "$.events[].y string"}},
		// Whether elements are told apart by name is decided by the sample:
		// a name added later is an addition, not a new element.
		{"name added to unnamed elements", `{"version":1,"modules":[{"name":"a","up":true},{"name":"b","pid":7}],"events":[{"id":"1","x":1,"y":"z","name":"e"}],"meta":{"k":null}}`, nil},
		// A member whose name looks like a selector is not an element.
		{"literal key is not a named element", `{"version":1,"modules":[{"name":"a","up":true}],"modules[b]":{"name":"b","pid":7},"events":[{"id":"1","x":1,"y":"z"}],"meta":{"k":null}}`,
			[]string{"$.modules[b] object", "$.modules[b].name string", "$.modules[b].pid number"}},
		{"object became array", `{"version":1,"modules":[{"name":"a","up":true},{"name":"b","pid":7}],"events":[{"id":"1","x":1,"y":"z"}],"meta":[]}`,
			[]string{"$.meta object", "$.meta.k null"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Missing([]byte(v1), []byte(tt.cur))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("Missing = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMissingRefusesInvalidDocuments(t *testing.T) {
	for _, tt := range []struct{ old, cur string }{
		{`{"a":1`, `{}`},
		{`{}`, `{"a":1,"a":2}`},
		{"{\"a\":\"\xff\"}", `{}`},
	} {
		if _, err := Missing([]byte(tt.old), []byte(tt.cur)); err == nil {
			t.Errorf("Missing(%q, %q) accepted", tt.old, tt.cur)
		}
	}
}

func TestMissingFrom(t *testing.T) {
	sample := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(sample, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := MissingFrom(sample, []byte(`{"a":"1"}`)); err != nil || !slices.Equal(got, []string{"$.a number"}) {
		t.Errorf("MissingFrom = %q, %v", got, err)
	}
	if _, err := MissingFrom(filepath.Join(t.TempDir(), "none.json"), []byte(`{}`)); err == nil {
		t.Error("a missing sample passed")
	}
}
