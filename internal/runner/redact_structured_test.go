package runner

import (
	"encoding/json"
	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/secretenv"
	"strings"
	"testing"
)

func TestStructuredReportsRedactPathsModelsAndEscapedValues(t *testing.T) {
	value := "synthetic-key-with-\"quote\nand-newline"
	qr := &queueRunner{}
	qr.redact.Store(secretenv.NewRedactor(map[string]string{"ANTHROPIC_API_KEY": value}))
	p := elk.Progress{Files: []string{value + "/file"}, Usage: &elk.Usage{Model: value, Provider: value, CostUSD: 0.25}, Plan: []elk.PlanItem{{Content: value, Status: value}}}
	got := redactStructured(qr, p)
	if strings.Contains(got.Files[0], value) || got.Usage.Model == value || got.Plan[0].Status == value {
		t.Fatal("structured credential leaked")
	}
	if got.Usage.CostUSD != 0.25 {
		t.Fatal("redaction changed cost")
	}
	blob, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(blob), "synthetic-key") {
		t.Fatal("escaped credential leaked")
	}
}
