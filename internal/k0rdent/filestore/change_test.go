package filestore

import (
	"encoding/json"
	"testing"
)

func TestChangeStopped(t *testing.T) {
	for name, tc := range map[string]struct {
		body                          string
		stopped, undelivered, settled bool
	}{
		"settled":         {`{"state":"active","operation":{"status":"succeeded"}}`, false, false, true},
		"running":         {`{"state":"active","reconciling":true,"operation":{"status":"running"}}`, false, false, false},
		"failed resize":   {`{"state":"active","reconciling":true,"stateReason":"STORAGE_ERROR","operation":{"status":"failed"}}`, true, true, false},
		"no operation":    {`{"state":"active","reconciling":true,"stateReason":"STORAGE_ERROR"}`, true, true, false},
		"creating":        {`{"state":"creating","reconciling":true,"operation":{"status":"running"}}`, false, false, false},
		"failed create":   {`{"state":"failed","reconciling":true,"stateReason":"STORAGE_ERROR","operation":{"status":"failed"}}`, false, false, false},
		"failed teardown": {`{"state":"deleting","reconciling":true,"stateReason":"STORAGE_ERROR","operation":{"status":"failed"}}`, false, false, false},
		"failed revoke": {`{"state":"active","reconciling":true,"operation":{"status":"failed"},
			"consumerStatus":[{"ref":"10.0.0.1","state":"deleting","stateReason":"STORAGE_ERROR"}]}`, true, true, false},
		"failed revoke without an operation": {`{"state":"active","reconciling":true,
			"consumerStatus":[{"ref":"10.0.0.1","state":"deleting","stateReason":"STORAGE_ERROR"}]}`, true, true, false},
		"revoke tried again": {`{"state":"active","reconciling":true,"operation":{"status":"running"},
			"consumerStatus":[{"ref":"10.0.0.1","state":"deleting","stateReason":"STORAGE_ERROR"}]}`, false, false, false},
		"failed grant alone": {`{"state":"active","reconciling":true,"operation":{"status":"failed"},
			"consumerStatus":[{"ref":"g","state":"failed","stateReason":"GROUP_NO_READY_HOSTS"}]}`, true, false, true},
		"failed grant tried again": {`{"state":"active","reconciling":true,"operation":{"status":"running"},
			"consumerStatus":[{"ref":"10.0.0.1","state":"failed","stateReason":"STORAGE_ERROR"}]}`, false, false, false},
		"no mount targets": {`{"state":"active","stateReason":"STORAGE_EXPORT_PATH_EMPTY","operation":{"status":"failed"}}`, true, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			var store FileStore
			if err := json.Unmarshal([]byte(tc.body), &store); err != nil {
				t.Fatal(err)
			}
			if got := store.ChangeStopped(); got != tc.stopped {
				t.Errorf("ChangeStopped = %t, want %t", got, tc.stopped)
			}
			if got := store.Undelivered(); got != tc.undelivered {
				t.Errorf("Undelivered = %t, want %t", got, tc.undelivered)
			}
			if got := store.ConsumersSettled(); got != tc.settled {
				t.Errorf("ConsumersSettled = %t, want %t", got, tc.settled)
			}
		})
	}
}
