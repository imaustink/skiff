package main

import "testing"

func TestNodeNameFrom(t *testing.T) {
	for in, want := range map[string]string{
		"Austins-New-MacBook-Pro.local": "austins-new-macbook-pro",
		"Studio":                        "studio",
		"Jane’s Mac mini":               "jane-s-mac-mini",
		"...":                           "unknown",
	} {
		if got := nodeNameFrom(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}
