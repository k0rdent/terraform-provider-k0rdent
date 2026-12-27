package releasenotes_test

import (
	"slices"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/releasenotes"
)

func TestReleasesReturnsDatedUpgradeCandidatesInFileOrder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		changelog string
		want      []string
	}{
		{
			name: "both heading styles and duplicate history",
			changelog: "# Changelog\n" +
				"## 2.0.0 (Unreleased)\n" +
				"## 1.10.0-rc.2 (November 3, 2026)\n" +
				"## [1.9.0] - 2026-10-20\r\n" +
				"## 1.8.0 (October 2, 2026)\n" +
				"## [1.10.0-rc.2] - 2026-11-03, copied from release notes\n",
			want: []string{"1.10.0-rc.2", "1.9.0", "1.8.0"},
		},
		{
			name: "no published headings",
			changelog: "## [Unreleased]\n" +
				"## [3.2.0] - planned for 2026-12-25\n" +
				"## [3.1.0] - 2026-12-181\n" +
				"### 3.0.0 (November 10, 2026)\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := releasenotes.Releases([]byte(tc.changelog)); !slices.Equal(got, tc.want) {
				t.Errorf("release candidates = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReleasedMajorTracksHighestDatedMajor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		changelog string
		want      int
	}{
		{
			name: "newer maintenance release and dated prerelease",
			changelog: "## 11.0.0 (Unreleased)\n" +
				"## [9.3.1] - 2026-12-18\n" +
				"## 10.0.0-rc.1 (December 12, 2026)\n" +
				"## [9.2.0] - 2026-11-08\n",
			want: 10,
		},
		{
			name:      "only planned releases",
			changelog: "## 1.0.0 (Unreleased)\n## [0.6.0] - planned\n",
			want:      0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := releasenotes.ReleasedMajor([]byte(tc.changelog)); got != tc.want {
				t.Errorf("released major for deprecation policy = %d, want %d", got, tc.want)
			}
		})
	}
}
