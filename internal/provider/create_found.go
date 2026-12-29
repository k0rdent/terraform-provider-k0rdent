package provider

const importRecoveryTaintCaveat = "Terraform hides taint from this lookup, so the provider can't tell an object " +
	"this state holds tainted from a create from empty state. If this state holds it tainted, Terraform plans " +
	"to replace it. If this state doesn't hold it, applying fails with \"already exists\" and deletes nothing.\n\n"
