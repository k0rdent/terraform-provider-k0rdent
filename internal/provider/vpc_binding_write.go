package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	vpcapi "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpc"
)

type bindingSubmission struct {
	answer          sdkHTTPAnswer
	busy            *busyRetry
	waitErr         error
	accepted        bool
	groups          []string
	receiptConflict error
	receiptUID      *uuid.UUID
	// posted is set once a check let a POST go out.
	posted bool
}

// bindingCheck confirms the VPC of a write while the ledger's lock is held.
type bindingCheck struct {
	// write rechecks the VPC immediately before every POST. A different VPC
	// may have acquired the name since the read that preceded the lock.
	write writePermit
	// resend runs as well before the transport repeats a POST.
	resend writePermit
}

func (s bindingSubmission) remember(ledger *bindingLedger, target clusterTarget, vpc string) string {
	if !s.accepted {
		return ""
	}
	// A conflicting receipt still records acceptance so a later destroy leaves the binding in place.
	token := newBindingToken()
	ledger.wrote(target, vpc, s.groups, token)
	return token
}

func (s bindingSubmission) admitted(diags *diag.Diagnostics, action apiCall, refuse func(sdkHTTPAnswer)) bool {
	switch {
	case s.waitErr != nil:
		s.busy.report(diags, action, s.answer.response, s.answer.body, s.waitErr)
	case !s.accepted:
		refuse(s.answer)
	case s.receiptConflict != nil:
		addAPIError(diags, action, nil, nil, s.receiptConflict)
	default:
		return true
	}
	return false
}

func (r *vpcSecurityGroupsResource) sendBinding(ctx context.Context, at bindingVPC,
	groups []string, watch *vpcapi.BindingWatch, check bindingCheck) bindingSubmission {
	scope := vpcBindingScope{Client: watch}
	posted := false
	ctx = withPermit(ctx, func(ctx context.Context) error {
		err := check.write(ctx)
		posted = posted || err == nil
		return err
	})
	dep := vpcDependency(r.meta, at.target, at.id)
	busy := newBusyRetry("setVPCSecurityGroups", r.meta.Wait, dep)
	write, answer, waitErr := sendSDKUntilSettled(ctx, busy, func(ctx context.Context) (vpcapi.BindingWrite, behavior.Response, error) {
		err := check.write(ctx)
		if errors.Is(err, errVPCRendering) {
			if err = busy.awaitLeaving(ctx, dep); err == nil {
				err = check.write(ctx)
			}
		}
		if err != nil {
			return vpcapi.BindingWrite{}, behavior.Response{}, err
		}
		ctx = confirmBeforeResend(ctx, check.resend)
		return managedExchange(ctx, func(ctx context.Context) (vpcapi.BindingWrite, behavior.Response, error) {
			return scope.Client.SetVPCSecurityGroups(ctx, groups)
		})
	})
	return bindingSubmission{
		answer: answer, busy: busy, waitErr: waitErr,
		accepted: write.Accepted, groups: write.Groups(), receiptConflict: write.ReceiptConflict, receiptUID: write.ReceiptUID,
		posted: posted,
	}
}

func reportBindingWriteError(ctx context.Context, diags *diag.Diagnostics, err error, vpc string) bool {
	var another anotherObject
	if errors.As(err, &another) {
		another.report(ctx, diags)
		return true
	}
	var changed changedBindingError
	if errors.As(err, &changed) {
		warnChangedBinding(diags, vpc, changed.live, changed.held)
		return true
	}
	return false
}

type changedBindingError struct {
	live, held []string
}

func (e changedBindingError) Error() string {
	return fmt.Sprintf("the VPC holds %s, not the binding %s this resource last read", groupList(e.live), groupList(e.held))
}

func sameBinding(lastRead []string) func(vpcapi.BindingObservation) error {
	if lastRead == nil {
		return nil
	}
	return func(current vpcapi.BindingObservation) error {
		if !slices.Equal(current.Groups, lastRead) {
			return changedBindingError{live: current.Groups, held: lastRead}
		}
		return nil
	}
}

// If state recorded no group list, use the first writable read under the lock.
func trackBindingBeforeUpdate() func(vpcapi.BindingObservation) error {
	var compare func(vpcapi.BindingObservation) error
	return func(current vpcapi.BindingObservation) error {
		if compare != nil {
			return compare(current)
		}
		if state, _ := current.LifecycleState(); takesBinding(state) {
			compare = sameBinding(current.Groups)
		}
		return nil
	}
}

func warnChangedBinding(diags *diag.Diagnostics, vpc string, live, lastRead []string) {
	diags.AddWarning(
		"Left a binding this resource no longer holds",
		redactDiagnosticText(fmt.Sprintf("%q holds %s, and this resource last read %s there. Something else has set it "+
			"since, such as another configuration or the console. Clearing it would have taken "+
			"those groups off and put the VPC's DEFAULT group back on, so the VPC was left as it is "+
			"and this resource was only dropped from state. To put the VPC back on DEFAULT, set "+
			"its groups to [] from whatever manages it now.", vpc, groupList(live), groupList(lastRead))),
	)
}

func lastReadBinding(ctx context.Context, state vpcSecurityGroupsModel) ([]string, diag.Diagnostics) {
	from := state.Attached
	if from.IsNull() || from.IsUnknown() {
		from = state.SecurityGroups
		// An empty configuration requests the default group. It records no observation.
		if len(from.Elements()) == 0 || from.IsNull() || from.IsUnknown() {
			return nil, nil
		}
	}
	out := []string{}
	diags := from.ElementsAs(ctx, &out, false)
	return out, diags
}

var bindingWriteKey = privateKey[string]{"binding_write", "the binding write"}

func newBindingToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error.
	return hex.EncodeToString(b)
}

func (l *bindingLedger) hold(target clusterTarget, vpc string) func() {
	l.mu.Lock()
	if l.held == nil {
		l.held = map[string]*sync.Mutex{}
	}
	key := bindingKey(target, vpc)
	m, ok := l.held[key]
	if !ok {
		m = &sync.Mutex{}
		l.held[key] = m
	}
	l.mu.Unlock()
	m.Lock()
	return sync.OnceFunc(m.Unlock)
}

func (l *bindingLedger) wrote(target clusterTarget, vpc string, groups []string, token string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byVPC == nil {
		l.byVPC = map[string]bindingWrite{}
	}
	// A nil group list records an accepted write whose receipt couldn't be confirmed.
	// An empty array records a readable binding with no groups.
	l.byVPC[bindingKey(target, vpc)] = bindingWrite{groups: slices.Clone(groups), token: token}
}

func (l *bindingLedger) newerWrite(target clusterTarget, vpc, own string) (bindingWrite, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	w, ok := l.byVPC[bindingKey(target, vpc)]
	if !ok || (own != "" && w.token == own) {
		return bindingWrite{}, false
	}
	return w, true
}
