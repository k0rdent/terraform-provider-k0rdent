package realapi

import (
	"bytes"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// answering listens locally and sends the supplied string to each connection.
// If the string is empty, it holds the connection open until the test ends.
func answering(t *testing.T, answer string) (address string, asked func() int) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	counts := make(chan int, 1)
	go func() {
		n := 0
		defer func() { counts <- n }()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			n++
			if answer == "" {
				defer conn.Close()
				continue
			}
			if _, err := conn.Write([]byte(answer)); err != nil {
				t.Error(err)
			}
			_ = conn.Close()
		}
	}()
	return listener.Addr().String(), func() int { _ = listener.Close(); return <-counts }
}

func TestDestroyWaitsUntilTheFixtureServersAreFree(t *testing.T) {
	for _, tc := range []struct{ name, answer, want string }{
		{"free", FreeServersAnswer, ""},
		{"never free", "4 synthetic fixture servers did not become claimable", "weren't free after a destroy: 4 synthetic fixture servers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			address, asked := answering(t, tc.answer)
			t.Setenv(FreeServersAddress, address)
			c, err := client(standIn(t, nil), k0rdent.NewServiceAccountCredential("id", "secret", nil))
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			tf := stub(t, t.TempDir(), "terraform", `[ "$1" != version ] || echo "Terraform v1.99.0"`)
			var out bytes.Buffer
			r := &tfRun{o: newOutput(&out, &out), bin: testTerraformCLI(t, tf), dir: dir, inventory: &destroyInventory{client: c, seedProject: "p"}}
			err = r.destroyAndCheck(t.Context(), "destroy", dir, "r", "p", "")
			if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the destroy returned %v, want %q\n%s", err, tc.want, out.String())
			}
			if n := asked(); n != 1 {
				t.Errorf("the destroy asked for free servers %d times, want once", n)
			}
		})
	}
}

func TestAwaitFreeServersStops(t *testing.T) {
	t.Parallel()
	silent, asked := answering(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := awaitFreeServers(ctx, silent); err == nil || !strings.Contains(err.Error(), "weren't free after a destroy: context deadline exceeded") {
		t.Errorf("servers that never come free: %v, want an error that says so", err)
	}
	asked()
	if err := awaitFreeServers(t.Context(), ""); err != nil {
		t.Errorf("a stack without the fixture: %v", err)
	}
	for _, address := range []string{"192.0.2.8:80", "example.com:80", "127.0.0.1"} {
		if err := awaitFreeServers(t.Context(), address); err == nil || !strings.Contains(err.Error(), "on this machine") {
			t.Errorf("%s: %v, want a refusal", address, err)
		}
	}
}
