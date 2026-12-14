package web

import (
	"slices"
	"testing"
)

func TestParentsFirst(t *testing.T) {
	names := []string{"payments", "reservations", "companies", "customers", "nodes"}
	deps := map[string][]string{
		"payments":     {"reservations"},
		"reservations": {"customers", "companies"},
		"customers":    {"companies"},
		"nodes":        {"nodes"}, // self-reference must not block
	}
	got := parentsFirst(names, deps)
	if len(got) != len(names) {
		t.Fatalf("got %v", got)
	}
	pos := func(s string) int { return slices.Index(got, s) }
	for child, ps := range deps {
		for _, p := range ps {
			if p != child && pos(p) > pos(child) {
				t.Fatalf("%s before parent %s: %v", child, p, got)
			}
		}
	}
}
