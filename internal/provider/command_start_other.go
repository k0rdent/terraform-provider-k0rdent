//go:build !darwin && !windows

package provider

import (
	"fmt"
	"os"
	"strings"
)

func commandStart(pid int) string {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ""
	}
	return processStart(string(stat))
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
