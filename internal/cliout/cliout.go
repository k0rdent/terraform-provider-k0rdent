// Package cliout writes a command's output and keeps the first write error,
// so a command can print freely and still fail when its output didn't arrive.
package cliout

import (
	"fmt"
	"io"
)

// Writer prints to an io.Writer until a write fails. After that it writes
// nothing more, and Err says why.
type Writer struct {
	w   io.Writer
	err error
}

// New wraps w.
func New(w io.Writer) *Writer { return &Writer{w: w} }

// Write writes p unless an earlier write failed, so a Writer can be handed on
// as an io.Writer.
func (w *Writer) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.w.Write(p)
	w.err = err
	return n, err
}

// Printf formats as fmt.Printf does.
func (w *Writer) Printf(format string, a ...any) {
	if w.err == nil {
		_, w.err = fmt.Fprintf(w.w, format, a...)
	}
}

// Println formats as fmt.Println does.
func (w *Writer) Println(a ...any) {
	if w.err == nil {
		_, w.err = fmt.Fprintln(w.w, a...)
	}
}

// Print formats as fmt.Print does.
func (w *Writer) Print(a ...any) {
	if w.err == nil {
		_, w.err = fmt.Fprint(w.w, a...)
	}
}

// Err is the first write error, or nil.
func (w *Writer) Err() error { return w.err }
