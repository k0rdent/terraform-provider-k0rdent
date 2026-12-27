package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// aclProblem says who besides you the POSIX access control lists on path let
// write it or what's made in it, or returns "" when none do.
func aclProblem(path string) (string, error) {
	access, err := getxattr(path, posixACLAccess)
	if err != nil {
		return "", err
	}
	defaults, err := getxattr(path, posixACLDefault)
	if err != nil {
		return "", err
	}
	return posixACLProblem(access, defaults, os.Getuid()), nil
}

// getxattr returns the attribute's value, or nil when path doesn't have it
// or its file system keeps no extended attributes.
func getxattr(path, name string) ([]byte, error) {
	for {
		size, err := syscall.Getxattr(path, name, nil)
		if errors.Is(err, syscall.ENODATA) || errors.Is(err, syscall.ENOTSUP) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("couldn't read %s of %s: %w", name, path, err)
		}
		value := make([]byte, size)
		n, err := syscall.Getxattr(path, name, value)
		if errors.Is(err, syscall.ERANGE) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("couldn't read %s of %s: %w", name, path, err)
		}
		return value[:n], nil
	}
}
