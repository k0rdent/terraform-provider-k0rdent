package provider

import (
	"errors"
	"os"
	"strings"
)

func MetaFromEnvironment(userAgent string) (*Meta, error) {
	settings, diags := resolveSettings(blockValues{}, os.Getenv)
	if diags.HasError() {
		var problems []string
		for _, d := range diags.Errors() {
			problems = append(problems, d.Summary()+": "+d.Detail())
		}
		return nil, errors.New(strings.Join(problems, "\n"))
	}
	return newMeta(settings, userAgent)
}
