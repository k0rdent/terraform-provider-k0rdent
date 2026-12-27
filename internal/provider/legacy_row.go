package provider

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

var (
	// noUIDKey goes from a plan that sees the row's private data to its delete:
	// from the plan of a destroy, or of a replacement of an empty row. A tainted
	// row's delete doesn't get one.
	noUIDKey = privateKey[bool]{"no_uid", "the plan's word that no UID was recorded"}
)

var inFirstRelease = []string{nameSSHPublicKeysWO, "on_failed"}

// rawPrivate reads the private data of a protocol request, which the framework
// keeps as a JSON object of byte strings.
type rawPrivate []byte

func (p rawPrivate) decode() (map[string][]byte, error) {
	keys := map[string][]byte{}
	if len(p) == 0 {
		return keys, nil
	}
	if err := json.Unmarshal(p, &keys); err != nil {
		return nil, errors.New("the private data isn't a JSON object")
	}
	return keys, nil
}

// GetKey implements privateState.
func (p rawPrivate) GetKey(_ context.Context, key string) ([]byte, diag.Diagnostics) {
	keys, err := p.decode()
	if err != nil {
		return nil, diag.Diagnostics{diag.NewErrorDiagnostic("Could not read private data", err.Error())}
	}
	return keys[key], nil
}

func setPrivateKey(private []byte, name string) ([]byte, error) {
	return setPrivateValue(private, name, true)
}

func setPrivateValue(private []byte, name string, value any) ([]byte, error) {
	keys, err := rawPrivate(private).decode()
	if err != nil {
		return nil, err
	}
	if keys[name], err = json.Marshal(value); err != nil {
		return nil, err
	}
	return json.Marshal(keys)
}

func withoutPrivateKeys(private []byte, names ...string) []byte {
	keys, err := rawPrivate(private).decode()
	if err != nil || !slices.ContainsFunc(names, func(name string) bool { return keys[name] != nil }) {
		return private
	}
	maps.DeleteFunc(keys, func(name string, _ []byte) bool { return slices.Contains(names, name) })
	out, err := json.Marshal(keys)
	if err != nil {
		return private
	}
	return out
}
