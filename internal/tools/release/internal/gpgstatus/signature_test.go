package gpgstatus

import (
	"slices"
	"strings"
	"testing"
)

func TestValidSignatureFields(t *testing.T) {
	t.Parallel()
	// Fingerprint-shaped placeholders. Only their positions in the record matter.
	signer := strings.Repeat("1", 40)
	primary := strings.Repeat("2", 40)
	other := strings.Repeat("3", 40)
	validsig := func(fpr, primaryFpr string) string {
		return "[GNUPG:] VALIDSIG " + fpr + " 2026-12-10 1796900000 0 4 0 1 10 00 " + primaryFpr
	}
	bySigner := func(fpr string) func([]string) bool {
		return func(f []string) bool { return f[2] == fpr }
	}
	tests := []struct {
		name   string
		status string
		match  func([]string) bool
		want   string
	}{
		{
			name: "returns the first accepted record",
			status: "[GNUPG:] NEWSIG\n" + validsig(signer, primary) + "\n" +
				validsig(signer, other) + "\n[GNUPG:] TRUST_UNDEFINED 0 pgp\n",
			match: bySigner(signer),
			want:  signer,
		},
		{
			name:   "skips a record the match refuses",
			status: validsig(other, primary) + "\n" + validsig(signer, primary) + "\n",
			match:  bySigner(signer),
			want:   signer,
		},
		{
			name:   "refuses when no record matches",
			status: validsig(other, primary) + "\n",
			match:  bySigner(signer),
		},
		{
			name: "ignores lines without the status prefix",
			status: "[UNRELATED:] VALIDSIG " + signer + "\nVALIDSIG " + signer + "\n" +
				"[GNUPG:]VALIDSIG " + signer + "\n",
			match: func([]string) bool { return true },
		},
		{
			name:   "ignores other status keywords",
			status: "[GNUPG:] GOODSIG " + signer + " good\n[GNUPG:] ERRSIG " + signer + "\n",
			match:  func([]string) bool { return true },
		},
		{
			name:   "never calls the match on a record without fields",
			status: "[GNUPG:] VALIDSIG\n[GNUPG:] VALIDSIG \n",
			match:  func(f []string) bool { return f[2] != "" },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := ValidSignatureFields([]byte(tt.status), tt.match)
			if tt.want == "" {
				if got != nil {
					t.Fatalf("got %q, want no record", got)
				}
				return
			}
			want := []string{"[GNUPG:]", "VALIDSIG", tt.want, "2026-12-10", "1796900000", "0", "4", "0", "1", "10", "00", primary}
			if !slices.Equal(got, want) {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}
