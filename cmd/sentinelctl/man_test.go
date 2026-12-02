package main

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// manPage is the manual page shipped in the packages (B-051).
const manPage = "../../packaging/man/sentinelctl.8"

// Every command and flag of the usage is documented in the manual page, and
// the page names every exit code: a new one without an entry fails.
func TestManPageCoversCommands(t *testing.T) {
	data, err := os.ReadFile(manPage)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	// A command line of the usage: two spaces, then words up to the first
	// flag, argument or description; "a|b" names two commands.
	line := regexp.MustCompile(`(?m)^  ([a-z]+(?: [a-z|]+)?)(?: |$)`)
	var commands []string
	for _, m := range line.FindAllStringSubmatch(usage, -1) {
		words := strings.Fields(m[1])
		if len(words) == 1 {
			commands = append(commands, words[0])
			continue
		}
		for _, sub := range strings.Split(words[1], "|") {
			commands = append(commands, words[0]+" "+sub)
		}
	}
	if len(commands) < 10 {
		t.Fatalf("parsed %d commands from the usage: %v", len(commands), commands)
	}
	entries := section(lines, "COMMANDS")
	for _, c := range commands {
		// ".B status", or ".BI "supervisor logs" " name"" with an argument.
		if !slices.Contains(entries, ".B "+c) && !hasEntry(entries, `.BI "`+c+`"`) {
			t.Errorf("%s has no entry for %q", manPage, c)
		}
	}
	// A flag is the whole token after "[-": "-config-file" is not "-config".
	for _, f := range regexp.MustCompile(`\[-([^\s\]]+)`).FindAllStringSubmatch(usage, -1) {
		if flags := section(lines, "FLAGS"); !hasEntry(flags, `.B \-`+f[1]) && !hasEntry(flags, `.BI \-`+f[1]) {
			t.Errorf("%s has no entry for -%s", manPage, f[1])
		}
	}
	for _, code := range []int{exitOK, exitFailure, exitUsage, exitUndecided} {
		if entry := ".IP " + strconv.Itoa(code); !slices.Contains(section(lines, "EXIT STATUS"), entry) {
			t.Errorf("%s has no line %q for exit code %d", manPage, entry, code)
		}
	}
}

// hasEntry reports whether a line is entry, or entry followed by its
// argument (".BI \-socket " path"").
func hasEntry(lines []string, entry string) bool {
	return slices.ContainsFunc(lines, func(l string) bool { return l == entry || strings.HasPrefix(l, entry+" ") })
}

// section returns the lines of the page's section .SH name, up to the next
// .SH: an entry counts only where it belongs.
func section(lines []string, name string) []string {
	start := slices.Index(lines, ".SH "+name)
	if start < 0 {
		return nil
	}
	end := slices.IndexFunc(lines[start+1:], func(l string) bool { return strings.HasPrefix(l, ".SH ") })
	if end < 0 {
		return lines[start+1:]
	}
	return lines[start+1 : start+1+end]
}
