package provider

// The reason comes from the read that found the failure, since the cluster may
// already be gone by the time the wait is reported.
type failedClusterWait struct {
	error
	reason string
	// undated reports that the last read doesn't show how long ago the
	// platform failed the cluster.
	undated bool
}

func (e failedClusterWait) Unwrap() error { return e.error }
