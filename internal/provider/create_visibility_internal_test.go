package provider

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func init() { createVisibilityWindow = 200 * time.Millisecond }

// A gateway's 502 loses the answer too, and the object can show up late.
func TestAGatewayErrorIsReadUntilTheObjectShows(t *testing.T) {
	c, sends, reads := submissionCreate(createAnswer{resp: &http.Response{StatusCode: http.StatusBadGateway, Status: "502 Bad Gateway"}}, createLookup{})
	createVisibilityReads(c)
	c.lookup = func(context.Context, string) createLookup {
		*reads++
		return createLookup{found: *reads == 3, token: "t", uid: "seen-late"}
	}
	outcome, made, diags := c.run(t.Context())
	if outcome != createDone || made.uid != "seen-late" || diags.HasError() || *sends != 1 {
		t.Errorf("outcome %v, made %+v, %d sends, %s, want the create recovered", outcome, made, *sends, diagText(diags))
	}
}
