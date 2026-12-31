package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
)

// thisCommand names the Terraform command that started this provider process, or
// is empty if that isn't certain. A command starts a new provider process for
// each walk, and is the parent of all of them.
var thisCommand = sync.OnceValue(func() string {
	host, err := os.Hostname()
	if err != nil {
		return ""
	}
	parent := os.Getppid()
	started := ""
	if runtime.GOOS == "linux" {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", parent))
		if err != nil {
			return ""
		}
		if started = processStart(string(stat)); started == "" {
			return ""
		}
	}
	return commandID(host, parent, started)
})

// commandID tells commands apart. Containers can share a host name and give each
// command the same process ID, so the start time of the process counts too.
func commandID(host string, pid int, started string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %d %s", host, pid, started))
	return hex.EncodeToString(sum[:8])
}

// processStart is field 22 of /proc/<pid>/stat, in clock ticks since the boot.
// The second field is the program's name in brackets, which can hold spaces and
// brackets itself.
func processStart(stat string) string {
	const afterName = 22 - 3
	end := strings.LastIndex(stat, ")")
	fields := strings.Fields(stat[end+1:])
	if end < 0 || len(fields) <= afterName {
		return ""
	}
	return fields[afterName]
}
