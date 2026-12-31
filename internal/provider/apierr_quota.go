package provider

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const reasonQuotaExceeded = "QUOTA_EXCEEDED"

type quotaRefusal struct {
	Dimension    string `json:"dimension"`
	Requested    int64  `json:"requested"`
	Admissible   int64  `json:"admissible"`
	BindingScope string `json:"bindingScope"`
	Scopes       []struct {
		Scope    string `json:"scope"`
		TargetID string `json:"targetId"`
		Limit    int64  `json:"limit"`
		Used     int64  `json:"used"`
		Headroom int64  `json:"headroom"`
	} `json:"scopes"`
}

func quotaRefusals(apiErr *k0rdent.APIError) []quotaRefusal {
	var out []quotaRefusal
	for _, d := range apiErr.Details {
		if d[nameReason] != reasonQuotaExceeded || d["metadata"] == nil {
			continue
		}
		raw, err := json.Marshal(d["metadata"])
		if err != nil {
			continue
		}
		var q quotaRefusal
		if json.Unmarshal(raw, &q) != nil || q.Dimension == "" {
			continue
		}
		out = append(out, q)
	}
	return out
}

func writeQuotaRefusals(b *strings.Builder, apiErr *k0rdent.APIError) {
	for _, q := range quotaRefusals(apiErr) {
		fmt.Fprintf(b, "\n\nQuota %s: requested %d, admissible %d", q.Dimension, q.Requested, q.Admissible)
		if q.BindingScope != "" {
			fmt.Fprintf(b, ", binding scope %s", q.BindingScope)
		}
		b.WriteString(".")
		for _, s := range q.Scopes {
			fmt.Fprintf(b, "\n  %s %s: limit %d, used %d, headroom %d", s.Scope, s.TargetID, s.Limit, s.Used, s.Headroom)
		}
	}
}
