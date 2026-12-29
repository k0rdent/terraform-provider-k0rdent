package realapi

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

func TestRecordHardwareNameSealsATornRecord(t *testing.T) {
	t.Parallel()
	path := newSweepTestList(t, sweepTestEndpoint)
	const header = "run\t" + sweepTestRun + "\t" + sweepTestEndpoint + "\n"
	if err := os.WriteFile(path, []byte(header+"cluster\tfragment"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RecordHardwareName(sweepTestList(path, sweepTestEndpoint), "cluster", "ours"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if want := header + "cluster\tfragment\t!torn\ncluster\tours\n"; err != nil || string(raw) != want {
		t.Errorf("list is %q, want %q: %v", raw, want, err)
	}
}

func TestHardwareSweepWriterWaitsForLock(t *testing.T) {
	t.Parallel()
	path := newSweepTestList(t, sweepTestEndpoint)
	holder, err := holdSweepTestFragment(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close() })

	started, done := make(chan struct{}), make(chan error, 1)
	go func() {
		close(started)
		done <- RecordHardwareName(sweepTestList(path, sweepTestEndpoint), "cluster", "ours")
	}()
	<-started
	select {
	case err := <-done:
		t.Fatalf("second writer finished while the lock was held: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second writer did not finish after release")
	}
	checkSweepTestNames(t, path, 1, "ours")
}

func TestHardwareSweepConcurrentAppends(t *testing.T) {
	t.Parallel()
	path := newSweepTestList(t, sweepTestEndpoint)
	const writers = 64
	start := make(chan struct{})
	var group sync.WaitGroup
	var names []string
	for i := range writers {
		name := fmt.Sprintf("ours-%d", i)
		names = append(names, name)
		if i%2 == 0 {
			group.Go(func() {
				<-start
				holder, err := holdSweepTestFragment(path)
				if err != nil {
					t.Error(err)
					return
				}
				if err := holder.Close(); err != nil {
					t.Error(err)
				}
			})
		}
		group.Go(func() {
			<-start
			if err := RecordHardwareName(sweepTestList(path, sweepTestEndpoint), "cluster", name); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	group.Wait()
	checkSweepTestNames(t, path, writers/2, names...)
}

func holdSweepTestFragment(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	if err = lockSweepFile(f); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	prefix, err := sweepLinePrefix(f)
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if _, err := f.WriteString(prefix + "cluster\tfragment"); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func checkSweepTestNames(t *testing.T, path string, damaged int, names ...string) {
	t.Helper()
	list, err := ReadHardwareSweep(path, sweepTestRun, sweepTestEndpoint)
	if err != nil || len(list.Damaged) != damaged || len(list.Names) != len(names) {
		t.Fatalf("wanted %d names and %d damaged records, read %#v: %v", len(names), damaged, list, err)
	}
	for _, name := range names {
		if !list.Names["cluster\t"+name] {
			t.Errorf("missing name %q", name)
		}
	}
}

func TestHardwareWalkthroughNames(t *testing.T) {
	path := newSweepTestList(t, sweepTestEndpoint)
	t.Setenv("K0RDENT_PROJECT", "example")
	t.Setenv("K0RDENT_REGION", "east")
	for _, prefix := range []string{"up-terraform", "up-tofu", "rapi-hw-1", "rapi-hw-1-pool"} {
		f := walkthrough.Reader(fullEverything, prefix, "", walkthrough.Picks{})
		if strings.HasPrefix(prefix, "rapi-") {
			f.OnlyBuild = true
			f.Build = map[string]bool{"instance_group": true, "vpc_peering": true, "file_store": true, "cluster": true, "network": true, "security_group": true}
			if strings.HasSuffix(prefix, "-pool") {
				f = metadataOnly(f)
			}
		}
		if err := RecordWalkthroughNames(sweepTestList(path, sweepTestEndpoint), fullEverything, f); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	store := recovery.DeriveCreateID("example", "east", recovery.KindFileStore, "rapi-hw-1-walkthrough-file-store")
	for _, name := range []string{"file store\t" + store, "VPC peering\tup-tofu-walkthrough-to-hosts", "subnet\tup-terraform-walkthrough-storage", "instance group\trapi-hw-1-walkthrough-hosts", "file store\tup-terraform-walkthrough", "cluster\trapi-hw-1-pool-walkthrough"} {
		if !strings.Contains(string(raw), name+"\n") {
			t.Errorf("missing %q in %s", name, raw)
		}
	}
	if strings.Contains(string(raw), "rapi-hw-1-pool-walkthrough-hosts") {
		t.Fatal("recorded an instance group for the cluster-only check")
	}
}
