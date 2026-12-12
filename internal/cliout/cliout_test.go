package cliout

import (
	"bytes"
	"errors"
	"testing"
)

type failAfter struct {
	ok   int
	errs int
	buf  bytes.Buffer
}

var errFull = errors.New("disk full")

func (f *failAfter) Write(p []byte) (int, error) {
	if f.ok == 0 {
		f.errs++
		return 0, errFull
	}
	f.ok--
	return f.buf.Write(p)
}

func TestWriterKeepsTheFirstError(t *testing.T) {
	f := &failAfter{ok: 3}
	w := New(f)
	w.Printf("%s=%d\n", "a", 1)
	w.Println("b")
	w.Print("c")
	if w.Err() != nil {
		t.Fatalf("Err = %v after three good writes", w.Err())
	}
	w.Println("d")
	w.Print("e")
	w.Printf("f")
	w.Println("g")
	if _, err := w.Write([]byte("h")); !errors.Is(err, errFull) {
		t.Errorf("Write after a failure = %v, want %v", err, errFull)
	}
	if !errors.Is(w.Err(), errFull) {
		t.Errorf("Err = %v, want %v", w.Err(), errFull)
	}
	if f.errs != 1 {
		t.Errorf("the failing writer was called %d times after it failed, want once", f.errs)
	}
	if got := f.buf.String(); got != "a=1\nb\nc" {
		t.Errorf("wrote %q, want %q", got, "a=1\nb\nc")
	}
}
