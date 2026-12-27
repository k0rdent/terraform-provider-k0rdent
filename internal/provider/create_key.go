package provider

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

type createKey struct {
	id           string
	generated    bool
	derived      bool
	token        string
	durableToken bool
	// hasTags says that this kind of object could carry a create token. Only a
	// plan sets it, since an apply always has a token for such a kind.
	hasTags bool
	// adoptUID is `adopt_uid`, the one existing object this create may take over.
	adoptUID        string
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
	return sdk.CreateKey{ID: k.id, Token: k.token}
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

func checkedCreateKey(id types.String, tags bool, kind string, diags *diag.Diagnostics) (createKey, bool) {
	key, err := newCreateKey(id, tags)
	if err != nil {
		addCreateKeyError(diags, kind, err)
	}
	return key, err == nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// derivedIDScope is the region, project (or organization), and resource type
// that qualify a derived ID on a platform endpoint.
type derivedIDScope struct {
	target       clusterTarget
	resourceType string
}

func (s derivedIDScope) derive(token string) string {
	return sdk.DeriveCreateID(s.target.project, s.target.region, s.resourceType, token)
}

const (
	unnamedCreateSummary = "This create needs an `id` or a `create_token`"
	unnamedCreateReason  = "Without either, the next run couldn't find the object again if this one stops before it saves state."
	unnamedCreateFix     = "Set `id`, or set `create_token` and the provider derives the ID from it."
)

// legacyToken is the only form v0.1.0 gives a create token.
var legacyToken = regexp.MustCompile(`^[0-9a-f]{32}$`)
