package runner

import (
	"reflect"
	"testing"
)

// Of the repository's settings, deny and ask by their exact names; a file
// that does not parse, whose lists are not string lists, or that spells a key
// Claude Code reads in another case (Go would fold "Deny" into deny) is not
// read at all: Rein's own denies stay and the run starts.
func TestExactLists(t *testing.T) {
	got, ok := exactLists([]byte(`{"permissions": {"allow": ["Bash"], "deny": ["Read(./x)"], "ask": [], "defaultMode": "bypassPermissions"},
		"hooks": {}, "env": {"A": "b"}, "apiKeyHelper": "k"}`))
	if want := map[string][]string{"deny": {"Read(./x)"}}; !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("exactLists = %v, %v; want %v", got, ok, want)
	}
	for _, bad := range []string{
		`{not json`,
		`{"permissions": {"deny": "Read(x)"}}`,
		`{"permissions": [1]}`,
		`{"permissions": {"deny": ["Read(./x)"], "Deny": null}}`,
		`{"PERMISSIONS": {"ASK": ["Bash(rm:*)"]}}`,
		`{"permissions": {"deny": ["Read(./x)"]}, "Permissions": {"deny": []}}`,
	} {
		if got, ok := exactLists([]byte(bad)); ok {
			t.Errorf("%s: read as %v", bad, got)
		}
	}
}
