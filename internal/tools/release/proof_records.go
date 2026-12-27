package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
)

const (
	recordDirectory    = "ci/real-api"
	kindRecordName     = "record.json"
	hardwareRecordName = "hardware-record.json"
	gitDirectoryMode   = "40000"
	gitRegularMode     = "100644"
)

// releaseRecordName is the real-API record that a release run writes.
func releaseRecordName(environment string) string {
	if environment == proofHardware {
		return hardwareRecordName
	}
	return kindRecordName
}

// writeReleaseReceipt binds the receipt to the record its run left in the
// checkout, so the record can be committed after the run but not edited.
func writeReleaseReceipt(directory string, receipt releaseReceipt) error {
	body, err := os.ReadFile(filepath.Join(recordDirectory, releaseRecordName(receipt.Environment)))
	switch {
	case err == nil:
		receipt.Record = plumbing.ComputeHash(plumbing.BlobObject, body).String()
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("read the %s run's record: %w", receipt.Environment, err)
	}
	return writeHardwareJSON(filepath.Join(directory, receipt.Environment+".json"), receipt)
}

// verifyRecordCommit accepts a tagged tree that adds only the two records to
// the tested tree. The tested tree object may not be fetched, so the receipt
// carries its source hash. Each receipt answers for its own run's record.
func (r releaseReceipt) verifyRecordCommit(dir, tagged string) error {
	if !proofCommit.MatchString(r.Source) {
		return errors.New("needs a full source tree SHA in version 3")
	}
	sources, err := taggedSources(dir, tagged)
	if err != nil {
		return err
	}
	if !slices.Contains(sources, r.Source) {
		return fmt.Errorf("is for tree %s, want %s. They differ outside the two real-API records", r.Tree, tagged)
	}
	if r.Tree == tagged {
		return nil
	}
	name := releaseRecordName(r.Environment)
	var committed string
	if _, err := rewriteRecordTree(dir, tagged, func(entries []treeEntry) []treeEntry {
		for _, entry := range entries {
			if entry.name == name {
				committed = entry.object
			}
		}
		return entries
	}); err != nil {
		return err
	}
	if committed != r.Record {
		return fmt.Errorf("doesn't match the tagged %s/%s. Commit the file that run wrote without changes", recordDirectory, name)
	}
	return nil
}

// sourceTree is the hash of a tree with both records' contents emptied. It
// keeps their names and modes, so only their contents can change.
func sourceTree(dir, tree string) (string, error) {
	return rewriteRecordTree(dir, tree, emptyRecords)
}

// taggedSources lists the source hashes a tested tree may have had. The
// hardware run can add its record, so the second hash leaves that file out.
func taggedSources(dir, tagged string) ([]string, error) {
	complete, err := sourceTree(dir, tagged)
	if err != nil {
		return nil, err
	}
	withoutHardware, err := rewriteRecordTree(dir, tagged, func(entries []treeEntry) []treeEntry {
		return emptyRecords(slices.DeleteFunc(entries, func(entry treeEntry) bool { return entry.name == hardwareRecordName }))
	})
	return []string{complete, withoutHardware}, err
}

func emptyRecords(entries []treeEntry) []treeEntry {
	for i := range entries {
		if entries[i].isRecord() {
			entries[i].object = plumbing.ComputeHash(plumbing.BlobObject, nil).String()
		}
	}
	return entries
}

type treeEntry struct{ mode, name, object string }

func (e treeEntry) isRecord() bool {
	return e.name == kindRecordName || e.name == hardwareRecordName
}

// rewriteRecordTree applies edit to ci/real-api and returns the hash of the
// resulting root tree. It writes nothing to the repository.
func rewriteRecordTree(dir, tree string, edit func([]treeEntry) []treeEntry) (string, error) {
	return rewriteTree(dir, tree, strings.Split(recordDirectory, "/"), edit)
}

func rewriteTree(dir, tree string, path []string, edit func([]treeEntry) []treeEntry) (string, error) {
	entries, err := readTree(dir, tree)
	if err != nil {
		return "", err
	}
	if len(path) == 0 {
		for _, entry := range entries {
			if entry.isRecord() && entry.mode != gitRegularMode {
				return "", fmt.Errorf("has mode %s for %s/%s, want a regular file", entry.mode, recordDirectory, entry.name)
			}
		}
		return hashTree(edit(entries)), nil
	}
	index := slices.IndexFunc(entries, func(entry treeEntry) bool { return entry.name == path[0] })
	if index < 0 {
		return tree, nil
	}
	if entries[index].mode != gitDirectoryMode {
		return "", fmt.Errorf("has mode %s for %s in %s, want a directory", entries[index].mode, path[0], recordDirectory)
	}
	if entries[index].object, err = rewriteTree(dir, entries[index].object, path[1:], edit); err != nil {
		return "", err
	}
	return hashTree(entries), nil
}

func readTree(dir, tree string) ([]treeEntry, error) {
	raw, err := proofTree(dir, tree)
	if err != nil {
		return nil, fmt.Errorf("read tree %s: %w", tree, err)
	}
	var entries []treeEntry
	var object plumbing.Hash
	for len(raw) > 0 {
		header, rest, ended := bytes.Cut(raw, []byte{0})
		mode, name, named := strings.Cut(string(header), " ")
		if !ended || !named || len(rest) < len(object) {
			return nil, fmt.Errorf("tree %s is malformed", tree)
		}
		raw = rest[copy(object[:], rest):]
		entries = append(entries, treeEntry{mode: mode, name: name, object: object.String()})
	}
	return entries, nil
}

func hashTree(entries []treeEntry) string {
	var raw bytes.Buffer
	for _, entry := range entries {
		object := plumbing.NewHash(entry.object)
		raw.WriteString(entry.mode + " " + entry.name + "\x00")
		raw.Write(object[:])
	}
	return plumbing.ComputeHash(plumbing.TreeObject, raw.Bytes()).String()
}
