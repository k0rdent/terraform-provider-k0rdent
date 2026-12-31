package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

func TestOwnershipText(t *testing.T) {
	e := existing{kind: nameCluster, id: "c1", state: settledState, keeps: true}
	t.Run("N", func(t *testing.T) {
		var schema resource.SchemaResponse
		(&clusterResource{}).Schema(t.Context(), resource.SchemaRequest{}, &schema)
		requireOwnershipWords(t, schema.Schema.MarkdownDescription, "A refresh reporting", "accepted delete", "busy wait", "Check for another owner first")
		requireOwnershipWords(t, onCreateTimeoutSchemaAttribute().MarkdownDescription, "with or without a durable token", "execution proof", "saves no row")
	})
	t.Run("O", func(t *testing.T) {
		var d diag.Diagnostics
		e.warnTokenMismatch(&d)
		requireOwnershipWords(t, d[0].Detail(), "its token isn't the configured one", "If nothing else manages it", "choose another `id`")
	})
	t.Run("P", func(t *testing.T) {
		var d diag.Diagnostics
		e.warnUnownedReplacement(&d)
		foundObject{kind: nameNetwork, key: createKey{id: "n"}, live: createLookup{found: true, owner: "c1"}}.warn(&d)
		for _, item := range d {
			if strings.Contains(item.Detail(), "destroy -refresh=false") {
				t.Error(item.Detail())
			}
		}
		requireOwnershipWords(t, e.replacementAdvice(), "tainted, the apply can delete it", "untaint it")
		requireOwnershipWords(t, d[1].Detail(), "destroy-first", "create-before-destroy")
	})
}

func requireOwnershipWords(t *testing.T, message string, words ...string) {
	t.Helper()
	for _, word := range words {
		if !strings.Contains(message, word) {
			t.Errorf("missing %q", word)
		}
	}
}
