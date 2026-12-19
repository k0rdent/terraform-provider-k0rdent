package repocheck

import "go.yaml.in/yaml/v3"

type releaseDispatchJob struct {
	Needs yaml.Node
	Uses  string
	If    string
	With  map[string]string
	Env   map[string]string
	Steps []struct {
		ID, Uses, Run, If string
		Env               map[string]string
		With              map[string]string
	}
}
