package provider

const HardcodedValuesLink = "../guides/hardcoded-values.md"

const HardcodedValuesIndexLink = "guides/hardcoded-values.md"

func knownGap(why string) string {
	return " **Known gap.** " + why + " The [hardcoded values](" + HardcodedValuesLink +
		") guide names the side that has to change."
}
