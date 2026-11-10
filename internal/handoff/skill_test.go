package handoff_test

import (
	"strings"
	"testing"

	"agentrepo/internal/handoff"
)

func TestEmbeddedSummarySkillCarriesFixedSectionsAndConstraints(t *testing.T) {
	document := string(handoff.SummarySkillDocument())
	if strings.TrimSpace(document) == "" {
		t.Fatal("embedded summary skill is empty")
	}
	position := -1
	for _, section := range handoff.SummarySections {
		next := strings.Index(document, section)
		if next < 0 {
			t.Fatalf("skill document lacks section %q", section)
		}
		if next <= position {
			t.Fatalf("section %q is out of order", section)
		}
		position = next
	}
	for _, constraint := range handoff.SummarySkillConstraints {
		if !strings.Contains(document, constraint) {
			t.Fatalf("skill document lacks constraint %q", constraint)
		}
	}
}

func TestEmbeddedSummarySkillVersionMatchesDocumentHash(t *testing.T) {
	document := handoff.SummarySkillDocument()
	if got, want := handoff.EmbeddedSummarySkillVersion(), handoff.SummarySkillVersion(document); got != want {
		t.Fatalf("version = %q, want %q", got, want)
	}
	if !handoff.ValidSHA256(handoff.EmbeddedSummarySkillVersion()) {
		t.Fatalf("version is not a SHA-256 digest: %q", handoff.EmbeddedSummarySkillVersion())
	}
}

func TestSummaryReportValidation(t *testing.T) {
	valid := handoff.Summary{
		SHA256:               strings.Repeat("a", 64),
		Bytes:                120,
		TokensEstimated:      30,
		SkillVersion:         strings.Repeat("b", 64),
		RedactionRuleVersion: "redact-v1",
		RedactionCount:       2,
	}
	if err := (handoff.SummaryReport{Role: handoff.RoleSource, Passed: true, Summary: valid}).Validate(); err != nil {
		t.Fatalf("valid report: %v", err)
	}
	if err := (handoff.SummaryReport{Role: handoff.RoleSource, Passed: false, FailureCode: handoff.FailureSummarizeTimeout}).Validate(); err != nil {
		t.Fatalf("valid failure: %v", err)
	}
	cases := map[string]handoff.SummaryReport{
		"target role":       {Role: handoff.RoleTarget, Passed: true, Summary: valid},
		"missing digest":    {Role: handoff.RoleSource, Passed: true, Summary: handoff.Summary{Bytes: 1, SkillVersion: "s", RedactionRuleVersion: "r"}},
		"zero bytes":        {Role: handoff.RoleSource, Passed: true, Summary: handoff.Summary{SHA256: valid.SHA256, SkillVersion: "s", RedactionRuleVersion: "r"}},
		"missing skill":     {Role: handoff.RoleSource, Passed: true, Summary: handoff.Summary{SHA256: valid.SHA256, Bytes: 1, RedactionRuleVersion: "r"}},
		"missing redaction": {Role: handoff.RoleSource, Passed: true, Summary: handoff.Summary{SHA256: valid.SHA256, Bytes: 1, SkillVersion: "s"}},
		"unknown failure":   {Role: handoff.RoleSource, FailureCode: handoff.FailurePreflightFailed},
		"passed with code":  {Role: handoff.RoleSource, Passed: true, FailureCode: handoff.FailureSummarizeTimeout, Summary: valid},
	}
	for name, report := range cases {
		t.Run(name, func(t *testing.T) {
			if err := report.Validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}
