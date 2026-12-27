// Command fakeapi serves the provider's fake platform API.
package main

import "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"

func main() {
	fake.RunCommand()
}
