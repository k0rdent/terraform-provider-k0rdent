package main

import "testing"

func TestTheModelsMatchTheCode(t *testing.T) {
	t.Chdir("../..")
	if err := check(); err != nil {
		t.Fatal(err)
	}
}
