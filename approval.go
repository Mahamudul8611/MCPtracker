package main

// What an approval card shows, and what was decided during one task.
//
// The card is the protection that counts, so it must hold everything that will
// run. Nothing is shortened here: a request too large to read on a card is
// refused instead (tooLargeToShow), and characters that a browser would hide
// or reorder are written out.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

const (
	// maxApprovalText is the most text one card shows, in characters.
	maxApprovalText = 200_000
	// maxApprovalRequest is the largest request the approval hook sends on.
	maxApprovalRequest = 1 << 20

	decisionTooLarge = "too_large"
)

func tooLargeToShow(s string) bool { return utf8.RuneCountInString(s) > maxApprovalText }

// visibleText writes out characters that are invisible or change the order of
// the text around them, such as U+202E, so a command can't look different from
// what it is. Line breaks and tabs stay as they are.
func visibleText(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\r\n", "\n")
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t' || r == ' ':
			b.WriteRune(r)
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), unicode.Is(unicode.Z, r), r == '\u3164', r == '\uFFA0', r == '\u115F', r == '\u1160', r == '\u2800':
			fmt.Fprintf(&b, "⟨U+%04X⟩", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ellipsis shortens text for the live feed and logs, and says so.
func ellipsis(s string, n int) string {
	if c := clip(s, n); c != s {
		return c + "…"
	}
	return s
}

// ---------- one task's decisions ----------

// taskRun is one AI dispatch: what the operator asked for, and how many of its
// steps they approved or did not approve.
type taskRun struct {
	task     string
	approved atomic.Int32
	denied   atomic.Int32
}

type taskRunKey struct{}

func withTaskRun(ctx context.Context, t *taskRun) context.Context {
	return context.WithValue(ctx, taskRunKey{}, t)
}

func taskRunFrom(ctx context.Context) *taskRun {
	if t, ok := ctx.Value(taskRunKey{}).(*taskRun); ok {
		return t
	}
	return &taskRun{}
}

// Outcomes of an AI task, kept next to its status. A task that failed or had a
// step refused goes back to "pending" with one of these, never to "complete".
const (
	outcomeRunning = "running" // an AI is working on it right now
	outcomeFailed  = "failed"
	outcomeDenied  = "denied"  // no step was approved
	outcomePartial = "partial" // some steps were approved, some were not
)

func (t *taskRun) outcome() string {
	switch {
	case t.denied.Load() == 0:
		return ""
	case t.approved.Load() == 0:
		return outcomeDenied
	}
	return outcomePartial
}

func notApprovedNote(n int32) string {
	if n == 1 {
		return "\n\n(1 step was not approved and did not run.)"
	}
	return fmt.Sprintf("\n\n(%d steps were not approved and did not run.)", n)
}

// ---------- card text ----------

// commandSummary is the card text for the run_command tool.
func commandSummary(command, reason, folder string) string {
	s := "Command (" + shellName() + "): " + command
	if reason != "" {
		s += "\n(" + reason + ")"
	}
	return s + "\nFolder: " + folder
}

// summarizeToolCall turns a Claude Code tool call into the text shown on the
// approval card: what will run first, then every other field of the call, so
// nothing about it stays hidden.
func summarizeToolCall(tool string, input map[string]any) string {
	shown := map[string]bool{}
	s := func(k string) string {
		v, ok := input[k].(string)
		if ok {
			shown[k] = true
		}
		return v
	}
	var out string
	switch tool {
	case "Bash", "PowerShell":
		out = tool + ": " + s("command")
		if d := s("description"); d != "" {
			out += "\n(" + d + ")"
		}
	case "Write":
		out = "Write file: " + s("file_path") + "\n" + s("content")
	case "Edit":
		out = "Edit file: " + s("file_path") + editText(s("old_string"), s("new_string"))
	case "MultiEdit":
		out = "Edit file: " + s("file_path")
		if edits, ok := input["edits"].([]any); ok {
			shown["edits"] = true
			for i, e := range edits {
				m, _ := e.(map[string]any)
				oldS, okOld := m["old_string"].(string)
				newS, okNew := m["new_string"].(string)
				rest := map[string]any{}
				for k, v := range m {
					if (k != "old_string" || !okOld) && (k != "new_string" || !okNew) {
						rest[k] = v
					}
				}
				out += fmt.Sprintf("\nEdit %d of %d:", i+1, len(edits)) + editText(oldS, newS) + otherFields(rest, nil)
				if m == nil {
					out += "\n" + jsonText(e)
				}
			}
		}
	case "NotebookEdit":
		out = "Edit notebook: " + s("notebook_path") + "\n" + s("new_source")
	case "WebFetch":
		out = "Fetch web page: " + s("url")
	case "WebSearch":
		out = "Web search: " + s("query")
	default:
		out = tool
	}
	return out + otherFields(input, shown)
}

func editText(oldS, newS string) string {
	return "\n--- replace this ---\n" + oldS + "\n--- with this ---\n" + newS + "\n--- end ---"
}

func otherFields(input map[string]any, shown map[string]bool) string {
	keys := make([]string, 0, len(input))
	for k := range input {
		if !shown[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := ""
	for _, k := range keys {
		out += "\n" + k + ": " + jsonText(input[k])
	}
	return out
}

func jsonText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // "&&" stays readable
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	return strings.TrimSpace(b.String())
}
