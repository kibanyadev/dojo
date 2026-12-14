package checks

import (
	"fmt"
	"path"
	"strings"
)

// DefendFallback is the question for a slot the diff and the authored list leave empty.
const DefendFallback = "Describe what you did and why."

const (
	defendQuestions = 3
	maxQuestion     = 300
)

// DefendQuestions is the defend template of R81: one question per changed watch path, in watch order, up to three, from
// that path's first change; the rest come from the authored list in order. It always returns three questions of at
// most 300 characters. Changes are the checker's parsed answer, so entry paths are already sanitized.
func DefendQuestions(changes []Change, watch, authored []string) []string {
	inWatch := make(map[string]bool, len(watch))
	for _, p := range watch {
		inWatch[p] = true
	}
	seen := map[string]bool{}
	out := make([]string, 0, defendQuestions)
	for _, c := range changes {
		owner := c.Path
		if !inWatch[owner] {
			owner = path.Dir(owner)
		}
		if seen[owner] || len(out) == defendQuestions {
			continue
		}
		seen[owner] = true
		out = append(out, clampQuestion(changeQuestion(c)))
	}
	for i := 0; len(out) < defendQuestions; i++ {
		q := DefendFallback
		if i < len(authored) && authored[i] != "" {
			q = clampQuestion(authored[i])
		}
		out = append(out, q)
	}
	return out
}

func changeQuestion(c Change) string {
	switch c.Kind {
	case ChangeChanged:
		switch {
		case c.From > 0 && c.To > c.From:
			return fmt.Sprintf("Why did you change %s (lines %d to %d)?", c.Path, c.From, c.To)
		case c.From > 0:
			return fmt.Sprintf("Why did you change %s (line %d)?", c.Path, c.From)
		}
		return fmt.Sprintf("Why did you change %s?", c.Path)
	case ChangeAdded:
		if dir, name, ok := cutLast(c.Path); ok && strings.HasPrefix(dir, "/etc/systemd/system/") && strings.HasSuffix(dir, ".wants") && !strings.Contains(dir[len("/etc/systemd/system/"):], "/") {
			return "Why did you enable " + name + "?"
		}
		return "Why did you add " + c.Path + "?"
	case ChangeRemoved:
		return "Why did you remove " + c.Path + "?"
	case ChangeMode:
		return "Why did you change the permissions of " + c.Path + "?"
	case ChangeOwner:
		return "Why did you change the owner of " + c.Path + "?"
	}
	return "Why did you replace " + c.Path + " with a different kind of file?"
}

func clampQuestion(q string) string {
	if r := []rune(q); len(r) > maxQuestion {
		return string(r[:maxQuestion-1]) + "…"
	}
	return q
}
