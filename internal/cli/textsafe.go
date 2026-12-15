package cli

import (
	"strings"
	"unicode"
)

// printable drops control and format characters from text the API or GitHub sends before it reaches the terminal.
func printable(s string) string {
	return strings.Map(printableRune, s)
}

func printableRune(r rune) rune {
	if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
		return -1
	}
	return r
}

// safeText is printable but keeps newlines, for messages that span lines.
func safeText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		return printableRune(r)
	}, s)
}

// SafeError is err's text with terminal control characters removed, for the final error line.
func SafeError(err error) string { return safeText(err.Error()) }
