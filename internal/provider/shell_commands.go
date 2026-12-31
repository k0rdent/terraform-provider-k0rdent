package provider

import (
	"regexp"
	"strings"
)

var windowsCommandQuotes = regexp.MustCompile(`\\*["']`)

// removeRowCommand takes one address out of state in both shells.
var removeRowCommand = shellCommands("terraform state rm '<address>'")

// shellCommands presents a Terraform command with single-quoted arguments
// in POSIX shell and Windows cmd.exe forms. Indented input is a command block.
// A continuation completes the POSIX instruction before adding Windows advice.
func shellCommands(posix string, continuation ...string) string {
	windows := windowsCommandQuotes.ReplaceAllStringFunc(posix, func(quoted string) string {
		// Double the backslashes before a quote. A literal quote needs one more.
		slashes := quoted[:len(quoted)-1]
		if strings.HasSuffix(quoted, `'`) {
			return slashes + slashes + `"`
		}
		return slashes + `\` + quoted
	})
	windows = strings.ReplaceAll(windows, "<current id>", `"<current id>"`)
	const addressQuotes = "Keep the outer double quotes. Double any backslashes immediately before a quote or at the end of the address. " +
		"Add one backslash before each quote inside the address."
	if strings.HasPrefix(posix, "    ") {
		return posix + "\n\nIn Windows cmd.exe, use the commands below. " + addressQuotes + "\n\n" + windows
	}
	if len(continuation) != 0 {
		return "`" + posix + "`" + strings.Join(continuation, "") + " In Windows cmd.exe, use `" + windows + "`. " + addressQuotes
	}
	return "`" + posix + "` (in Windows cmd.exe, use `" + windows + "`, keep the outer double quotes, " +
		"double any backslashes immediately before a quote or at the end of the address, " +
		"and add one backslash before each quote inside the address)"
}
