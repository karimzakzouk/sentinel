package discovery

import "testing"

func TestRefineImageWithPinsUsesStricterRepoPin(t *testing.T) {
	got := refineImageWithPins("ruby:3.3-slim", []string{"3.3.12"})
	if len(got) != 1 || got[0] != "ruby:3.3.12-slim" {
		t.Fatalf("got %v", got)
	}
	if got := refineImageWithPins("ruby:3.3.12-slim", []string{"3.3.12"}); len(got) != 0 {
		t.Fatalf("exact tag should not be rewritten: %v", got)
	}
	if got := refineImageWithPins("python:3.12-slim", []string{"3.11.9"}); len(got) != 0 {
		t.Fatalf("different minor should not be rewritten: %v", got)
	}
	if got := refineImageWithPins("golang:1.22-alpine", []string{"1.22.4"}); len(got) != 1 || got[0] != "golang:1.22.4-alpine" {
		t.Fatalf("got %v", got)
	}
}

func TestExactVersionPinsFromGemfile(t *testing.T) {
	pins := exactVersionPins(EvidenceBundle{Files: []EvidenceFile{{Path: "Gemfile", Content: "source \"https://rubygems.org\"\n\nruby \"3.3.12\"\n"}}})
	if len(pins) != 1 || pins[0] != "3.3.12" {
		t.Fatalf("pins=%v", pins)
	}
}
