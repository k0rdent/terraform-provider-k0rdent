package fake

const busyUntilRefused = "fake-busy-until-refused"

func holdsUntilRefused(state string, displayName *string, refused bool) bool {
	return (state == "creating" || state == "updating") && !refused && nameCarries(displayName, busyUntilRefused)
}

const busyAtFirstUpgrade = "fake-busy-at-first-upgrade"

func (c *cluster) busyForUpgrade() {
	if c.state != "active" || c.busiedForUpgrade || !nameCarries(c.displayName, busyAtFirstUpgrade) {
		return
	}
	c.busiedForUpgrade = true
	c.state, c.reads = "updating", 0
	c.start("another run's change to the cluster", "applying")
}
