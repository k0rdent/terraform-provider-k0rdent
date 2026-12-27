package provider

func replacementRisk(kind string) string {
	advice := "Replacement can destroy the held object. A destroy-first plan attempts deletion first. A create-before-destroy plan can claim the existing object when supported, or refuse the create before deletion."
	switch kind {
	case nameCluster:
		advice += " A busy cluster delete can request cancellation or wait under `on_destroy_busy`. Either can time out."
	case nameNetwork:
		advice += " A busy network delete waits and can time out."
	}
	return advice
}
