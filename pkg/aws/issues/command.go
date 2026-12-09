package issues

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxCommandBytes bounds a step's command. A command over it is dropped
// whole, never cut: a cut command runs something else.
const MaxCommandBytes = 1024

// commandSlot marks where a value goes in a command format.
const commandSlot = "{}"

// ShellQuote single-quotes one value from AWS or a user (a name, a tag, an
// ARN) for a POSIX shell, so no character in it is read by the shell:
// semicolons, backticks, $(), globs and spaces stay part of the value. ok
// is false for a value no quoting makes safe to copy: one with a control
// character, a line break or a hidden format character, or one that is not
// valid UTF-8.
func ShellQuote(value string) (quoted string, ok bool) {
	if !safeCommandText(value) {
		return "", false
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'", true
}

// CommandStep is a step whose command is built from format, a fixed
// command with one {} per value, and the values, each shell-quoted. When a
// value can't be quoted safely, or the command is over MaxCommandBytes,
// the step drops the command whole and shows console, the console path,
// instead. A format whose slots don't match the values is a bug in the
// rule and panics, so a rule's table test catches it.
func CommandStep(text, console, format string, values ...string) Step {
	if count := strings.Count(format, commandSlot); count != len(values) {
		panic(fmt.Sprintf("issues: command format %q has %d slots for %d values", format, count, len(values)))
	}
	step := Step{Text: text, Console: console}
	var command strings.Builder
	rest := format
	for _, value := range values {
		quoted, ok := ShellQuote(value)
		if !ok {
			return step
		}
		before, after, _ := strings.Cut(rest, commandSlot)
		command.WriteString(before)
		command.WriteString(quoted)
		rest = after
	}
	command.WriteString(rest)
	if command.Len() > MaxCommandBytes || !safeCommandText(command.String()) {
		return step
	}
	step.Command = command.String()
	return step
}

// CommandShowable reports whether a step's command can be shown as it is:
// at most limit bytes (zero for MaxCommandBytes), valid UTF-8, and free of
// control, line-break and hidden format characters. A command that is not
// showable is left to the issue page, never cut or changed.
func CommandShowable(command string, limit int) bool {
	if limit <= 0 {
		limit = MaxCommandBytes
	}
	return command != "" && len(command) <= limit && safeCommandText(command)
}

// safeCommandText reports whether text holds no control, line-break or
// hidden format character, so what is copied is what is shown.
func safeCommandText(text string) bool {
	if !utf8.ValidString(text) {
		return false
	}
	for _, r := range text {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return false
		}
	}
	return true
}
