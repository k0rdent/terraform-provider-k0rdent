package hardwareturn

import (
	"bufio"
	"io"
	"strings"
)

// WalkthroughUnreadyCreate reports a failed create from the real side's
// Terraform log. The release runner still checks that the cluster is gone.
const WalkthroughUnreadyCreate = "A cluster in the hardware walkthrough did not become ready."

// UnreadyCreateIn looks for an initial create that the platform reports as
// failed or still running. A failed read can also prevent a readiness check.
func UnreadyCreateIn(log io.Reader, walkthrough bool) bool {
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	var seen createReport
	for lines.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines.Text()), "│"))
		if strings.Contains(line, "panic:") || strings.Contains(line, "TERRAFORM CRASH") || strings.Contains(line, "Interrupt received") {
			return false
		}
		seen.read(line)
	}
	if lines.Err() != nil {
		return false
	}
	if walkthrough {
		return seen.walkthrough && seen.cleaned
	}
	return seen.failed || seen.uncertain && seen.unready || seen.kept && seen.postcondition
}

type createReport struct {
	failed, uncertain, unready, kept, postcondition, walkthrough, cleaned bool
}

func (r *createReport) read(line string) {
	switch line {
	case "Error: The cluster is still being created", "Error: The platform failed the cluster create":
		r.failed = true
	case "Error: The cluster did not become active":
		r.uncertain = true
	case "Warning: The cluster is still being created", "Warning: The platform failed the cluster create":
		r.kept = true
	case "The cluster isn't active.":
		r.postcondition = true
	case WalkthroughUnreadyCreate:
		r.walkthrough = true
	}
	if strings.Contains(line, "still `creating` at the last read") || strings.Contains(line, "still `failed` at the last read") ||
		strings.Contains(line, "The cluster readback reports \"failed\".") {
		r.unready = true
	}
	if strings.Contains(line, "nothing left on ") && strings.HasSuffix(line, "from this run, in state or on the landscape") {
		r.cleaned = true
	}
}
