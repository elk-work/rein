package secretenv_test

import (
	"encoding/json"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/elk-work/rein/internal/secretenv"
)

func TestFilterKeepsOnlySystemVariables(t *testing.T) {
	in := []string{
		"PATH=/usr/bin", "HOME=/Users/me", "LANG=en_US.UTF-8", "LC_ALL=C", "TMPDIR=/tmp",
		"SSH_AUTH_SOCK=/tmp/agent", "HTTPS_PROXY=http://proxy:3128",
		"SUPABASE_SERVICE_ROLE_KEY=nope", "AWS_SECRET_ACCESS_KEY=nope", "GITHUB_TOKEN=nope",
		"OPENAI_API_KEY=nope", "REIN_KEYRING=file", "NOEQUALS", "=C:=C:\\dir",
	}
	got := secretenv.Filter(in)
	want := []string{
		"PATH=/usr/bin", "HOME=/Users/me", "LANG=en_US.UTF-8", "LC_ALL=C", "TMPDIR=/tmp",
		"SSH_AUTH_SOCK=/tmp/agent", "HTTPS_PROXY=http://proxy:3128",
	}
	if !slices.Equal(got, want) {
		t.Errorf("Filter =\n%v\nwant\n%v", got, want)
	}
}

func TestInheritedIsCaseInsensitiveOnlyOnWindows(t *testing.T) {
	if !secretenv.Inherited("SystemRoot") && runtime.GOOS == "windows" {
		t.Error("SystemRoot is not inherited on Windows")
	}
	if secretenv.Inherited("path") && runtime.GOOS != "windows" {
		t.Error("lower-case path is a different variable off Windows")
	}
	for _, name := range []string{"PATH", "HOME", "LC_CTYPE"} {
		if !secretenv.Inherited(name) {
			t.Errorf("%s is not inherited", name)
		}
	}
	for _, name := range []string{"GITHUB_TOKEN", "ANTHROPIC_API_KEY", "SUPABASE_ACCESS_TOKEN", "AWS_PROFILE"} {
		if secretenv.Inherited(name) {
			t.Errorf("%s is inherited by a scoped run", name)
		}
	}
}

func TestRedactorReplacesEveryValueWithItsName(t *testing.T) {
	r := secretenv.NewRedactor(map[string]string{
		"POSTHOG_API_KEY": "phc_abcdefghijklmnop",
		"EMPTY":           "",
	})
	in := "key=phc_abcdefghijklmnop, again phc_abcdefghijklmnop."
	want := "key=[redacted:POSTHOG_API_KEY], again [redacted:POSTHOG_API_KEY]."
	if got := r.String(in); got != want {
		t.Errorf("String = %q, want %q", got, want)
	}
	if got := string(r.Bytes([]byte(in))); got != want {
		t.Errorf("Bytes = %q, want %q", got, want)
	}
	if got := r.String("nothing secret here"); got != "nothing secret here" {
		t.Errorf("text with no value changed: %q", got)
	}
}

func TestRedactorReplacesTheLongerValueFirst(t *testing.T) {
	r := secretenv.NewRedactor(map[string]string{
		"SHORT": "abcdefgh",
		"LONG":  "abcdefgh-and-more-0123",
	})
	if got := r.String("x abcdefgh-and-more-0123 y abcdefgh z"); got != "x [redacted:LONG] y [redacted:SHORT] z" {
		t.Errorf("got %q — a value containing another must go whole", got)
	}
}

func TestRedactorCatchesAValueInsideJSON(t *testing.T) {
	value := `p"ss<w>rd\&more`
	r := secretenv.NewRedactor(map[string]string{"TOKEN": value})
	line, _ := json.Marshal(map[string]string{"text": "it is " + value})
	got := string(r.Bytes(line))
	if strings.Contains(got, "ss") && strings.Contains(got, "rd") && !strings.Contains(got, "[redacted:TOKEN]") {
		t.Fatalf("the JSON-escaped value survived: %s", got)
	}
	if !json.Valid([]byte(got)) {
		t.Errorf("redaction broke the JSON: %s", got)
	}
}

func TestANilRedactorIsANoOp(t *testing.T) {
	var r *secretenv.Redactor
	if !r.Empty() || r.String("x") != "x" || string(r.Bytes([]byte("x"))) != "x" {
		t.Error("a nil redactor is not a no-op")
	}
}

func TestFilterPassesNamedVariablesButNeverAMeteredKey(t *testing.T) {
	in := []string{"PATH=/bin", "SENTRY_ORG=elk", "STRAY=x", "ANTHROPIC_API_KEY=k", "XAI_API_KEY=k", "DEVELOPER_DIR=/x"}
	got := secretenv.Filter(in, "SENTRY_ORG", "ANTHROPIC_API_KEY")
	want := []string{"PATH=/bin", "SENTRY_ORG=elk", "DEVELOPER_DIR=/x"}
	if !slices.Equal(got, want) {
		t.Errorf("Filter = %v; want %v", got, want)
	}
	for _, name := range secretenv.MeteredNames() {
		if !secretenv.Metered(name) {
			t.Errorf("%s is listed but not matched", name)
		}
	}
	if secretenv.Metered("POSTHOG_API_KEY") {
		t.Error("an ordinary credential read as metered")
	}
}

// Answer 6 (Elk V2): a build's Changes and asks also pass a scan for common
// key formats, whatever secrets the queue holds.
func TestKeyScanMasksCommonKeyFormats(t *testing.T) {
	r := (*secretenv.Redactor)(nil).WithKeyScan()
	if r.Empty() {
		t.Fatal("a scanning redactor reports itself empty, so callers skip it")
	}
	for _, leak := range []string{
		"AKIAIOSFODNN7EXAMPLE",
		"sk-ant-api03-abcdefghijklmnopqrstuvwxyz012345",
		"sk-abcdefghijklmnopqrstuvwxyz0123456789AB",
		"ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"github_pat_11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyz",
		"xoxb-123456789012-abcdefghijkl",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----",
	} {
		got := r.String("+const k = \"" + leak + "\"\n")
		if strings.Contains(got, leak) || !strings.Contains(got, "[redacted:") {
			t.Errorf("%q not masked: %q", leak, got)
		}
	}
	for _, line := range []string{"+STRIPE_KEY=sk_live_51Habc", "DB_PASSWORD=hunter22", "export GH_TOKEN=abc123def",
		"APP_SECRET=\"s3cr3t value\"", "PASSWORD=x"} {
		got := r.String(line)
		name := line[strings.LastIndexAny(line[:strings.Index(line, "=")], " +")+1 : strings.Index(line, "=")]
		if !strings.Contains(got, name+"=") || !strings.Contains(got, "[redacted:") {
			t.Errorf("%q → %q, want the name kept and the value masked", line, got)
		}
	}
	for _, clean := range []string{"API_KEY=", "API_KEY=\n", "pass the token to the client", "sk-short", "MONKEY=banana", "const THEME_KEY = 'theme'",
		"the-ask-policy-reads-every-segment-of-a-long-command-name"} {
		if got := r.String(clean); got != clean {
			t.Errorf("%q was changed to %q", clean, got)
		}
	}
	// Literal values still apply alongside the scan.
	lit := secretenv.NewRedactor(map[string]string{"MY_VALUE": "plainvalue123"}).WithKeyScan()
	if got := lit.String("x plainvalue123 AKIAIOSFODNN7EXAMPLE"); strings.Contains(got, "plainvalue123") || strings.Contains(got, "AKIA") {
		t.Errorf("got %q", got)
	}
	if got := string(lit.Bytes([]byte("AKIAIOSFODNN7EXAMPLE"))); strings.Contains(got, "AKIA") {
		t.Errorf("Bytes did not scan: %q", got)
	}
	if secretenv.NewRedactor(nil).String("AKIAIOSFODNN7EXAMPLE") != "AKIAIOSFODNN7EXAMPLE" {
		t.Error("a redactor without the scan scans")
	}
}
