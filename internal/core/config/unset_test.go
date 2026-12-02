package config

import (
	"errors"
	"testing"
)

// B-050: a configuration whose only problems are unset ${VARIABLE}
// references cannot be judged by a process that lacks the service's
// environment (a package manager's hook); one with any other problem is
// refused whatever the variables hold. Problems that do not depend on a
// value are still found in a document whose expansion failed.
func TestLoadOnlyUnsetVariables(t *testing.T) {
	const enabled = "version: 1\nmodules:\n  alpha: {enabled: true}\n"
	tests := []struct {
		name  string
		files map[string]string
		only  bool
		want  []string // a problem containing each, when set
	}{
		{"one unset variable", map[string]string{"sentinel.yaml": "version: 1\ndaemon:\n  state_dir: ${NOPE}\n"},
			true, []string{`"NOPE" is not set`, "line 3"}},
		{"two unset variables", map[string]string{"sentinel.yaml": "version: 1\ndaemon:\n  state_dir: ${A}\n  socket: ${B}\n"},
			true, nil},
		// Review 3e-4 R1: a version from the environment is a value like any
		// other, undecided without it.
		{"unset version", map[string]string{"sentinel.yaml": "version: ${SCHEMA_VERSION}\n"},
			true, []string{`"SCHEMA_VERSION" is not set`}},
		// Re-review 3e-4 R2: a quoted version stays a string whatever it holds.
		{"unset quoted version", map[string]string{"sentinel.yaml": "version: \"${SCHEMA_VERSION}\"\n"},
			false, []string{"version must be the integer 1"}},
		{"unset version in a module file", map[string]string{"sentinel.yaml": enabled, "alpha/10-a.yaml": "version: ${V}\nvalue: 1\n"},
			true, nil},
		// Review 3e-4 codex R1: keys a custom decoder or the registry checks.
		{"unset and an unknown route key", map[string]string{"sentinel.yaml": "version: 1\ndaemon:\n  state_dir: ${NOPE}\nnotifications:\n  core: {chanels: []}\n"},
			false, []string{`line 5: unknown field "chanels" in a route`}},
		{"unset and an unknown module", map[string]string{"sentinel.yaml": "version: 1\ndaemon:\n  state_dir: ${NOPE}\nmodules:\n  suprevisor: {enabled: true}\n"},
			false, []string{"modules.suprevisor", `unknown module "suprevisor"`}},
		{"unset, known module and route", map[string]string{"sentinel.yaml": "version: 1\ndaemon:\n  state_dir: ${NOPE}\nnotifications:\n  core: {channels: []}\nmodules:\n  alpha: {enabled: true}\n"},
			true, nil},
		// Re-review 3e-4 R3: a module key written as an alias is the name it
		// points to.
		{"unset, module key through an alias", map[string]string{"sentinel.yaml": "version: 1\ndaemon:\n  state_dir: ${DIR}\n  access: {operator_group: &name alpha}\nmodules:\n  ? *name\n  : {enabled: false}\n"},
			true, nil},
		{"unset, unknown module through an alias", map[string]string{"sentinel.yaml": "version: 1\ndaemon:\n  state_dir: ${DIR}\n  access: {operator_group: &alpha typo}\nmodules:\n  ? *alpha\n  : {enabled: false}\n"},
			false, []string{`unknown module "typo"`}},
		// Review 3e-4 S3, T4: a refused central value beside an unset module value.
		{"unset in a module file, a bad central value", map[string]string{
			"sentinel.yaml":   "version: 1\ndaemon: {log: {level: verbose}}\nmodules:\n  alpha: {enabled: true}\n",
			"alpha/10-a.yaml": "version: 1\nvalue: ${NOPE}\n"},
			false, []string{"daemon.log.level"}},
		{"unset and an unknown top-level key", map[string]string{"sentinel.yaml": "version: 1\nsettings: {}\ndaemon:\n  state_dir: ${NOPE}\n"},
			false, []string{`line 2: unknown field "settings"`}},
		{"unset and an unknown nested key", map[string]string{"sentinel.yaml": "version: 1\ndaemon:\n  sockets: /x\n  state_dir: ${NOPE}\n"},
			false, []string{`line 3: unknown field "sockets"`}},
		{"unset and an unsupported version", map[string]string{"sentinel.yaml": "version: 2\ndaemon:\n  state_dir: ${NOPE}\n"},
			false, []string{"unsupported configuration version 2"}},
		{"unset and an invalid name", map[string]string{"sentinel.yaml": "version: 1\ndaemon:\n  state_dir: ${A}\n  socket: ${1X}\n"},
			false, []string{"invalid variable name"}},
		{"unset and an invalid name in one value", map[string]string{"sentinel.yaml": "version: 1\ndaemon:\n  state_dir: \"${A}/${1X}\"\n"},
			false, []string{"invalid variable name", `"A" is not set`}},
		{"unset in a module file", map[string]string{"sentinel.yaml": enabled, "alpha/10-a.yaml": "version: 1\nvalue: ${NOPE}\n"},
			true, []string{"10-a.yaml", `"NOPE" is not set`}},
		{"unset in a module file with a bad version", map[string]string{"sentinel.yaml": enabled, "alpha/10-a.yaml": "version: 3\nvalue: ${NOPE}\n"},
			false, []string{"10-a.yaml", "unsupported configuration version 3"}},
		{"unset in one module file, another file broken", map[string]string{"sentinel.yaml": enabled,
			"alpha/10-a.yaml": "version: 1\nvalue: ${NOPE}\n", "alpha/20-b.yaml": "version: 1\nvalue: [\n"},
			false, []string{"20-b.yaml"}},
		{"no variable, a bad value", map[string]string{"sentinel.yaml": "version: 1\ndaemon: {log: {level: verbose}}\n"},
			false, []string{"daemon.log.level"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := load(t, tt.files, nil)
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("error = %v, want *ValidationError", err)
			}
			if got := ve.OnlyUnsetVariables(); got != tt.only {
				t.Errorf("OnlyUnsetVariables() = %v, want %v; problems:\n%v", got, tt.only, err)
			}
			if tt.want != nil {
				requireProblem(t, err, tt.want...)
			}
		})
	}
}

// A valid configuration has no ValidationError to ask; a nil one, or one
// with no problems, has no unset variable to blame.
func TestOnlyUnsetVariablesEmpty(t *testing.T) {
	var nilErr *ValidationError
	for _, ve := range []*ValidationError{nilErr, {}} {
		if ve.OnlyUnsetVariables() {
			t.Errorf("%#v: OnlyUnsetVariables() = true", ve)
		}
	}
}
