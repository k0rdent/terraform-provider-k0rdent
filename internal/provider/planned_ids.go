package provider

const refusedDestroyAdvice = "`terraform destroy` plans this configuration first, so it's refused too. " +
	"To destroy without changing the configuration, run `terraform destroy -refresh=false`."
