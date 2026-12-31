package provider

import (
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	slashpath "path"
	"strconv"
	"strings"
	"time"
)

// Alias processes publish only apply results here. The parent command scopes
// the records to one invocation, including the apply of a saved plan.
type aliasApplyKey struct{}

type aliasApply struct {
	root *os.Root
	dir  string
}

func aliasApplyFor(ctx context.Context, uid string) aliasApply {
	meta, ok := ctx.Value(aliasApplyKey{}).(*Meta)
	if !ok || meta == nil || meta.command == "" || uid == "" {
		return aliasApply{}
	}
	root, dir := meta.aliasObject(uid, "apply")
	return aliasApply{root: root, dir: dir}
}

const (
	aliasApplyPoll = 20 * time.Millisecond
	aliasClaim     = "claim"
	aliasDelete    = "delete"
)

func (a aliasApply) lock(ctx context.Context) (func(), error) {
	name := slashpath.Join(a.dir, "lock")
	for ctx.Err() == nil {
		err := a.root.Mkdir(name, 0o700)
		if err == nil {
			return func() { a.remove(name) }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if err := sleepOrCancel(ctx, aliasApplyPoll); err != nil {
			return nil, err
		}
	}
	return nil, ctx.Err()
}

func (a aliasApply) remove(name string) {
	if err := a.root.Remove(name); err != nil {
		slog.Debug("could not remove an alias apply marker", "error", err)
	}
}

func (a aliasApply) marker(action, mark string) string {
	return slashpath.Join(a.dir, action+"-"+strconv.Itoa(os.Getpid())+"-"+mark)
}

func (a aliasApply) begin(ctx context.Context, mark string) bool {
	unlock, err := a.lock(ctx)
	if err != nil {
		return false
	}
	defer unlock()
	entries, err := fs.ReadDir(a.root.FS(), a.dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if a.peer(entry.Name(), aliasDelete) {
			return false
		}
	}
	return a.root.WriteFile(a.marker(aliasClaim, mark), nil, 0o600) == nil
}

func (a aliasApply) finish(ctx context.Context, mark string, saved bool) {
	// Publish the result even if Terraform cancelled the create.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	unlock, err := a.lock(ctx)
	if err != nil {
		return // Leave the pending marker to block deletion by another alias.
	}
	defer unlock()
	result := "failed"
	if saved {
		result = "saved"
	}
	if err := a.root.Rename(a.marker(aliasClaim, mark), a.marker(result, mark)); err != nil {
		// Leave the pending marker to block deletion by another alias.
		slog.DebugContext(ctx, "could not publish an alias takeover result", "error", err)
	}
}

func (a aliasApply) peer(name, action string) bool {
	return strings.HasPrefix(name, action+"-") &&
		!strings.HasPrefix(name, action+"-"+strconv.Itoa(os.Getpid())+"-")
}

func (a aliasApply) deletion(ctx context.Context, mark string) (func(), deleteFate, error) {
	if a.root == nil {
		return noDeleteCleanup, goesOut, nil
	}
	waiting := false
	for {
		done, fate, err := a.tryDelete(ctx, mark)
		if err != nil && waiting {
			// The next lock or read can fail as the wait expires. A peer
			// was already taking the object over, even if this process can't see
			// how it ended.
			fate = beingTaken
		}
		if err != nil || fate != beingTaken {
			return done, fate, err
		}
		waiting = true
		if err := sleepOrCancel(ctx, aliasApplyPoll); err != nil {
			return nil, beingTaken, err
		}
	}
}

func (a aliasApply) tryDelete(ctx context.Context, mark string) (func(), deleteFate, error) {
	unlock, err := a.lock(ctx)
	if err != nil {
		return nil, cannotTell, err
	}
	defer unlock()
	entries, err := fs.ReadDir(a.root.FS(), a.dir)
	if err != nil {
		return nil, cannotTell, err
	}
	if fate := a.claimFate(entries, mark); fate != goesOut {
		return nil, fate, nil
	}
	// Multiple old copies can ask for deletion. Each keeps its reservation
	// until its own delete ends.
	name := a.marker(aliasDelete, rand.Text())
	if err := a.root.WriteFile(name, nil, 0o600); err != nil {
		return nil, cannotTell, err
	}
	return func() { a.remove(name) }, goesOut, nil
}

func (a aliasApply) claimFate(entries []fs.DirEntry, mark string) deleteFate {
	fate := goesOut
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case a.peer(name, "saved") && (mark == "" || !strings.HasSuffix(name, "-"+mark)):
			return leavesObject
		case a.peer(name, aliasClaim):
			fate = beingTaken
		case a.peer(name, "failed") && fate == goesOut:
			fate = takeoverFailed
		}
	}
	return fate
}

func noDeleteCleanup() {
	// This path has no delete reservation left to release.
}
