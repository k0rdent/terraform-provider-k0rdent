//go:build !darwin && !linux

package main

// aclProblem refuses every path on systems whose access control lists this
// tool can't read, since a list there could let anyone write.
func aclProblem(string) (string, error) {
	return "may have an access control list, which this tool can't read on this system", nil
}
