package acceptance

import (
	"net/http"
	"time"
)

// The kept create has at most 100ms to read the VPC with a 1s create timeout.
// Reproduce a slow response without putting load on the test machine.
func delayKeptClusterVPC(resp *http.Response) error {
	req := resp.Request
	if req.Method != http.MethodGet || req.URL.Path != accProjectPath+"/networking/vpcs" || req.URL.Query().Get("clusterId") == "" {
		return nil
	}
	delay := time.NewTimer(150 * time.Millisecond)
	defer delay.Stop()
	select {
	case <-req.Context().Done():
		return req.Context().Err()
	case <-delay.C:
		return nil
	}
}
