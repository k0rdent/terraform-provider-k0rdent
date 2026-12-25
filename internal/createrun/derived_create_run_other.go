//go:build !darwin && !linux && !windows

package createrun

import (
	"io/fs"
	"os"
)

func createRunProcessStart(int) (string, error) { return "", nil }

func createRunHost() (string, error) { return "", nil }

func privateCreateRunDir(string, fs.FileInfo) bool { return false }

func openCreateRunParent() (string, error) { return "", fs.ErrInvalid }

func createRunProcessGone(int, string) bool { return false }

func lockCreateFile(*os.File) error { return fs.ErrInvalid }

func tryLockCreateFile(*os.File) (bool, error) { return false, fs.ErrInvalid }

func createFileLocked(*os.File) (bool, error) { return false, fs.ErrInvalid }
