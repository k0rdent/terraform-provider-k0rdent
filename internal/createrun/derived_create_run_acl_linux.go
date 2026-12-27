package createrun

import (
	"io/fs"
	"os"
)

// createDataDirACLProblem has nothing to add on Linux: a POSIX access control
// list that lets anyone but the owner write shows its mask in the group mode
// bits, which verifyCreateDataDir already refuses outside a sticky directory.
func createDataDirACLProblem(*os.Root, string, fs.FileInfo) (string, error) { return "", nil }
