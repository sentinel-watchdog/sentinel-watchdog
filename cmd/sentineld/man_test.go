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
const manPage = "../../packaging/man/sentineld.8"

// Every flag sentineld accepts is documented in its manual page, and the
// page names every exit code: a new flag or code without an entry fails.
func TestManPageCoversFlags(t *testing.T) {
	data, err := os.ReadFile(manPage)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	var usage strings.Builder
	if code := run([]string{"-h"}, &usage, &usage); code != exitOK {
		t.Fatalf("-h: exit %d", code)
	}
	flags := regexp.MustCompile(`(?m)^  -(\S+)`).FindAllStringSubmatch(usage.String(), -1)
	if len(flags) == 0 {
		t.Fatalf("no flag in the usage:\n%s", usage.String())
	}
	for _, f := range flags {
		if options := section(lines, "OPTIONS"); !hasEntry(options, `.B \-`+f[1]) && !hasEntry(options, `.BI \-`+f[1]) {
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
// argument (".BI \-config " file"").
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
