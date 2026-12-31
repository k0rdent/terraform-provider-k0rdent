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

// Two containers can run Terraform under one host name and as process 1.
func TestCommandIDTellsContainersApart(t *testing.T) {
	t.Parallel()
	if commandID("runner", 1, "816312") == commandID("runner", 1, "816313") {
		t.Error("two commands have one name")
	}
	if thisCommand() == "" {
		t.Error("this process doesn't know its parent")
	}
}
