// realapi runs the checks that need the real API, and the record CI holds
// every pull request to. TESTING.md says what each make target runs it with.
//
//	realapi run                  fake drift, then make live, against a kind
//	                             stack. Writes ci/real-api/record.json when
//	                             both pass
//	realapi verify               fails unless the record names this tree's fake
//	                             hash and the API version in
//	                             ci/real-api/api-version
//	realapi verify-release [TREE]
//	                             the same, and the record names TREE's code
//	                             hash too. TREE is the tagged commit's
//	                             checkout, default this one
//	realapi stack-check          refuses a stack whose API images carry another
//	                             version, or holding what an earlier run left.
//	                             Creates nothing, and refuses an endpoint that
//	                             isn't on localhost
//	realapi api-version          prints the API version a run against the
//	                             endpoint meets, or fails when it can't tell
//	realapi hash fake|code|fake-list|code-list|hashing [TREE]
//	                             prints a hash, a digest of what one covers, or
//	                             the hashing version
//	realapi hardware             look/ and full/ with the switches for what kind
//	                             can't do, against the fake and a landscape
//	                             with hardware. CREATES REAL RESOURCES
//	realapi live preflight|run   make live-preflight and make live
//	realapi storage validate|run make live-storage-validate and make live-storage
//
// It runs from the repository root, as make does. Status: 0 when it passed, 1
// with what to do next on stderr otherwise, 130 or 143 when a signal stopped
// a run.
package main

import (
	"os"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func main() {
	os.Exit(realapi.Main(os.Args[1:], os.Stdout, os.Stderr))
}
