package realapi

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// PendingSweepCreates returns the outstanding receipt IDs and their collections.
func PendingSweepCreates(list SweepList) (map[string]string, error) {
	records, err := list.readRecords()
	if err != nil {
		return nil, err
	}
	_, pending := readSweepRecords(records)
	return pending, nil
}

// RecordSweepCreateReview records evidence from an operator who checked that
// the create didn't commit or that the exact object it created is gone.
func RecordSweepCreateReview(list SweepList, key, evidence string) error {
	fields := []string{sweepCreateReviewed, key, strings.TrimSpace(evidence)}
	if !validSweepFields(fields) || strings.HasSuffix(fields[2], "!torn") {
		return errors.New("provide a receipt ID and one line of audit evidence")
	}
	return appendCheckedSweepLine(list, strings.Join(fields, "\t"), func(f *os.File) error {
		pending, err := sweepPendingInFile(f)
		if err != nil {
			return err
		}
		if pending[key] == "" {
			return fmt.Errorf("no pending create has receipt %q", key)
		}
		return nil
	})
}

func sweepPendingInFile(f *os.File) (sweepPendingCreates, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	_, records, _ := strings.Cut(string(raw), "\n")
	_, pending := readSweepRecords(records)
	return pending, nil
}
