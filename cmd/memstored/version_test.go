package main

import (
	"runtime/debug"
	"testing"
)

func TestResolveVersion(t *testing.T) {
	stamped := func(v string) func() (*debug.BuildInfo, bool) {
		return func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{Main: debug.Module{Version: v}}, true
		}
	}
	none := func() (*debug.BuildInfo, bool) { return nil, false }

	for _, tc := range []struct {
		name   string
		linked string
		info   func() (*debug.BuildInfo, bool)
		want   string
	}{
		{"a linked version wins over the stamp", "v1.2.3", stamped("v9.9.9"), "v1.2.3"},
		// The container image: no .git in the build context, so nothing is
		// stamped and the linked version is all there is.
		{"a linked version with nothing stamped", "86f1f5ad8899", stamped("(devel)"), "86f1f5ad8899"},
		{"the stamp when nothing was linked", "", stamped("v0.6.1"), "v0.6.1"},
		{"an unstamped build announces nothing", "", stamped("(devel)"), ""},
		{"no build info announces nothing", "", none, ""},
	} {
		if got := resolveVersion(tc.linked, tc.info); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
