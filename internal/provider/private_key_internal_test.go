package provider

import (
	"context"
	"testing"
)

// The `uid` and `failed_read` keys are read and written in their v0.1.0
// bytes, so state an earlier version wrote keeps working, and one written now reads there.
func TestReleasedPrivateKeysKeepTheirBytes(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		write func(memPrivate)
		raw   string
		read  func(memPrivate) any
		want  any
	}{
		{
			name:  "uid",
			write: func(p memPrivate) { recordUID(ctx, p, "00000000-0000-4000-8000-000000000001") },
			raw:   `"00000000-0000-4000-8000-000000000001"`,
			read:  func(p memPrivate) any { return heldUID(ctx, p) },
			want:  "00000000-0000-4000-8000-000000000001",
		},
		{
			name: "failed_read",
			write: func(p memPrivate) {
				recordFailed(ctx, p, failedState, failedRead{Reason: "QUOTA", Detail: "no room"})
			},
			raw:  `{"reason":"QUOTA","detail":"no room"}`,
			read: func(p memPrivate) any { return lastFailed(ctx, p) },
			want: failedRead{Reason: "QUOTA", Detail: "no room"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			written := memPrivate{}
			tc.write(written)
			if got := string(written[tc.name]); got != tc.raw {
				t.Errorf("wrote %s, want %s", got, tc.raw)
			}
			if got := tc.read(memPrivate{tc.name: []byte(tc.raw)}); got != tc.want {
				t.Errorf("read %#v, want %#v", got, tc.want)
			}
		})
	}
	cleared := memPrivate{"failed_read": []byte(`{"reason":"QUOTA"}`)}
	recordFailed(ctx, cleared, "active", failedRead{})
	if _, held := cleared["failed_read"]; held {
		t.Error("a read of a cluster that isn't failed kept the failed reason")
	}
}
