//go:build unix && !aix && !solaris

package realapi

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const sweepRecorderChild = "TEST_SWEEP_KILLED_RECORDER"
const killedCreateCollection = sweepTestScope + "/compute/clusters"

func TestSweepKeepsInventoryWhenRecorderIsKilled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	committed := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != killedCreateCollection {
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			return
		}
		close(committed)
		<-release
	}))
	t.Cleanup(upstream.Close)
	path := newSweepTestList(t, upstream.URL)
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSweepRecorderChild$")
	child.Env = append(os.Environ(), sweepRecorderChild+"=1", HardwareSweepNames+"="+path,
		HardwareSweepRun+"="+sweepTestRun, envVar("ENDPOINT")+"="+upstream.URL)
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	child.Stderr = os.Stderr
	if startErr := child.Start(); startErr != nil {
		t.Fatal(startErr)
	}
	defer func() {
		if child.ProcessState == nil {
			cancel()
			t.Logf("stopping the recorder child: %v", child.Wait())
		}
	}()
	endpoint, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- askUnansweredCreate(ctx, upstream.Client(), strings.TrimSpace(endpoint)) }()
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-committed:
	}
	if killErr := child.Process.Kill(); killErr != nil {
		t.Fatal(killErr)
	}
	if waitErr := child.Wait(); waitErr == nil {
		t.Fatal("the recorder exited successfully instead of being killed")
	}
	if answerErr := <-result; answerErr == nil {
		t.Fatal("the fake returned an answer to the create")
	}
	list, err := ReadHardwareSweep(path, sweepTestRun, upstream.URL)
	if err != nil || len(list.Made) != 0 || len(list.Damaged) != 1 ||
		!strings.Contains(list.Damaged[0], killedCreateCollection) {
		t.Fatalf("the killed recorder left no safe inventory of the committed create: %+v, %v", list, err)
	}
}

func askUnansweredCreate(ctx context.Context, c *http.Client, endpoint string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+killedCreateCollection, strings.NewReader("{}"))
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

func TestSweepRecorderChild(t *testing.T) {
	if os.Getenv(sweepRecorderChild) != "1" {
		t.Skip("runs in the recorder process")
	}
	endpoint := os.Getenv(envVar("ENDPOINT"))
	cmd := exec.Command("unused")
	cmd.Env = os.Environ()
	stop, err := startSweepProxy(cmd, tfAction{operation: tfApply}, endpoint, func(err error) { t.Error(err) },
		func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	fmt.Println(sweepEnvValue(cmd.Env, envVar("ENDPOINT")))
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatal(err)
	}
}
