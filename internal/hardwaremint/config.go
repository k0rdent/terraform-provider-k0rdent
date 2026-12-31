// Package hardwaremint coordinates the release runner's token requests across
// processes. The schedule stores no credentials.
package hardwaremint

const (
	// FileEnv names the private release proof directory's schedule file.
	FileEnv = "K0RDENT_RELEASE_MINT_FILE"
	// HostEnv restricts the schedule to the release's hardware API host.
	HostEnv = "K0RDENT_RELEASE_MINT_HOST"
)
