package cliout

import (
	"fmt"
	"io"
)

type Writer struct {
	w   io.Writer
	err error
}

func New(w io.Writer) *Writer { return &Writer{w: w} }

func (w *Writer) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.w.Write(p)
	w.err = err
	return n, err
}

func (w *Writer) Printf(format string, a ...any) {
	if w.err == nil {
		_, w.err = fmt.Fprintf(w.w, format, a...)
	}
}

func (w *Writer) Println(a ...any) {
	if w.err == nil {
		_, w.err = fmt.Fprintln(w.w, a...)
	}
}

func (w *Writer) Print(a ...any) {
	if w.err == nil {
		_, w.err = fmt.Fprint(w.w, a...)
	}
}

func (w *Writer) Err() error { return w.err }
