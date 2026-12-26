//go:build !unix

package main

func surviveSIGTERM() {
	// A CLI and its provider can't be sent a SIGTERM here.
}
