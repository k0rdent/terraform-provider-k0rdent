package provider

import (
	"encoding/base64"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/types"
	"go.yaml.in/yaml/v3"
)

type kubeconfigConnection struct {
	Host                 string
	ClusterCACertificate string
	Token                string
	ClientCertificate    string
	ClientKey            string

	TLSServerName string
	ProxyURL      string
}

type kubeconfigNames struct{ context, cluster, user, namespace string }

func relayKubeconfig(names kubeconfigNames, host, caPEM, secret string) (string, error) {
	type namedCluster struct {
		Name    string `yaml:"name"`
		Cluster struct {
			Server string `yaml:"server"`
			CAData string `yaml:"certificate-authority-data"`
		} `yaml:"cluster"`
	}
	type namedContext struct {
		Name    string `yaml:"name"`
		Context struct {
			Cluster   string `yaml:"cluster"`
			User      string `yaml:"user"`
			Namespace string `yaml:"namespace,omitempty"`
		} `yaml:"context"`
	}
	type namedUser struct {
		Name string `yaml:"name"`
		User struct {
			Token string `yaml:"token"`
		} `yaml:"user"`
	}
	var file struct {
		APIVersion     string         `yaml:"apiVersion"`
		Kind           string         `yaml:"kind"`
		Clusters       []namedCluster `yaml:"clusters"`
		Contexts       []namedContext `yaml:"contexts"`
		Users          []namedUser    `yaml:"users"`
		CurrentContext string         `yaml:"current-context"`
	}
	file.APIVersion, file.Kind, file.CurrentContext = "v1", "Config", names.context
	var c namedCluster
	c.Name, c.Cluster.Server = names.cluster, host
	c.Cluster.CAData = base64.StdEncoding.EncodeToString([]byte(caPEM))
	var x namedContext
	x.Name, x.Context.Cluster, x.Context.User, x.Context.Namespace = names.context, names.cluster, names.user, names.namespace
	var u namedUser
	u.Name, u.User.Token = names.user, secret
	file.Clusters, file.Contexts, file.Users = []namedCluster{c}, []namedContext{x}, []namedUser{u}
	out, err := yaml.Marshal(file)
	return string(out), err
}

type kubeconfigFile struct {
	CurrentContext string             `yaml:"current-context"`
	Clusters       []namedKubeCluster `yaml:"clusters"`
	Contexts       []namedKubeContext `yaml:"contexts"`
	Users          []namedKubeUser    `yaml:"users"`
}

type namedKubeCluster struct {
	Name    string      `yaml:"name"`
	Cluster kubeCluster `yaml:"cluster"`
}

type kubeCluster struct {
	Server                string `yaml:"server"`
	CAData                string `yaml:"certificate-authority-data"`
	CAFile                string `yaml:"certificate-authority"`
	InsecureSkipTLSVerify bool   `yaml:"insecure-skip-tls-verify"`
	TLSServerName         string `yaml:"tls-server-name"`
	ProxyURL              string `yaml:"proxy-url"`
}

type namedKubeContext struct {
	Name    string `yaml:"name"`
	Context struct {
		Cluster   string `yaml:"cluster"`
		User      string `yaml:"user"`
		Namespace string `yaml:"namespace"`
	} `yaml:"context"`
}

type namedKubeUser struct {
	Name string         `yaml:"name"`
	User kubeconfigUser `yaml:"user"`
}

type kubeconfigUser struct {
	Token          string    `yaml:"token"`
	TokenFile      string    `yaml:"tokenFile"`
	ClientCertData string    `yaml:"client-certificate-data"`
	ClientCertFile string    `yaml:"client-certificate"`
	ClientKeyData  string    `yaml:"client-key-data"`
	ClientKeyFile  string    `yaml:"client-key"`
	Username       string    `yaml:"username"`
	Exec           *struct{} `yaml:"exec"`
	AuthProvider   *struct {
		Name string `yaml:"name"`
	} `yaml:"auth-provider"`
}

func parseKubeconfigConnection(raw string) (kubeconfigConnection, []string) {
	return parseKubeconfigConnectionFor(raw, false)
}

func parseKubeconfigConnectionFor(raw string, relay bool) (kubeconfigConnection, []string) {
	conn, warnings, _ := parseKubeconfigDetails(raw, relay)
	return conn, warnings
}

func parseKubeconfigDetails(raw string, relay bool) (kubeconfigConnection, []string, kubeconfigNames) {
	var file kubeconfigFile
	// YAML decoder errors can contain credentials.
	if err := yaml.Unmarshal([]byte(raw), &file); err != nil {
		conn, warnings := unusableKubeconfig("The kubeconfig is not YAML in a kubeconfig's shape.")
		return conn, warnings, kubeconfigNames{}
	}
	names, why := file.currentNames()
	if why != "" {
		conn, warnings := unusableKubeconfig(why)
		return conn, warnings, names
	}
	conn, warnings := file.connection(names, relay)
	return conn, warnings, names
}

func (file kubeconfigFile) currentNames() (kubeconfigNames, string) {
	contextName := file.CurrentContext
	if contextName == "" {
		switch len(file.Contexts) {
		case 0:
			return kubeconfigNames{}, "The kubeconfig has no contexts."
		case 1:
			contextName = file.Contexts[0].Name
		default:
			return kubeconfigNames{}, fmt.Sprintf("The kubeconfig names no current-context and has %d "+
				"contexts, so which cluster to connect to is not this provider's choice.", len(file.Contexts))
		}
	}

	i := slices.IndexFunc(file.Contexts, func(entry namedKubeContext) bool { return entry.Name == contextName })
	if i < 0 {
		return kubeconfigNames{}, fmt.Sprintf("The kubeconfig's current-context %q is not among its contexts.", contextName)
	}
	selected := file.Contexts[i].Context
	return kubeconfigNames{context: contextName, cluster: selected.Cluster, user: selected.User, namespace: selected.Namespace}, ""
}

func (file kubeconfigFile) connection(names kubeconfigNames, relay bool) (kubeconfigConnection, []string) {
	clusterIndex := slices.IndexFunc(file.Clusters, func(entry namedKubeCluster) bool { return entry.Name == names.cluster })
	if clusterIndex < 0 {
		return unusableKubeconfig(fmt.Sprintf("The kubeconfig's context %q names cluster %q, which is not in the file.",
			names.context, names.cluster))
	}
	userIndex := slices.IndexFunc(file.Users, func(entry namedKubeUser) bool { return entry.Name == names.user })
	if userIndex < 0 {
		return unusableKubeconfig(fmt.Sprintf("The kubeconfig's context %q names user %q, which is not in the file.",
			names.context, names.user))
	}
	cluster := file.Clusters[clusterIndex].Cluster
	if cluster.Server == "" {
		return unusableKubeconfig(fmt.Sprintf("The kubeconfig's cluster %q has no server.", names.cluster))
	}

	// Returning a host alone could pair it with a caller's environment credential. See ADR 7.
	user := file.Users[userIndex].User
	conn := kubeconfigConnection{Host: cluster.Server, Token: user.Token}
	if user.ClientCertData != "" && user.ClientKeyData != "" {
		cert, certErr := base64.StdEncoding.DecodeString(user.ClientCertData)
		key, keyErr := base64.StdEncoding.DecodeString(user.ClientKeyData)
		switch {
		case certErr == nil && keyErr == nil:
			conn.ClientCertificate, conn.ClientKey = string(cert), string(key)
		case conn.Token == "":
			return unusableKubeconfig(fmt.Sprintf("The kubeconfig's user %q has a client certificate or key "+
				"that is not base64.", names.user))
		}
	}
	if conn.Token == "" && conn.ClientCertificate == "" {
		return unusableKubeconfig(describeUnusableUser(names.user, user))
	}
	return cluster.addTLS(conn, names.cluster, relay && conn.Token != "")
}

func (cluster kubeCluster) addTLS(conn kubeconfigConnection, name string, relayed bool) (kubeconfigConnection, []string) {
	conn.TLSServerName, conn.ProxyURL = cluster.TLSServerName, cluster.ProxyURL

	var warnings []string
	noCA := "`cluster_ca_certificate` is null"
	if relayed {
		noCA = "the relay checks the cluster's certificate against the system roots"
	}
	switch {
	case cluster.CAData != "":
		ca, err := base64.StdEncoding.DecodeString(cluster.CAData)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("In the kubeconfig's cluster %q, "+
				"certificate-authority-data is not base64, so %s.", name, noCA))
		} else {
			conn.ClusterCACertificate = string(ca)
		}
	case cluster.CAFile != "":
		warnings = append(warnings, fmt.Sprintf("The kubeconfig's cluster %q names a CA file (%q) "+
			"rather than carrying the certificate, so %s.", name, cluster.CAFile, noCA))
	}
	if relayed {
		if cluster.InsecureSkipTLSVerify {
			warnings = append(warnings, fmt.Sprintf("The kubeconfig's cluster %q sets insecure-skip-tls-verify, "+
				"which the relay doesn't honor: it checks the cluster's certificate against the kubeconfig's "+
				"CA, or the system roots without one.", name))
		}
		return conn, warnings
	}
	for _, d := range []struct {
		set               bool
		setting, argument string
	}{
		{cluster.InsecureSkipTLSVerify, "insecure-skip-tls-verify", "insecure"},
		{cluster.TLSServerName != "", "tls-server-name", "tls_server_name"},
		{cluster.ProxyURL != "", "proxy-url", "proxy_url"},
	} {
		if d.set {
			warnings = append(warnings, fmt.Sprintf("The kubeconfig's cluster %q sets %s, which no parsed "+
				"attribute carries. A kubernetes or helm provider configured from them connects without it "+
				"unless its `%s` argument is set, from `raw` through `yamldecode` or by hand.",
				name, d.setting, d.argument))
		}
	}
	return conn, warnings
}

func describeUnusableUser(name string, user kubeconfigUser) string {
	var carries []string
	if user.Exec != nil {
		carries = append(carries, "an exec plugin")
	}
	if user.AuthProvider != nil {
		carries = append(carries, fmt.Sprintf("the %q auth provider", user.AuthProvider.Name))
	}
	if user.TokenFile != "" {
		carries = append(carries, "a token file")
	}
	if user.ClientCertFile != "" || user.ClientKeyFile != "" {
		carries = append(carries, "a client certificate file")
	}
	if user.ClientCertData != "" || user.ClientKeyData != "" {
		carries = append(carries, "half of a client certificate and key")
	}
	if user.Username != "" {
		carries = append(carries, "a username and password")
	}
	if len(carries) == 0 {
		return fmt.Sprintf("The kubeconfig's user %q carries no credential.", name)
	}
	return fmt.Sprintf("The kubeconfig's user %q authenticates with %s, which this provider does not "+
		"run or read.", name, strings.Join(carries, " and "))
}

func unusableKubeconfig(why string) (kubeconfigConnection, []string) {
	return kubeconfigConnection{}, []string{why + " Every parsed attribute, `host` included, is null. A " +
		"kubernetes or helm provider configured from them falls back to `KUBE_HOST`, `KUBE_TOKEN`, " +
		"`KUBE_CONFIG_PATH` and `KUBE_CTX`, and reaches whatever cluster those name, unless a " +
		"postcondition on this block stops the run. `raw` holds the kubeconfig as the platform sent " +
		"it. A user that authenticates with an exec plugin can be wired from it, through `yamldecode`, " +
		"into the kubernetes and helm providers' own `exec` block."}
}

func emptyAsNull(s string) types.String {
	if s == "" {
		return types.StringNull()
	}
	return types.StringValue(s)
}
