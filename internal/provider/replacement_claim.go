package provider

import (
	"fmt"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

type replacementClaims struct {
	mu   sync.Mutex
	uids map[string]struct{}
}

func (c *replacementClaims) remember(uid string) {
	if c == nil || uid == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.uids == nil {
		c.uids = map[string]struct{}{}
	}
	c.uids[uid] = struct{}{}
}

func (c *replacementClaims) holds(uid func() (string, bool)) (claimed, confirmed bool) {
	if c == nil {
		return false, true
	}
	c.mu.Lock()
	none := len(c.uids) == 0
	c.mu.Unlock()
	if none {
		return false, true
	}
	current, ok := uid()
	if !ok {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, claimed = c.uids[current]
	return current != "" && claimed, true
}

func claimedByReplacement(c *replacementClaims, diags *diag.Diagnostics, kind, id string, uid func() (string, bool)) bool {
	claimed, confirmed := c.holds(uid)
	if !confirmed {
		diags.AddError(fmt.Sprintf("Could not confirm the %s's identity before deleting it", kind),
			fmt.Sprintf("This apply's create took over an existing %s, so the delete reads %s %q for its UID first. "+
				"That read failed, so the provider sent no delete. Run `terraform apply` again.",
				kind, aKindMidSentence(kind), id))
		return true
	}
	if !claimed {
		return false
	}
	diags.AddWarning(fmt.Sprintf("The replacement adopted the same %s", kind),
		fmt.Sprintf("This apply's create took over %s %q because its create token matched, so it's the object "+
			"the replacement now holds. The provider dropped the replaced copy from state and sent no delete. "+
			"To replace the %s with a new one under `create_before_destroy`, give it a new `id`.",
			aKindMidSentence(kind), id, kind))
	return true
}
