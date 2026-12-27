//go:build unix

package acceptance

import (
	"fmt"
)

func tokenLine(token string) string {
	if token == "" {
		return ""
	}
	return fmt.Sprintf("  create_token = %q\n", token)
}
