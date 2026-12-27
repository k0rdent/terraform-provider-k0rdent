package gpgstatus

import "strings"

// ValidSignatureFields returns the first GnuPG VALIDSIG record accepted by match.
func ValidSignatureFields(status []byte, match func([]string) bool) []string {
	for _, line := range strings.Split(string(status), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 2 && fields[0] == "[GNUPG:]" && fields[1] == "VALIDSIG" && match(fields) {
			return fields
		}
	}
	return nil
}
