package cliout

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Writer keeps the first write error. Goroutines can share it.
type Writer struct {
	mu  sync.Mutex
	w   io.Writer
	err error
}

func New(w io.Writer) *Writer { return &Writer{w: w} }

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.w.Write(p)
	w.err = err
	return n, err
}

// The print methods drop fmt's error because Write keeps it for Err.
func (w *Writer) Printf(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

func (w *Writer) Println(a ...any) { _, _ = fmt.Fprintln(w, a...) }

func (w *Writer) Print(a ...any) { _, _ = fmt.Fprint(w, a...) }

func (w *Writer) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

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
	file, err := openAppend(root, name, path, kind, noFollow)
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

func openAppend(root *os.Root, name, path, kind string, noFollow int) (*os.File, error) {
	flags := os.O_APPEND | os.O_WRONLY | noFollow
	if noFollow == 0 {
		return root.OpenFile(name, flags|os.O_CREATE, 0o600)
	}
	// Root resolves symlinks itself. Exclusive creation prevents it from
	// creating a dangling symlink's target before we can inspect the name.
	file, err := root.OpenFile(name, flags|os.O_CREATE|os.O_EXCL, 0o600)
	if !errors.Is(err, os.ErrExist) {
		return file, err
	}
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s %s is a symlink or changed while opening", kind, path)
	}
	return root.OpenFile(name, flags, 0o600)
}

// OpenSelectedFile opens a file explicitly selected by the caller. Resolve
// its symlinks before opening the parent so the read stays within that parent.
func OpenSelectedFile(path string) (*os.File, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(filepath.Dir(resolved))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Open(filepath.Base(resolved))
}

// ReadSelectedFile reads a file explicitly selected by the caller.
func ReadSelectedFile(path string) ([]byte, error) {
	file, err := OpenSelectedFile(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}
