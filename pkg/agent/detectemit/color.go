package detectemit

import "os"

// ANSI color codes used to make detection lines stand out from Versus's own
// error and info logs in the terminal. Disabled when stdout is not a
// terminal or NO_COLOR is set, the same rule the agent's own lines follow.
var (
	colorGreen = "\033[32m"
	colorReset = "\033[0m"
)

func init() {
	if os.Getenv("NO_COLOR") != "" {
		colorGreen = ""
		colorReset = ""
		return
	}
	fi, err := os.Stdout.Stat()
	if err != nil || (fi.Mode()&os.ModeCharDevice) == 0 {
		colorGreen = ""
		colorReset = ""
	}
}

func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return truncateUTF8(s, n) + "…"
}
