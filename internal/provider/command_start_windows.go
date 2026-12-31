package provider

import (
	"strconv"

	"golang.org/x/sys/windows"
)

func commandStart(pid int) string {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return ""
	}
	defer func() { _ = windows.CloseHandle(process) }()
	var started, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(process, &started, &exited, &kernel, &user) != nil {
		return ""
	}
	return strconv.FormatInt(started.Nanoseconds(), 10)
}
