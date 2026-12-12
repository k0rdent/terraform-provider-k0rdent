package realapi

import (
	"maps"
	"slices"
	"testing"
)

func TestManagedTypesFromState(t *testing.T) {
	t.Parallel()
	state := []byte(`{"values":{"root_module":{
	  "resources":[
	    {"mode":"managed","type":"k0rdent_network"},
	    {"mode":"managed","type":"k0rdent_network"},
	    {"mode":"data","type":"k0rdent_network"},
	    {"mode":"data","type":"k0rdent_project"},
	    {"mode":"managed","type":"terraform_data"}
	  ],
	  "child_modules":[{"resources":[{"mode":"managed","type":"k0rdent_subnet"}]}]
	}}}`)
	types, err := managedTypesFromState(state)
	if err != nil {
		t.Fatal(err)
	}
	got := slices.Sorted(maps.Keys(types))
	if want := []string{"k0rdent_network", "k0rdent_subnet"}; !slices.Equal(got, want) {
		t.Fatalf("managed resources = %v, want %v", got, want)
	}
}
