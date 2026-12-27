package behavior

import (
	"net"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestTransientReadDelaySocketErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		errno syscall.Errno
		want  time.Duration
	}{
		{"POSIX refused", syscall.ECONNREFUSED, time.Second},
		{"POSIX reset", syscall.ECONNRESET, time.Second},
		{"POSIX aborted", syscall.ECONNABORTED, time.Second},
		{"Winsock refused", 10061, time.Second},
		{"Winsock reset", 10054, time.Second},
		{"Winsock aborted", 10053, time.Second},
		{"Winsock permission denied", 10013, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", tc.errno)}
			if got := transientReadDelay(err, time.Second); got != tc.want {
				t.Fatalf("retry delay for errno %d = %v, want %v", tc.errno, got, tc.want)
			}
		})
	}
}
