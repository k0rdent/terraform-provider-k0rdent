//go:build !darwin

package main

// firstACLProblem returns the first of paths whose access control list lets
// someone besides you write it, with what aclProblem says of it, or "" when
// none does. Reading a list here takes system calls, not a process, so it
// reads one path at a time.
func firstACLProblem(paths []string) (path, problem string, err error) {
	for _, p := range paths {
		if problem, err := aclProblem(p); err != nil || problem != "" {
			return p, problem, err
		}
	}
	return "", "", nil
}
