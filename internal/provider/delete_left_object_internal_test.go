package provider

import (
	"context"
	"testing"
)

func TestDeleteLeftObject(t *testing.T) {
	t.Parallel()
	const path = "/v1/clusters/a"
	for name, tc := range map[string]struct {
		seen *deleteAnswers
		want bool
	}{
		"not a watched delete":       {nil, false},
		"ended before it began":      {&deleteAnswers{}, false},
		"read failed, nothing sent":  {&deleteAnswers{path: path}, true},
		"refused":                    {&deleteAnswers{path: path, sent: 2}, true},
		"accepted":                   {&deleteAnswers{path: path, sent: 1, accepted: 1}, false},
		"already on its way out":     {&deleteAnswers{path: path, polling: true}, false},
		"answer lost":                {&deleteAnswers{path: path, sent: 1, lost: []lostDeleteAnswer{{1, "EOF"}}}, false},
		"cut off":                    {&deleteAnswers{path: path, sent: 1, cutOff: 1}, false},
		"last answer from an outage": {&deleteAnswers{path: path, sent: 1, unreachable: true}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			if tc.seen != nil {
				ctx = context.WithValue(ctx, deleteAnswersKey{}, tc.seen)
			}
			if got := deleteLeftObject(ctx); got != tc.want {
				t.Errorf("deleteLeftObject = %v, want %v", got, tc.want)
			}
		})
	}
}
