package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

const derivedOwnershipTag = "terraform-provider-k0rdent/create-receipt"

var ownershipReceiptKey = privateKey[string]{"derived_ownership_receipt", "the object's create receipt"}

var errMissingCreateReceipt = errors.New("the platform no longer reports the recorded create receipt. Verify ownership and plan again before deleting")

// A replacement writes a new receipt. Losing the old one alone cannot confirm a handoff.
func receiptSuperseded(held, current string) (bool, error) {
	if held != "" && current == "" {
		return false, errMissingCreateReceipt
	}
	return held != current, nil
}

func ownershipReceipt[V any](tags *map[string]V) string {
	if tags == nil {
		return ""
	}
	if receipt, ok := any((*tags)[derivedOwnershipTag]).(string); ok {
		return receipt
	}
	return ""
}

func withOwnershipReceipt[V any](tags *map[string]V, receipt V) *map[string]V {
	marked := make(map[string]V)
	if tags != nil {
		maps.Copy(marked, *tags)
	}
	marked[derivedOwnershipTag] = receipt
	return &marked
}

func receiptDigest(receipt string) string {
	if receipt == "" {
		return ""
	}
	return tokenDigest(receipt)
}

func tokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func recordOwnershipReceipt(ctx context.Context, private privateWriter, receipt string, ds *diag.Diagnostics) {
	if receipt != "" {
		ds.Append(ownershipReceiptKey.set(ctx, private, receipt)...)
	}
}
