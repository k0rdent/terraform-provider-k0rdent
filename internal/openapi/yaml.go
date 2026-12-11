package openapi

import (
	"iter"
	"slices"

	"go.yaml.in/yaml/v3"
)

func Lookup(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for entry, value := range Entries(mapping) {
		if entry.Value == key {
			return value
		}
	}
	return nil
}

func Entries(mapping *yaml.Node) iter.Seq2[*yaml.Node, *yaml.Node] {
	return func(yield func(*yaml.Node, *yaml.Node) bool) {
		for i := 0; i+1 < len(mapping.Content); i += 2 {
			if !yield(mapping.Content[i], mapping.Content[i+1]) {
				return
			}
		}
	}
}

func Scalar(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.ScalarNode {
		return ""
	}
	return node.Value
}

var methods = []string{"get", "put", "post", "delete", "patch", "head", "options", "trace"}

func IsMethod(key string) bool {
	return slices.Contains(methods, key)
}
