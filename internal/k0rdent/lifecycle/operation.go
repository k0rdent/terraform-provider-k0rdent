// Package lifecycle contains the shared models for resource operations.
package lifecycle

import "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"

type operationFields k0rdent.Operation

// Operation is the wire operation with its progress in a typed, inspectable
// form. The embedded wire fields are promoted, so callers read them directly.
type Operation struct {
	operationFields

	Progress *Progress `json:"progress,omitempty"`
}

type progressFields k0rdent.OperationProgress

// Progress reports how far an operation has come, with the completed and total
// stage counts and a breakdown by stage state.
type Progress struct {
	progressFields

	// Completed counts stages that are done or skipped.
	Completed *int64       `json:"completed,omitempty"`
	Total     *int64       `json:"total,omitempty"`
	Counts    *StageCounts `json:"counts,omitempty"`
}

// StageCounts counts an operation's stages in each state.
type StageCounts struct {
	Done       int64 `json:"done"`
	Failed     int64 `json:"failed"`
	InProgress int64 `json:"inProgress"`
	Pending    int64 `json:"pending"`
	Skipped    int64 `json:"skipped"`
}

// FromWire converts a wire operation into its typed view, copying the counters
// so the result outlives the response. A nil operation stays nil.
func FromWire(operation *k0rdent.Operation) *Operation {
	if operation == nil {
		return nil
	}
	out := &Operation{operationFields: operationFields(*operation)}
	out.operationFields.Progress = nil
	if progress := operation.Progress; progress != nil {
		view := &Progress{progressFields: progressFields(*progress)}
		if progress.Completed != nil {
			view.Completed = new(int64(*progress.Completed))
		}
		if progress.Total != nil {
			view.Total = new(int64(*progress.Total))
		}
		if counts := progress.Counts; counts != nil {
			view.Counts = &StageCounts{Done: int64(counts.Done), Failed: int64(counts.Failed),
				InProgress: int64(counts.InProgress), Pending: int64(counts.Pending), Skipped: int64(counts.Skipped)}
		}
		out.Progress = view
	}
	return out
}
