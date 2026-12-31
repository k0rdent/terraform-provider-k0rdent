package provider

import "strings"

// shellCommands presents a Terraform command with single-quoted arguments
// in POSIX shell and Windows cmd.exe forms. Indented input is a command block.
// A continuation completes the POSIX instruction before adding Windows advice.
func shellCommands(posix string, continuation ...string) string {
	windows := strings.ReplaceAll(posix, `"`, `\"`)
	windows = strings.ReplaceAll(windows, "'", `"`)
	windows = strings.ReplaceAll(windows, "<current id>", `"<current id>"`)
	const escapeKeys = "Put a backslash before each quote in a named instance key, as in " +
		"`k0rdent_network.example[\\\"blue\\\"]`."
	if strings.HasPrefix(posix, "    ") {
		return posix + "\n\nIn Windows cmd.exe, use the commands below. " + escapeKeys + "\n\n" + windows
	}
	windows = "use `" + windows + "` and write quotes in instance keys as `\\\"`"
	if len(continuation) != 0 {
		return "`" + posix + "`" + strings.Join(continuation, "") + " In Windows cmd.exe, " + windows + "."
	}
	return "`" + posix + "` (in Windows cmd.exe, " + windows + ")"
}
