package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/elk-work/rein/internal/adapter"
)

// An ask the builder sees leads with one plain sentence of what the call
// does and why, in their terms, and carries the command or tool under it:
// "<sentence>\n\n<command>". The app shows the first paragraph and puts the
// rest under Details (Nathanael, 2026-12-07: "A user never wants to see
// this. This is way too technical.").

// askDescribeURL and askDescribeModel are where an opencode build's ask is
// put into words, on its own OpenRouter key; a test swaps the URL.
var (
	askDescribeURL   = "https://openrouter.ai/api/v1/chat/completions"
	askDescribeModel = "anthropic/claude-haiku-5.5"
)

const askDescribeTimeout = 3 * time.Second

// shownKinds are the asks whose command the builder sees on the card itself,
// whole, under a sentence no agent wrote: what leaves this Mac or this
// project, or deletes what was there. An unknown ask joins them by its effect
// when its word scan says it sends (cardKind); one that does not takes the
// sentence by kind with the command under Details. Only install and network
// carry the agent's or the model's sentence (the security reviews of
// rein#129, and Nathanael: "A user never wants to see this").
var shownKinds = map[string]bool{"push": true, "upload": true, "outside": true, "delete": true}

// askBody is the ask as the builder reads it: the sentence, a blank line,
// then the command, which the app puts under Details. For shownKinds there
// is no blank line, so the app shows the command on the card.
func askBody(sentence string, p *adapter.PermissionRequest) string {
	if shownKinds[cardKind(p)] {
		return sentence + "\n" + fullCommand(p)
	}
	return sentence + "\n\n" + orDefault(p.Summary, p.Tool)
}

// fullCommand is the call as a shell runs it, all of it on one line: the
// input's command, never the one-line, 200-character summary, with each
// newline shown as " ⏎ ".
func fullCommand(p *adapter.PermissionRequest) string {
	var in struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(p.Input, &in)
	cmd := orDefault(in.Command, orDefault(p.Summary, p.Tool))
	return strings.Join(strings.Split(strings.TrimSpace(strings.ReplaceAll(cmd, "\r\n", "\n")), "\n"), " ⏎ ")
}

// askSentence is the ask's plain sentence: for shownKinds always the one by
// kind, never the agent's; otherwise the agent's own (Claude Code's Bash
// description), else one from a cheap model on the build's OpenRouter key,
// else the one by kind. Whatever is not plain is not used.
func askSentence(ctx context.Context, p *adapter.PermissionRequest, key, about string, redact func(string) string) string {
	if k := cardKind(p); shownKinds[k] || k == "unknown" {
		return askFallback(k)
	}
	if s := plainSentence(p.Plain); s != "" {
		return s
	}
	if key != "" {
		if s := plainSentence(describeAsk(ctx, key, about, redact(orDefault(p.Summary, p.Tool)))); s != "" {
			return s
		}
	}
	return askFallback(p.Kind)
}

// cardKind is the kind the card speaks for: an ask that sends, by what it
// sends, unless its own kind already says so; any other, its own.
func cardKind(p *adapter.PermissionRequest) string {
	if p.Sends != "" && !shownKinds[p.Kind] {
		return p.Sends // an unknown ask, or a network one that posts (curl -X POST)
	}
	return p.Kind
}

// askFallback is the plain sentence by kind, when nothing better came.
func askFallback(kind string) string {
	switch kind {
	case "install":
		return "Install something this project needs."
	case "network":
		return "Look something up on the internet."
	case "push":
		return "Sends your work to GitHub."
	case "upload":
		return "Sends files from this Mac to the internet."
	case "delete":
		return "Deletes files that were here before this build."
	case "outside":
		return "Changes something outside this project."
	case "unknown":
		// Not the second line's sentence (askWhy), or the card says it twice.
		return "Run a command Elk can't check."
	}
	return "Run a command in this project."
}

// plainSentence is s as the ask's sentence, or "" when it is not plain: one
// short line with no command, path or flag in it.
func plainSentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || utf8.RuneCountInString(s) > 100 || len(strings.Fields(s)) < 2 ||
		strings.ContainsAny(s, "\n`/\\$|<>{}[]~*=_") || strings.Contains(s, "--") || strings.Contains(s, "&&") {
		return ""
	}
	for _, w := range strings.Fields(s) {
		// A flag, or a file name (package.json).
		if strings.HasPrefix(w, "-") || strings.Contains(strings.TrimRight(w, ".!?,;:)"), ".") {
			return ""
		}
	}
	r, n := utf8.DecodeRuneInString(s)
	s = string(unicode.ToUpper(r)) + s[n:]
	if !strings.ContainsAny(s[len(s)-1:], ".!?") {
		s += "."
	}
	return s
}

// describeAsk asks the model for the sentence, within askDescribeTimeout.
// Any failure is "": the caller falls back. The key goes in the header
// alone and nothing here logs.
func describeAsk(ctx context.Context, key, about, command string) string {
	ctx, cancel := context.WithTimeout(ctx, askDescribeTimeout)
	defer cancel()
	prompt := "A coding agent is building this for a person who is not technical:\n" + about +
		"\n\nIt wants to run:\n" + command +
		"\n\nSay what this does and why, for that person, in one sentence under 12 words. " +
		"No code, commands, file names, paths or flags. Reply with the sentence only."
	blob, _ := json.Marshal(map[string]any{
		"model": askDescribeModel, "max_tokens": 40,
		"messages": []map[string]string{{"role": "user", "content": prompt}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, askDescribeURL, bytes.NewReader(blob))
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&out) != nil || len(out.Choices) == 0 {
		return ""
	}
	return strings.Trim(strings.TrimSpace(out.Choices[0].Message.Content), "\"")
}
