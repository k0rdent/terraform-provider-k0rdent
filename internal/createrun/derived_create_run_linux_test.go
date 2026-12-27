package createrun

import (
	"os"
	"strings"
	"testing"
)

// Two containers on one boot can each have a CLI with the same PID and start
// tick. The run directory's name must still differ.
func TestProcessStartNamesItsPIDNamespace(t *testing.T) {
	t.Parallel()
	start, err := createRunProcessStart(os.Getpid())
	mustDo(t, err)
	host, err := createRunHost()
	mustDo(t, err)
	if !strings.HasPrefix(start, host+"/") {
		t.Errorf("process start %q doesn't begin with the boot and PID namespace %q", start, host)
	}
}
