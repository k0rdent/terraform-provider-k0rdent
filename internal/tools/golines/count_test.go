package golines

import "testing"

func TestCountNonTestCountsPhysicalTokensAcrossBuckets(t *testing.T) {
	src := []byte("package sample\n\n/* comment\nonly */\nvar value = `raw\nstring`\n")
	if got := CountNonTest("docs/example/main.go", src); got != 3 {
		t.Errorf("counted %d code lines, want 3", got)
	}
	if got := CountNonTest("docs/example/main_test.go", src); got != 0 {
		t.Errorf("counted %d test lines, want 0", got)
	}
}
