package provider

import "testing"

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
