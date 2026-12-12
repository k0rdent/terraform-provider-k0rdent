package apiaudit

import (
	_ "embed"
	"encoding/json"
	"strings"
)

//go:embed data/visibility.json
var visibilityJSON []byte

type visibilityFile struct {
	Source     VisibilitySpec      `json:"source"`
	Operations map[string][]string `json:"operations"`
	Routes     map[string]Route    `json:"routes"`
}

type VisibilitySpec struct {
	ReleaseTag string `json:"releaseTag"`
	SHA256     string `json:"sha256"`
}

var visibility = func() visibilityFile {
	var f visibilityFile
	if err := json.Unmarshal(visibilityJSON, &f); err != nil {
		panic("apiaudit: data/visibility.json is unreadable: " + err.Error())
	}
	return f
}()

var APIVisibility = visibility.Operations

var APIRoutes = visibility.Routes

var VisibilitySource = visibility.Source

func visibilityOf(op string) ([]string, bool) {
	if v, ok := APIVisibility[op]; ok {
		return v, true
	}
	lower := strings.ToLower(op[:1]) + op[1:]
	v, ok := APIVisibility[lower]
	return v, ok
}

func isPublic(op string) bool {
	v, ok := visibilityOf(op)
	if !ok {
		return false
	}
	for _, p := range v {
		if p == "public" {
			return true
		}
	}
	return false
}
