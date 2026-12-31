package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"runtime"
	"sync"
)

var parentCommandStart = sync.OnceValue(func() string { return commandStart(os.Getppid()) })

// thisCommand names the Terraform command that started this provider process, or
// is empty if that isn't certain. A command starts a new provider process for
// each walk, and is the parent of all of them.
var thisCommand = sync.OnceValue(func() string {
	host, err := os.Hostname()
	if err != nil {
		return ""
	}
	parent := os.Getppid()
	started := parentCommandStart()
	if started == "" && runtime.GOOS == "linux" {
		return ""
	}
	return commandID(host, parent, started)
})

// commandID tells commands apart. Containers can share a host name and give each
// command the same process ID, so the start time of the process counts too.
func commandID(host string, pid int, started string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %d %s", host, pid, started))
	return hex.EncodeToString(sum[:8])
}
