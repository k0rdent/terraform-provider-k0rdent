package provider

import (
	"context"
	"maps"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const defaultTagsAttribute = "default_tags"

func defaultTagsFrom(ctx context.Context, v types.Map) (defaultTags, diag.Diagnostics) {
	if v.IsNull() {
		return defaultTags{}, nil
	}
	if !fullyKnown(v) {
		return defaultTags{unknown: true}, nil
	}
	out := map[string]string{}
	diags := v.ElementsAs(ctx, &out, false)
	return defaultTags{tags: out}, diags
}

// Unknown before Configure: empty would plan tags the apply then contradicts.
func (m *Meta) defaultTags() defaultTags {
	if m == nil {
		return defaultTags{unknown: true}
	}
	return m.DefaultTags
}

func (d defaultTags) merge(ctx context.Context, tags types.Map) (types.Map, diag.Diagnostics) {
	if d.unknown || !fullyKnown(tags) {
		return types.MapUnknown(types.StringType), nil
	}
	own := map[string]string{}
	var diags diag.Diagnostics
	if !tags.IsNull() {
		diags.Append(tags.ElementsAs(ctx, &own, false)...)
	}
	return types.MapValueFrom(ctx, types.StringType, overlay(d.tags, own))
}

func overlay(base, top map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(top))
	maps.Copy(out, base)
	maps.Copy(out, top)
	return out
}

func (d defaultTags) attribute(answer, priorTags, priorAll types.Map) (tags, all types.Map) {
	answered := stringElements(answer)
	all = types.MapValueMust(types.StringType, mapElements(answered))
	if answer.IsNull() {
		return answer, all
	}

	written := stringElements(priorTags)
	inherited := inheritedTags(priorTags, priorAll)
	own := map[string]string{}
	for k, v := range answered {
		if _, wrote := written[k]; !wrote && (d.supplies(k, v) || isPair(inherited, k, v)) {
			continue
		}
		own[k] = v
	}
	return types.MapValueMust(types.StringType, mapElements(own)), all
}

func (d defaultTags) supplies(k, v string) bool {
	return !d.unknown && isPair(d.tags, k, v)
}

// onlyTheyDiffer reports whether an object with the held tags lacks nothing of
// the resource's own tags, and has no other tag than one a default tag names.
func (d defaultTags) onlyTheyDiffer(held, own map[string]string) bool {
	if d.unknown {
		return false
	}
	for k, v := range own {
		if !isPair(held, k, v) {
			return false
		}
	}
	for k := range held {
		_, configured := own[k]
		if _, named := d.tags[k]; !configured && !named {
			return false
		}
	}
	return true
}

func isPair(m map[string]string, k, v string) bool {
	got, ok := m[k]
	return ok && got == v
}

func inheritedTags(tags, all types.Map) map[string]string {
	written := stringElements(tags)
	out := map[string]string{}
	for k, v := range stringElements(all) {
		if _, ok := written[k]; !ok {
			out[k] = v
		}
	}
	return out
}

type providerDefaults struct {
	mu   sync.Mutex
	set  bool
	tags defaultTags
}

func (c *providerDefaults) store(d defaultTags) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.set, c.tags = true, d
}

func (c *providerDefaults) load() defaultTags {
	if c == nil {
		return defaultTags{unknown: true}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.set {
		return defaultTags{unknown: true}
	}
	return c.tags
}

func stringElements(m types.Map) map[string]string {
	out := map[string]string{}
	if m.IsNull() || m.IsUnknown() {
		return out
	}
	for k, v := range m.Elements() {
		if s, ok := v.(types.String); ok && !s.IsNull() && !s.IsUnknown() {
			out[k] = s.ValueString()
		}
	}
	return out
}

func mapElements(m map[string]string) map[string]attr.Value {
	out := make(map[string]attr.Value, len(m))
	for k, v := range m {
		out[k] = types.StringValue(v)
	}
	return out
}

func fullyKnown(m types.Map) bool {
	if m.IsUnknown() {
		return false
	}
	for _, v := range m.Elements() {
		if v.IsUnknown() {
			return false
		}
	}
	return true
}
