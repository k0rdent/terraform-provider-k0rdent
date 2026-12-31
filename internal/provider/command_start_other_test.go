//go:build !darwin && !windows

package provider

import "testing"

func TestProcessStart(t *testing.T) {
	t.Parallel()
	const rest = " S 0 1 1 0 -1 4194560 1 2 3 4 5 6 7 8 20 0 9 0 816312 1000 200"
	for name, tc := range map[string]struct{ stat, want string }{
		"plain name":               {"1 (terraform)" + rest, "816312"},
		"name with spaces":         {"1 (terra form)" + rest, "816312"},
		"name with brackets in it": {"1 (a) S 0 1)" + rest, "816312"},
		"cut off":                  {"1 (terraform) S 0 1", ""},
		"no name":                  {"1 terraform", ""},
		"empty":                    {"", ""},
	} {
		if got := processStart(tc.stat); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
