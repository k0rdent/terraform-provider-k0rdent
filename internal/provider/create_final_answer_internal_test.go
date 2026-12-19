package provider

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// finalAnswer is how the platform's refusal of the final readback arrives.
type finalAnswer uint8

const (
	// answerLive arrives in full before any interrupt.
	answerLive finalAnswer = iota
	// answerThenStop arrives in full, and the run is interrupted as the
	// provider reads the end of its body.
	answerThenStop
	// answerThenContextCheck stops after HTTP classification takes its
	// context snapshot, before the provider uses the readback.
	answerThenContextCheck
	// answerCut is interrupted halfway through its body.
	answerCut
)

// refuseFinalRead answers the final readback with status. A refusal that
// arrives in full is the platform's answer however the run then stops.
func refuseFinalRead(t *testing.T, status int, how finalAnswer, cancel context.CancelFunc) func(*http.Response) (*http.Response, error) {
	return func(resp *http.Response) (*http.Response, error) {
		resp.Body.Close()
		rec := httptest.NewRecorder()
		writeTestError(t, rec, status, "the final readback was refused")
		refusal := rec.Result()
		switch how {
		case answerThenStop, answerThenContextCheck:
			refusal.Body = &stopAtBodyEnd{ReadCloser: refusal.Body, cancel: cancel}
		case answerCut:
			raw, err := io.ReadAll(refusal.Body)
			if err != nil {
				return nil, err
			}
			refusal.Body = &cutBody{half: bytes.NewReader(raw[:len(raw)/2]), cancel: cancel}
		}
		return refusal, nil
	}
}

// stopAtBodyEnd interrupts the run once the whole body has been read.
type stopAtBodyEnd struct {
	io.ReadCloser
	cancel context.CancelFunc
}

type stopAfterErrCheck struct {
	context.Context
	atEOF  atomic.Bool
	cancel context.CancelFunc
}

func (c *stopAfterErrCheck) Err() error {
	before := c.Context.Err()
	if before == nil && c.atEOF.Load() {
		c.cancel()
	}
	return before
}

func (b *stopAtBodyEnd) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.cancel()
	}
	return n, err
}

// cutBody interrupts the run after half the body, which then never ends.
type cutBody struct {
	half   *bytes.Reader
	cancel context.CancelFunc
}

func (b *cutBody) Read(p []byte) (int, error) {
	if b.half.Len() > 0 {
		return b.half.Read(p)
	}
	b.cancel()
	return 0, context.Canceled
}

func (b *cutBody) Close() error { return nil }

// finalReadOutcome is what a create returns: its diagnostics, whether it
// kept a row, the UID that row holds, and whether the create is unsettled.
type finalReadOutcome struct {
	diags      string
	cleared    bool
	uid, state string
	unsettled  bool
}

func finalReadOutcomeOf(t *testing.T, got applied) finalReadOutcome {
	t.Helper()
	out := finalReadOutcome{diags: protoDiagText(got.diags), cleared: got.state.IsNull()}
	if !out.cleared {
		out.uid, out.state = heldUIDOf(t, got), protoStateOf(t, got.state)
		out.unsettled = r3Marker(t, got.private)
	}
	return out
}

// keptUnsettled reports a create that ended without an error and kept its
// row: a UID, no lifecycle state yet, and the unsettled marker.
func (o finalReadOutcome) keptUnsettled() bool {
	if strings.Contains(o.diags, "ERROR:") || o.cleared {
		return false
	}
	return o.uid != "" && o.state == "" && o.unsettled
}

type finalReadKind struct {
	name     string
	platform func(*testing.T) *slowPlatform
	suffix   string
	config   func(*testing.T, bool) map[string]tftypes.Value
}

var finalReadKinds = map[string]finalReadKind{
	"cluster": {
		name:     "cluster",
		platform: func(t *testing.T) *slowPlatform { return hardwarePlatform(t, "cluster") },
		suffix:   clusterResourceSuffix,
		config: func(t *testing.T, keep bool) map[string]tftypes.Value {
			k := pendingKinds()["cluster"]
			config := k.plan(t, k.build(&Meta{}))
			if keep {
				config[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
			}
			return config
		},
	},
	"file store": {
		name: "file store",
		platform: func(t *testing.T) *slowPlatform {
			return &slowPlatform{t: t, id: "fs1", body: fileStoreBody("creating")}
		},
		suffix: fileStoreResourceSuffix,
		config: func(_ *testing.T, keep bool) map[string]tftypes.Value {
			if keep {
				return fileStorePlan(map[string]tftypes.Value{onCreateTimeoutAttribute: str(createTimeoutKeeps)})
			}
			return fileStorePlan(nil)
		},
	},
}

// createWithFinalRefusal runs a create whose final readback the platform
// refuses with status, arriving as how says.
func createWithFinalRefusal(t *testing.T, kind finalReadKind, keep bool, status int, how finalAnswer) finalReadOutcome {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := newFinalReadbackProvider(kind.platform(t), refuseFinalRead(t, status, how, cancel))
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", kind.suffix, kind.config(t, keep), map[string]string{"create": "5s"}, p)
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(ctx, null, run.plan(null, nil))
	if p.reads.Load() != 2 || (ctx.Err() != nil) != (how != answerLive) {
		t.Fatalf("expected the final read, interrupted=%t, got %d reads and context error %v: %s", how != answerLive, p.reads.Load(), ctx.Err(), protoDiagText(got.diags))
	}
	return finalReadOutcomeOf(t, got)
}

// A 403 or 404 the platform sent in full is its answer to the final
// readback, even when the run is interrupted as the provider reads the end
// of that answer: the create ends as it does with no interrupt, and isn't
// kept as an interrupted read. The same refusal cut halfway through its body
// is an interrupted read, and the create is still kept.
func TestACompleteRefusalOfTheFinalReadbackIsItsAnswer(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		keep   bool
		status int
	}{
		{kind: "cluster", status: http.StatusForbidden},
		{kind: "cluster", status: http.StatusNotFound},
		{kind: "cluster", keep: true, status: http.StatusForbidden},
		{kind: "cluster", keep: true, status: http.StatusNotFound},
		{kind: "file store", status: http.StatusForbidden},
		{kind: "file store", keep: true, status: http.StatusForbidden},
		{kind: "file store", status: http.StatusNotFound},
		{kind: "file store", keep: true, status: http.StatusNotFound},
	} {
		name := tc.kind + " " + http.StatusText(tc.status)
		if tc.keep {
			name += " under keep"
		}
		t.Run(name, func(t *testing.T) {
			kind := finalReadKinds[tc.kind]
			live := createWithFinalRefusal(t, kind, tc.keep, tc.status, answerLive)
			stopped := createWithFinalRefusal(t, kind, tc.keep, tc.status, answerThenStop)
			if stopped != live {
				t.Errorf("a complete %d with the run interrupted at its end gave\n%+v\nwant the uninterrupted\n%+v", tc.status, stopped, live)
			}
			if containsInterruptedRead(live.diags) {
				t.Errorf("the uninterrupted %d was reported as an interrupted read:\n%s", tc.status, live.diags)
			}
			// Under the cluster's `keep` the cut read's warning is the
			// uncertain readback's. Either way the row is kept, unsettled.
			cut := createWithFinalRefusal(t, kind, tc.keep, tc.status, answerCut)
			if !cut.keptUnsettled() || !tc.keep && !containsInterruptedRead(cut.diags) {
				t.Errorf("a %d cut halfway through its body gave\n%+v\nwant the kept interrupted read", tc.status, cut)
			}
		})
	}
}

func refusalAtContextCheck(t *testing.T, status int) (*stopAfterErrCheck, *k0rdent.ClientWithResponses) {
	t.Helper()
	parent, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	ctx := &stopAfterErrCheck{Context: parent, cancel: cancel}
	refuse := refuseFinalRead(t, status, answerThenContextCheck, func() { ctx.atEOF.Store(true) })
	client, err := k0rdent.NewClientWithResponses("http://127.0.0.1", k0rdent.WithHTTPClient(doerFunc(func(*http.Request) (*http.Response, error) {
		return refuse(httptest.NewRecorder().Result())
	})))
	if err != nil {
		t.Fatal(err)
	}
	return ctx, client
}

func TestClusterFinalRefusalBeforeCancellationIsConclusive(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			ctx, client := refusalAtContextCheck(t, status)
			uid := foreignReadbackUID
			c := clusterCreate{r: &clusterResource{}, resp: &resource.CreateResponse{}, observed: &clusterCreateObservation{uid: uid}}
			h := heldCluster{client: client, target: clusterTarget{region: "test", project: "test"}, id: "c1", uid: uid}
			_, verdict := c.readCreated(ctx, h, createEvidence(createRecord{UID: uid}), createReadbackIntent{state: "active", created: true})
			if ctx.Context.Err() == nil || !verdict.diagnostics.HasError() || verdict.readCut || keptReadback(ctx, verdict, uid) {
				t.Fatalf("complete %d with late cancellation: canceled=%t, cut=%t, diagnostics=%v", status, ctx.Context.Err() != nil, verdict.readCut, verdict.diagnostics)
			}
		})
	}
}

func TestFileStoreFinalRefusalBeforeCancellationIsConclusive(t *testing.T) {
	ctx, client := refusalAtContextCheck(t, http.StatusForbidden)
	target := clusterTarget{region: "test", project: "test"}
	store := withMeta(&fileStoreResource{}, &Meta{Client: client})
	finish := createFinish[fileStoreModel]{read: func(ctx context.Context, id string) (fileStoreModel, bool, diag.Diagnostics) {
		return store.read(ctx, target, id, fileStoreModel{})
	}}
	uid := foreignReadbackUID
	pinned := watchPin(ctx, &objectPin{target: target, id: "fs1", uid: uid})
	_, ok, read := finish.readAfterWait(pinned, convergingCreate{kind: fileStoreKind}, "fs1", nil, createStop{uid: uid})
	if ctx.Context.Err() == nil || ok || !read.diags.HasError() || read.cut(pinned, uid) {
		t.Fatalf("complete 403 with late cancellation: canceled=%t, cut=%t, diagnostics=%v", ctx.Context.Err() != nil, read.cut(pinned, uid), read.diags)
	}
}

func containsInterruptedRead(diags string) bool {
	return strings.Contains(diags, "final read was interrupted")
}
