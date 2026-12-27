package cliout

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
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

type Env map[string]string

func Environ(kvs []string) Env {
	e := Env{}
	for _, kv := range kvs {
		if k, v, ok := strings.Cut(kv, "="); ok {
			e[k] = v
		}
	}
	return e
}

func (e Env) List() []string {
	var kvs []string
	for k, v := range e {
		kvs = append(kvs, k+"="+v)
	}
	return kvs
}

func Run(args []string, e Env, stdout, stderr io.Writer,
	command func([]string, Env, *Writer, *Writer) int) int {
	out, errOut := New(stdout), New(stderr)
	code := command(args, e, out, errOut)
	if err := errors.Join(out.Err(), errOut.Err()); err != nil && code == 0 {
		errOut.Printf("release: write the output: %v\n", err)
		return 1
	}
	return code
}

func OpenAppend(path, kind string, noFollow int) (*os.File, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	name := filepath.Base(path)
	file, err := root.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY|noFollow, 0o600)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*os.File, error) { return nil, errors.Join(err, file.Close()) }
	info, err := root.Lstat(name)
	if err != nil {
		return fail(err)
	}
	opened, err := file.Stat()
	if err != nil {
		return fail(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, opened) {
		return fail(fmt.Errorf("%s %s is a symlink or changed while opening", kind, path))
	}
	return file, nil
}
