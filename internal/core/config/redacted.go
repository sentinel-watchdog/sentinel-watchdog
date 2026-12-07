package config

import (
	"slices"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/redact"
)

// RedactText masks in s every value of the configuration that may be
// secret: the environment values expanded in any file read, webhook URLs
// and header values. Text from outside the core (a module's error) passes
// through it before it is logged: modules may quote what they were given.
func (c *Config) RedactText(s string) string {
	return redact.Text(s, c.Secrets()...)
}

// Secrets returns what RedactText masks, longest first, in every form it
// masks (as written and quoted). A caller that has secrets of its own
// masks them together with these in one redact.Text pass: two passes in
// a row would leave the rest of a secret that contains another (review
// 3b-2 R4).
func (c *Config) Secrets() []string {
	secrets := slices.Clone(c.secrets)
	for _, ch := range c.Notifications.Channels {
		secrets = append(secrets, ch.URL)
		for _, v := range ch.Headers {
			secrets = append(secrets, v)
		}
	}
	return secretForms(secrets)
}

// RedactProblems returns a copy of ps with what RedactText masks masked in
// the messages and paths, for problems that come from outside the core (a
// module's). ps itself is left alone: its owner may still hold it.
func (c *Config) RedactProblems(ps []Problem) []Problem {
	out := slices.Clone(ps)
	for i := range out {
		out[i].Message = c.RedactText(out[i].Message)
		out[i].Path = c.RedactText(out[i].Path)
	}
	return out
}

// Redacted returns a copy of the core configuration that is safe to print
// (`sentinelctl config show`): webhook URLs keep only scheme and host, and
// header values are masked except for well-known safe headers.
//
// Module sections are not included: each module renders its own
// configuration with its own redaction rules.
func (c *Config) Redacted() *Config {
	out := &Config{
		Daemon:      c.Daemon,
		Files:       slices.Clone(c.Files),
		Warnings:    slices.Clone(c.Warnings),
		IgnoredDirs: slices.Clone(c.IgnoredDirs),
	}
	out.Notifications.Core = Route{
		Channels: slices.Clone(c.Notifications.Core.Channels),
		Events:   slices.Clone(c.Notifications.Core.Events),
	}
	out.Notifications.Channels = make([]Channel, len(c.Notifications.Channels))
	// What is shown (the host, the safe headers) is masked too when it holds
	// an environment value: the values the configuration expanded are
	// secrets by default (F8, 3e-6b). Header values and URLs written in the
	// file are not in this list: they are masked by the rules above, and
	// listing them would hide the safe headers they were meant to keep.
	env := secretForms(c.secrets)
	for i, ch := range c.Notifications.Channels {
		ch = ch.clone()
		ch.URL = redact.Text(redact.WebhookURL(ch.URL), env...)
		ch.Headers = redact.Headers(ch.Headers)
		for k, v := range ch.Headers {
			ch.Headers[k] = redact.Text(v, env...)
		}
		out.Notifications.Channels[i] = ch
	}
	return out
}
