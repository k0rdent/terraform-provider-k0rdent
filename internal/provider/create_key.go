package provider

import (
	"cmp"
	"context"
	"fmt"
	"maps"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

type createKey struct {
	id              string
	generated       bool
	derived         bool
	token           string
	durableToken    bool
	reservation     pendingDerivedCreate
	explicitReceipt string
}

// identifies reports whether a row can name the created object: by its UID, or
// by a generated ID that no other object has.
func (k createKey) identifies(uid string) bool {
	return uid != "" || k.generated
}

func (k createKey) ownershipReceipt() string {
	return cmp.Or(k.explicitReceipt, k.reservation.receipt)
}

func (k createKey) sdkKey() sdk.CreateKey {
	return sdk.CreateKey{ID: k.id, Token: k.token, Derived: k.derived && k.token == ""}
}

func newCreateKey(configured types.String, carriesToken bool) (createKey, error) {
	key := createKey{id: configured.ValueString()}
	if configured.IsNull() || configured.IsUnknown() || key.id == "" {
		suffix, err := randomHex(8)
		if err != nil {
			return createKey{}, err
		}
		key.id, key.generated = generatedIDPrefix+suffix, true
	}
	if carriesToken {
		token, err := randomHex(16)
		if err != nil {
			return createKey{}, err
		}
		key.token = token
	}
	return key, nil
}

func addCreateKeyError(diags *diag.Diagnostics, kind string, err error) {
	diags.AddError(
		fmt.Sprintf("Could not name the new %s", kind),
		fmt.Sprintf("The provider makes an id and a create token from the system's random source "+
			"before it sends a create, and reading it failed: %s. Nothing was sent.", err),
	)
}

func (k createKey) tagged(tags *map[string]string) *map[string]string {
	return copyWithCreateToken(tags, k.token, k.token)
}

func (k createKey) taggedFreeform(tags *map[string]any) *map[string]any {
	return copyWithCreateToken(tags, k.token, any(k.token))
}

// copyWithCreateToken copies tags and then writes the create token, so a
// configured tag under the same key can't replace it.
func copyWithCreateToken[V any](tags *map[string]V, token string, tagValue V) *map[string]V {
	if token == "" {
		return tags
	}
	out := map[string]V{}
	if tags != nil {
		maps.Copy(out, *tags)
	}
	out[createTokenTag()] = tagValue
	return &out
}

func createTokenOf(tags *map[string]string) string {
	if tags == nil {
		return ""
	}
	return (*tags)[createTokenTag()]
}

func keepCreateToken(tags *map[string]string, token string) *map[string]string {
	if tags == nil || token == "" {
		return tags
	}
	return copyWithCreateToken(tags, token, token)
}

func readTagUpdateTarget[B any](ctx context.Context, kind, id string, read stateRead[B], diags *diag.Diagnostics) *B {
	current, readDiags := readObject(ctx, kind, read)
	diags.Append(readDiags...)
	if diags.HasError() {
		return nil
	}
	if current == nil {
		diags.AddError(fmt.Sprintf("The %s disappeared before the update", kind), fmt.Sprintf(
			"Reading %q before updating its tags answered 404. No update was sent. Run a fresh plan to reconcile state.", id))
	}
	return current
}

func checkedCreateKey(id types.String, tags bool, kind string, diags *diag.Diagnostics) (createKey, bool) {
	key, err := newCreateKey(id, tags)
	if err != nil {
		addCreateKeyError(diags, kind, err)
	}
	return key, err == nil
}
