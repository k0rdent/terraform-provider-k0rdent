package provider

import (
	"context"
	"errors"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// ownershipDigestType keeps the wire type a string while requiring the form
// of a SHA-256 digest at the state boundary.
type ownershipDigestType struct{ basetypes.StringType }

type ownershipDigestValue struct{ basetypes.StringValue }

var ownershipDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (t ownershipDigestType) Equal(other attr.Type) bool {
	_, ok := other.(ownershipDigestType)
	return ok
}

func (t ownershipDigestType) ValueType(context.Context) attr.Value { return ownershipDigestValue{} }

func (t ownershipDigestType) ValueFromTerraform(ctx context.Context, input tftypes.Value) (attr.Value, error) {
	value, err := t.StringType.ValueFromTerraform(ctx, input)
	if err != nil {
		return nil, err
	}
	str, ok := value.(basetypes.StringValue)
	if !ok {
		return nil, errors.New("the cluster ownership digest must be a string")
	}
	digest := ownershipDigestValue{str}
	return digest, digest.validate()
}

func (t ownershipDigestType) ValueFromString(_ context.Context, value basetypes.StringValue) (basetypes.StringValuable, diag.Diagnostics) {
	digest := ownershipDigestValue{value}
	var ds diag.Diagnostics
	if err := digest.validate(); err != nil {
		ds.AddError("Invalid ownership digest", err.Error())
	}
	return digest, ds
}

func (v ownershipDigestValue) Equal(other attr.Value) bool {
	value, ok := other.(ownershipDigestValue)
	return ok && v.StringValue.Equal(value.StringValue)
}

func (v ownershipDigestValue) Type(context.Context) attr.Type { return ownershipDigestType{} }

func (v ownershipDigestValue) ToTerraformValue(ctx context.Context) (tftypes.Value, error) {
	if err := v.validate(); err != nil {
		return tftypes.Value{}, err
	}
	return v.StringValue.ToTerraformValue(ctx)
}

func (v ownershipDigestValue) validate() error {
	if !v.IsNull() && !v.IsUnknown() && !ownershipDigestPattern.MatchString(v.ValueString()) {
		return errors.New("the cluster ownership value must be a SHA-256 digest")
	}
	return nil
}
