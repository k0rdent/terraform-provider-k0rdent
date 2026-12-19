package provider

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/tools/schemadocs"
)

// Deprecations counts every DeprecationMessage on the registered surfaces,
// the surfaces themselves and every attribute and block at any depth, and
// lists the ones that don't name the major after released as the version
// they're removed in.
func Deprecations(ctx context.Context, released int) (int, []string) {
	total := 0
	var gaps []string
	for _, s := range schemadocs.Surfaces(ctx, New("docs")()) {
		n, g := deprecationGaps(s, released)
		total += n
		gaps = append(gaps, g...)
	}
	slices.Sort(gaps)
	return total, gaps
}

func deprecationGaps(s schemadocs.Surface, released int) (int, []string) {
	next := released + 1
	count := 0
	var gaps []string
	prefix := s.Kind + " " + s.Name
	schemadocs.VisitSchemaDeprecations(s, func(path, message string) {
		if path != "" {
			path = "." + path
		}
		path = prefix + path
		count++
		m := schemadocs.RemovalVersion.FindStringSubmatch(message)
		// A major too large for an int reads as none named.
		major := 0
		if m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				major = n
			}
		}
		switch {
		case major == 0:
			gaps = append(gaps, fmt.Sprintf("%s: deprecated, and its message %q doesn't name the major version "+
				"it's removed in, which is \"removed in v%d.0.0\"", path, message, next))
		case major > next:
			gaps = append(gaps, fmt.Sprintf("%s: deprecated until v%d.0.0, which is too far: the policy removes it "+
				"in the next major, v%d.0.0", path, major, next))
		case major < next:
			gaps = append(gaps, fmt.Sprintf("%s: deprecated until v%d.0.0, which is already out: the next major is "+
				"v%d.0.0", path, major, next))
		}
	})
	slices.Sort(gaps)
	return count, gaps
}
