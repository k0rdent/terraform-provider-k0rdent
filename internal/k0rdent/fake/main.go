// Package fake implements the platform API used by the provider and SDK tests.
package fake

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Two, not zero: settling on the first read would pass a provider with no waiter.
const settleAfter = 2

const (
	settlesFailed  = "fake-settles-failed"
	settlesUnknown = "fake-settles-unknown"

	// Not a state the contract declares, so the provider's unknown-state branch runs.
	unrecognisedState = "quiescing"

	kubeconfigFails = "fake-kubeconfig-fails"

	ufoBackendMarker = "on-ufo"

	noSubnetsMarker = "no-subnets"

	holdsUpgrade = "fake-holds-upgrade"

	endpointLate = "fake-endpoint-late"
)

func settle(state *string, reads *int, displayName *string) {
	*reads++

	target := "active"
	switch {
	case nameCarries(displayName, settlesFailed):
		target = "failed"
	case nameCarries(displayName, settlesUnknown):
		target = unrecognisedState
	}

	lasts := settleAfter
	if *state == "creating" && nameCarries(displayName, createsSlowly) {
		lasts = slowReads
	}
	if *reads > lasts && *state != target {
		*state, *reads = target, 0
	}
}

func nameCarries(displayName *string, marker string) bool {
	return displayName != nil && strings.Contains(*displayName, marker)
}

func failureDetail(state string, out map[string]any) {
	if state != "failed" {
		return
	}
	out["stateMessage"] = "the fabric rejected the request"
	out["stateReason"] = "INVALID_CONFIGURATION"
}

// RunCommand runs the standalone fake API command.
func RunCommand() {
	addr := flag.String("addr", "127.0.0.1:0", "listen address; port 0 picks a free one")
	secretsFile := flag.String("secrets-file", "", "write this run's credentials here, 0600; must not exist yet")
	latency := flag.Duration("latency", 0, "hold every API request this long before answering it, as a real stack's round trip would")
	withCaller := flag.Bool("exit-with-stdin", false, "exit when stdin closes, which it does when the process that started this one ends however it ends")
	kindStorageExports := flag.Bool("kind-storage-exports", false, "publish the single preferred mount target of the kind mock storage backend")
	validateContract := flag.Bool("validate-contract", false, "validate SDK requests against the pinned OpenAPI contract")
	vpcWaitTestTypes := flag.Bool("test-vpc-wait-types", false, "add the instance-group VPC-wait test cluster types")
	flag.Parse()
	if *vpcWaitTestTypes {
		catalog = append(catalog, vpcWaitTestCatalog...)
	}
	var middleware []func(http.Handler) http.Handler
	if *validateContract {
		validate, err := contractRequests()
		if err != nil {
			log.Fatalf("fakeapi: load the request contract: %v", err)
		}
		middleware = append(middleware, validate)
	}
	if *withCaller {
		go func() {
			if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
				log.Printf("fakeapi: reading stdin: %v", err)
			}
			log.Print("fakeapi: stdin closed, so the process that started this one is gone; exiting")
			os.Exit(0)
		}()
	}

	host, _, hostErr := net.SplitHostPort(*addr)
	if hostErr != nil {
		log.Fatalf("fakeapi: -addr %q is not host:port: %v", *addr, hostErr)
	}
	if !isLoopback(host) {
		log.Fatalf("fakeapi: -addr %q is not a loopback address, and this process mints tokens.", *addr)
	}
	if *secretsFile == "" {
		log.Fatalf("fakeapi: -secrets-file is required. Each run makes its own credentials " +
			"and writes them there for the harness to read. See guard.go.")
	}
	secrets, err := newRunSecrets()
	if err != nil {
		log.Fatalf("fakeapi: %v", err)
	}
	s := newState()
	if err = secrets.write(*secretsFile, s.credentialMarker); err != nil {
		log.Fatalf("fakeapi: write the secrets file: %v", err)
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("fakeapi: listen: %v", err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || !tcpAddr.IP.IsLoopback() {
		_ = ln.Close()
		log.Fatalf("fakeapi: refusing non-loopback listener %q", ln.Addr())
	}

	var srv *http.Server
	shutdown := func(requestCtx context.Context) {
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(requestCtx), 5*time.Second)
			defer cancel()
			if err := srv.Shutdown(ctx); err != nil {
				log.Printf("fakeapi: shutdown: %v", err)
			}
		}()
	}
	api, apiErr := startClusterAPI()
	if apiErr != nil {
		log.Fatalf("fakeapi: start the cluster API: %v", apiErr)
	}
	s.clusterAPI = api
	s.kindStorageExports = *kindStorageExports
	s.legacyTimeoutEventStage = true
	handler := delayed(*latency, newHandler(s, secrets, strconv.Itoa(tcpAddr.Port), shutdown, middleware...))
	srv = &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}

	// The harness reads this line for the URL. No fsync: it fails with EINVAL on a pipe.
	fmt.Printf("http://%s\n", ln.Addr().String())

	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("fakeapi: serve: %v", err)
	}
}

func newHandler(s *state, secrets runSecrets, port string, shutdown func(context.Context), middleware ...func(http.Handler) http.Handler) http.Handler {
	return newHandlerWithLog(s, secrets, port, shutdown, log.Printf, middleware...)
}

func newHandlerWithLog(s *state, secrets runSecrets, port string, shutdown func(context.Context), logf func(string, ...any), middleware ...func(http.Handler) http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", secrets.minting(s.serviceAccountMints))
	mux.HandleFunc("GET /_harness/ready", secrets.ownerControl(nil))
	mux.HandleFunc("POST /_harness/shutdown", secrets.ownerControl(shutdown))
	mux.HandleFunc("GET /_harness/store/{path...}", secrets.owner(s.storeRead()))
	mux.HandleFunc("POST /_harness/webhooks/{id}/disable", secrets.owner(s.disableWebhook))
	mux.HandleFunc("POST /_harness/regions/{region}/projects/{project}/credentials/{id}/{action}", secrets.owner(s.sshKeyHarness))
	mux.HandleFunc("POST /_harness/regions/{region}/projects/{project}/clusters/{id}/endpoint/{action}", secrets.owner(s.clusterEndpointHarness))
	mux.HandleFunc("POST /_harness/regions/{region}/projects/{project}/vpcs/{id}/drop", secrets.owner(s.dropVPCHarness))
	mux.HandleFunc("POST /_harness/owned-vpc-list-empty/{count}", secrets.owner(s.emptyOwnedVPCListHarness))
	counts := newRequestCounts()
	mux.HandleFunc("GET /_harness/requests", secrets.owner(counts.serve))
	s.routes(mux, secrets.auth)

	var handler http.Handler = mux
	for _, wrap := range middleware {
		handler = wrap(handler)
	}
	// Logged and counted outside the guard, so a refused request is on the record too.
	return logging(counts, guard(port, churning(handler)), logf)
}

func (s *state) routes(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc) {
	s.routesWith(mux, func(next http.HandlerFunc) http.HandlerFunc { return auth(s.gateway(next)) })
}

func (s *state) routesWith(mux *http.ServeMux, authorized func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /v1/regions", authorized(s.listRegions))
	mux.HandleFunc("GET /v1/regions/global/projects", authorized(s.listProjects))
	mux.HandleFunc("GET /v1/regions/global/organizations", authorized(s.listOrganizations))
	mux.HandleFunc("GET /v1/regions/global/organizations/{orgId}", authorized(s.getOrganization))
	mux.HandleFunc("GET /v1/regions/global/organizations/{orgId}/projects", authorized(s.listProjectsInOrg))
	mux.HandleFunc("POST /v1/regions/global/organizations/{orgId}/projects", authorized(s.createProjectInOrg))
	mux.HandleFunc("GET /v1/regions/global/organizations/{orgId}/projects/{project}", authorized(s.getProjectInOrg))
	mux.HandleFunc("PATCH /v1/regions/global/organizations/{orgId}/projects/{project}", authorized(s.updateProjectInOrg))
	mux.HandleFunc("DELETE /v1/regions/global/organizations/{orgId}/projects/{project}", authorized(s.deleteProjectInOrg))
	mux.HandleFunc("GET /v1/regions/global/organizations/{orgId}/iam/roles", authorized(s.listRoles))
	sa := "/v1/regions/global/organizations/{orgId}/iam/service-accounts"
	mux.HandleFunc("GET "+sa, authorized(s.listServiceAccounts))
	mux.HandleFunc("POST "+sa, authorized(s.createServiceAccount))
	mux.HandleFunc("GET "+sa+"/{id}", authorized(s.getServiceAccount))
	mux.HandleFunc("PATCH "+sa+"/{id}", authorized(s.updateServiceAccount))
	mux.HandleFunc("DELETE "+sa+"/{id}", authorized(s.deleteServiceAccount))
	mux.HandleFunc("GET "+sa+"/{serviceAccountId}/credentials", authorized(s.listServiceAccountCredentials))
	mux.HandleFunc("POST "+sa+"/{serviceAccountId}/credentials", authorized(s.createServiceAccountCredential))
	mux.HandleFunc("GET "+sa+"/{serviceAccountId}/credentials/{id}", authorized(s.getServiceAccountCredential))
	mux.HandleFunc("DELETE "+sa+"/{serviceAccountId}/credentials/{id}", authorized(s.deleteServiceAccountCredential))
	mux.HandleFunc("GET /v1/regions/{region}/compute/cluster-types", authorized(s.listClusterTypes))
	mux.HandleFunc("GET /v1/regions/{region}/compute/cluster-types/{id}", authorized(s.getClusterType))
	mux.HandleFunc("GET /v1/regions/{region}/compute/cluster-types/{id}/versions", authorized(s.listClusterTypeVersions))
	mux.HandleFunc("GET /v1/regions/{region}/compute/cluster-types/{id}/versions/{versionId}", authorized(s.getClusterTypeVersion))
	mux.HandleFunc("GET /v1/regions/{region}/networking/address-pools", authorized(s.listAddressPools))
	mux.HandleFunc("GET /v1/regions/{region}/networking/address-pools/{id}", authorized(s.getAddressPool))

	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/compute/clusters", authorized(s.listClusters))
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/compute/clusters", authorized(s.createCluster))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/compute/clusters/{id}", authorized(s.getCluster))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/credentials/{id}", authorized(s.getProjectCredential))
	mux.HandleFunc("PATCH /v1/regions/{region}/projects/{project}/compute/clusters/{id}", authorized(s.updateCluster))
	mux.HandleFunc("DELETE /v1/regions/{region}/projects/{project}/compute/clusters/{id}", authorized(s.deleteCluster))
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/compute/clusters/{id}/scale", authorized(s.scaleCluster))
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/compute/clusters/{id}/upgrade", authorized(s.upgradeCluster))
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/compute/clusters/{id}/cancel", authorized(s.cancelCluster))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/compute/clusters/{id}/runtime/events", authorized(s.listClusterRuntimeEvents))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/compute/clusters/{id}/kubeconfigs", authorized(s.listKubeconfigs))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/compute/clusters/{id}/kubeconfigs/{kid}/download", authorized(s.downloadKubeconfig))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/compute/clusters/{id}/kubeconfig", authorized(s.getClusterKubeconfig))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/compute/clusters/{id}/ssh-access", authorized(s.listClusterSSHAccess))

	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/compute/instance-groups", authorized(s.listInstanceGroups))
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/compute/instance-groups", authorized(s.createInstanceGroup))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/compute/instance-groups/{id}", authorized(s.getInstanceGroup))
	mux.HandleFunc("PATCH /v1/regions/{region}/projects/{project}/compute/instance-groups/{id}", authorized(s.updateInstanceGroup))
	mux.HandleFunc("DELETE /v1/regions/{region}/projects/{project}/compute/instance-groups/{id}", authorized(s.deleteInstanceGroup))
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/compute/instance-groups/{id}/scale", authorized(s.scaleInstanceGroup))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/compute/instances", authorized(s.listInstances))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/compute/instances/{id}", authorized(s.getInstance))
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/compute/instances/{id}/{action}", authorized(s.executeInstancePowerAction))

	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/networking/networks", authorized(s.listNetworks))
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/networking/networks", authorized(s.createNetwork))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/networking/networks/{id}", authorized(s.getNetwork))
	mux.HandleFunc("PATCH /v1/regions/{region}/projects/{project}/networking/networks/{id}", authorized(s.updateNetwork))
	mux.HandleFunc("DELETE /v1/regions/{region}/projects/{project}/networking/networks/{id}", authorized(s.deleteNetwork))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/networking/networks/{networkId}/subnets", authorized(s.listSubnets))
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/networking/networks/{networkId}/subnets", authorized(s.createSubnet))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/networking/networks/{networkId}/subnets/{id}", authorized(s.getSubnet))
	mux.HandleFunc("DELETE /v1/regions/{region}/projects/{project}/networking/networks/{networkId}/subnets/{id}", authorized(s.deleteSubnet))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/networking/vpcs", authorized(s.listVPCs))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/networking/vpcs/{id}", authorized(s.getVPC))
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/networking/vpcs/{id}", authorized(s.setVPCSecurityGroups))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/networking/vpcs/{vpcId}/peerings", authorized(s.listVPCPeerings))
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/networking/vpcs/{vpcId}/peerings", authorized(s.createVPCPeering))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/networking/vpcs/{vpcId}/peerings/{id}", authorized(s.getVPCPeering))
	mux.HandleFunc("DELETE /v1/regions/{region}/projects/{project}/networking/vpcs/{vpcId}/peerings/{id}", authorized(s.deleteVPCPeering))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/networking/security-groups", authorized(s.listSecurityGroups))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/networking/security-groups-effective", authorized(s.listSecurityGroupsEffective))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/networking/security-groups/{id}/attachments", authorized(s.listSecurityGroupAttachments))
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/networking/security-groups", authorized(s.createSecurityGroup))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/networking/security-groups/{id}", authorized(s.getSecurityGroup))
	mux.HandleFunc("PATCH /v1/regions/{region}/projects/{project}/networking/security-groups/{id}", authorized(s.updateSecurityGroup))
	mux.HandleFunc("DELETE /v1/regions/{region}/projects/{project}/networking/security-groups/{id}", authorized(s.deleteSecurityGroup))

	mux.HandleFunc("GET /v1/regions/{region}/storage/share-types", authorized(s.listShareTypes))
	mux.HandleFunc("GET /v1/regions/{region}/storage/share-types/{id}", authorized(s.getShareType))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/storage/file-stores", authorized(s.listFileStores))
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/storage/file-stores", authorized(s.createFileStore))
	mux.HandleFunc("GET /v1/regions/{region}/projects/{project}/storage/file-stores/{id}", authorized(s.getFileStore))
	mux.HandleFunc("PATCH /v1/regions/{region}/projects/{project}/storage/file-stores/{id}", authorized(s.updateFileStore))
	mux.HandleFunc("DELETE /v1/regions/{region}/projects/{project}/storage/file-stores/{id}", authorized(s.deleteFileStore))

	mux.HandleFunc("GET /v1/regions/global/notifications/webhooks", authorized(s.listWebhooks))
	mux.HandleFunc("POST /v1/regions/global/notifications/webhooks", authorized(s.createWebhook))
	mux.HandleFunc("DELETE /v1/regions/global/notifications/webhooks/{id}", authorized(s.deleteWebhook))
	mux.HandleFunc("POST /v1/regions/global/notifications/webhooks/{id}/rotate", authorized(s.rotateWebhook))
	mux.HandleFunc("GET /v1/regions/global/notifications/webhooks/{id}/deliveries", authorized(s.listWebhookDeliveries))

	mux.HandleFunc("GET /v1/regions/global/organizations/{orgId}/quota", authorized(s.getTenantQuota))
	mux.HandleFunc("GET /v1/regions/global/organizations/{orgId}/projects/{id}/quota", authorized(s.getProjectQuota))

	mux.HandleFunc("/", notFound)
}

// logging records whether a bearer was sent, never its value: the log is an ordinary file.
func logging(counts *requestCounts, next http.Handler, logf func(string, ...any)) http.Handler {
	var sequences atomic.Uint64
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		counts.add(r.Method, r.URL.EscapedPath())
		if logf == nil {
			next.ServeHTTP(w, r)
			return
		}
		seq := sequences.Add(1)
		auth := ""
		if r.Header.Get("Authorization") != "" {
			auth = " auth=present"
		}
		// The escaped path: a decoded %0A would split the line the request audit parses.
		logf("%s %s ua=%q%s seq=%d", r.Method, r.URL.EscapedPath(), r.Header.Get("User-Agent"), auth, seq)
		logged := &statusLoggingWriter{ResponseWriter: w}
		next.ServeHTTP(logged, r)
		status := logged.status
		if status == 0 {
			status = http.StatusOK
		}
		logf("seq=%d status=%d", seq, status)
	})
}

type statusLoggingWriter struct {
	http.ResponseWriter
	status int
}

// WriteHeader forwards and records the first response status.
func (w *statusLoggingWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// Write records an implicit 200 before forwarding the body.
func (w *statusLoggingWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *statusLoggingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type cluster struct {
	id             string
	uid            string
	project        string
	ct             fakeClusterType
	version        fakeVersion // the bound version
	upgradeTo      *fakeVersion
	clusterType    string // as resolved by the fake, not as sent
	displayName    *string
	description    *string
	tags           map[string]string
	tagsSent       bool // whether the create or update carried a `tags` key at all
	securityGroups []string
	pools          map[string]int
	targets        map[string]int // in-flight scale targets
	state          string
	stateMessage   string
	stateReason    string
	reads          int // reads since the last transition
	watchdogDone   bool
	failedReads    int
	op             *fakeOperation
	events         []fakeEvent
	eventStart     int

	legacyTimeoutEventStage bool

	kubeconfigReads  int // kubeconfig reads since the cluster became active
	kubeconfigIssued bool
	kubeconfigServed int // for kubeconfigReissueDenied

	ceiling   int64
	sshAccess []sshUser

	released     bool
	teardownLost bool

	refusedBusy      bool
	busiedForUpgrade bool

	endpointHeld  bool
	endpointMoves int
}

const (
	minCeilingGiB = 1
	maxCeilingGiB = 1048576
)

type clusterStorage struct {
	CeilingGiB *int64 `json:"ceilingGiB"`
}

func ceilingRefusal(st *clusterStorage) string {
	if st == nil || st.CeilingGiB == nil {
		return "storage.ceilingGiB is required"
	}
	if g := *st.CeilingGiB; g < minCeilingGiB || g > maxCeilingGiB {
		return fmt.Sprintf("storage.ceilingGiB %d is outside %d..%d", g, minCeilingGiB, maxCeilingGiB)
	}
	return ""
}

type fakeOperation struct {
	executionID string
	status      string
	reason      string
	message     string
	note        string
	startedAt   string
	completedAt string
	settled     time.Time
	sawActive   bool
	stages      []string
	done        int // stages finished so far
}

type instanceGroup struct {
	id           string
	uid          string
	project      string
	clusterType  string
	displayName  *string
	description  *string
	pools        map[string]int32 // desiredCount
	sshAccess    []sshUser        // as keysAsCredentials stores them, echoed sorted by username
	held         map[string]int32 // readyCount + notReadyCount
	provisioning []string         // pools that change what they hold on settling
	progressed   bool
	createFailed bool
	execution    string // the current or last operation's execution id
	state        string
	reads        int
	refusals     int  // scales refused by a transient marker since the last admitted one
	cancelled    bool // deleted while creating
	released     bool // a delete started, so the SSH users are gone
	teardownLost bool // a teardownFails group has already failed its one teardown

	rollback string
	kept     string
	unfired  []string
}

type state struct {
	mu        sync.Mutex
	scopes    map[scope]*objects
	seq       int
	subnetSeq int

	lockLost map[string]bool

	organizations map[string]bool

	clusterAPI       *clusterAPI
	credentialMarker string

	kindStorageExports      bool
	legacyTimeoutEventStage bool
	emptyOwnedVPCLists      int
}

type scope struct{ region, project string }

type objects struct {
	scope      scope
	sshKeys    map[string]*fakeSSHKey // by credential id: see ssh_key_credentials.go
	clusters   table[*cluster]
	groups     table[*instanceGroup]
	networks   table[*fakeNetwork]
	subnets    table[*fakeSubnet] // under their network
	vpcs       table[*fakeVPC]
	groupsSec  table[*fakeSecurityGroup]
	peerings   table[*fakePeering] // under their VPC
	fileStores table[*fakeFileStore]
	released   []fakeInstance
	power      map[string]powered
	made       map[string]int

	// Only the global tier's objects, the scope with no region or project, hold these.
	projects        table[*fakeProject]
	webhooks        table[*fakeWebhook]
	serviceAccounts table[*fakeServiceAccount]
	credentials     table[*fakeCredential] // under their service account
}

func newState() *state {
	global := newObjects(scope{})
	for _, seed := range projectSeeds {
		p := seed
		p.uid = global.newUID("project", p.id)
		global.projects[at{id: p.id}] = &p
	}
	s := &state{
		scopes: map[scope]*objects{{}: global}, organizations: seededOrganizations(),
		credentialMarker: "k0r_" + randomHexString(12) + "_",
	}
	seedLeftoverCluster(s)
	return s
}

// The owning cluster is absent on purpose, as one from an earlier run is.
func seedLeftoverCluster(s *state) {
	const leftover = "ml-platform-01"
	sc := scope{region: projectRegion, project: "demo"}
	o, ok := s.scopes[sc]
	if !ok {
		o = newObjects(sc)
		s.scopes[sc] = o
	}
	o.vpcForOwner("cluster", leftover, uidFor(o.scope, "cluster", leftover))
	o.networks[at{id: "vpc-" + leftover + "-ib"}] = &fakeNetwork{
		id: "vpc-" + leftover + "-ib", uid: o.newUID("network", leftover+"-ib"),
		kind:      "infiniband",
		clusterID: leftover, vpc: ufoCRName("vpc-" + leftover), schemaEntryID: "cluster-ib",
		state: "active", displayName: ptr("cluster infiniband network"),
	}
}

func (s *state) global() *objects {
	return s.scopes[scope{}]
}

func newObjects(sc scope) *objects {
	return &objects{
		scope:      sc,
		clusters:   table[*cluster]{},
		groups:     table[*instanceGroup]{},
		networks:   table[*fakeNetwork]{},
		subnets:    table[*fakeSubnet]{},
		vpcs:       table[*fakeVPC]{},
		groupsSec:  table[*fakeSecurityGroup]{},
		peerings:   table[*fakePeering]{},
		fileStores: table[*fakeFileStore]{},
		power:      map[string]powered{},
		made:       map[string]int{},
		sshKeys:    map[string]*fakeSSHKey{},

		projects:        table[*fakeProject]{},
		webhooks:        table[*fakeWebhook]{},
		serviceAccounts: table[*fakeServiceAccount]{},
		credentials:     table[*fakeCredential]{},
	}
}

// Only the scope the path names, so another project's object answers as a missing one.
func (s *state) in(r *http.Request) *objects {
	sc := scope{r.PathValue("region"), r.PathValue("project")}
	o, ok := s.scopes[sc]
	if !ok {
		o = newObjects(sc)
		s.scopes[sc] = o
	}
	return o
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

type fakePool struct {
	id          string
	role        string
	def         *int32
	min         *int32
	max         *int32
	displayName string
	since       int32
}

func (p fakePool) at(v int32) bool { return p.since == 0 || v >= p.since }

type fakeClusterType struct {
	id               string
	displayName      string
	description      string
	status           string
	version          int32
	pools            []fakePool
	versions         []fakeVersion
	noGroupInterface bool
	versionReadFails bool
}

func (ct fakeClusterType) updatedAt(version fakeVersion) string {
	if len(ct.versions) == 0 {
		return version.createdAt
	}
	return ct.versions[len(ct.versions)-1].createdAt
}

type fakeVersion struct {
	versionID        string
	version          int32
	displayName      string
	description      string
	status           string
	createdAt        string
	k0sVersion       string
	poolMin, poolMax map[string]int32
	upgradeFails     bool
	bmaasOnly        bool
	vpcs             []string
}

func i32(v int32) *int32 { return &v }

var catalog = []fakeClusterType{
	{
		id:          "gpu-training",
		displayName: "GPU training",
		description: "Two node pools: a control plane and a scalable GPU worker pool.",
		status:      "available",
		version:     3,
		pools: []fakePool{
			controlPlanePool(),
			{id: "gpu-workers", role: "worker", displayName: "GPU workers", def: i32(2), min: i32(0), max: i32(16)},
		},
		// Versions 2 and 3 share a k0s version on purpose: a new type version can leave Kubernetes alone.
		versions: []fakeVersion{
			{
				versionID: "11111111-1111-1111-1111-111111111111", version: 1,
				displayName: "GPU training v1", description: "First cut.",
				status: "deprecated", createdAt: "2026-01-04T09:00:00Z", k0sVersion: k0s134,
			},
			{
				versionID: "22222222-2222-2222-2222-222222222222", version: 2,
				displayName: "GPU training v2", description: "Adds the control-plane pool.",
				status: "available", createdAt: "2026-04-18T09:00:00Z", k0sVersion: k0s135,
			},
			{
				versionID: "33333333-3333-3333-3333-333333333333", version: 3,
				displayName: "GPU training v3", description: "Wider GPU worker bounds, same Kubernetes.",
				status: "available", createdAt: "2026-08-02T09:00:00Z", k0sVersion: k0s135,
			},
			{
				versionID: "44444444-4444-4444-4444-444444444444", version: 4,
				displayName: "GPU training v4", description: "Not published yet.",
				status: "draft", createdAt: "2026-09-15T09:00:00Z", k0sVersion: k0s136,
			},
		},
	},
	{
		id:               "cpu-general",
		displayName:      "CPU general purpose",
		description:      "A single worker pool, for the case where no pool is created implicitly.",
		status:           "available",
		version:          1,
		noGroupInterface: true,
		pools: []fakePool{
			{id: "workers", role: "worker", displayName: "Workers", def: i32(1), min: i32(1), max: i32(8)},
		},
		versions: []fakeVersion{
			{
				versionID: "55555555-5555-5555-5555-555555555555", version: 1,
				displayName: "CPU general v1", description: "The only version.",
				status: "available", createdAt: "2026-02-11T09:00:00Z", k0sVersion: k0s134,
			},
		},
	},
	{
		id:          "gpu-single",
		displayName: "GPU single pool",
		description: "A single worker pool that takes security groups.",
		status:      "available",
		version:     1,
		pools: []fakePool{
			{id: "workers", role: "worker", displayName: "Workers", def: i32(1), min: i32(1), max: i32(8)},
		},
		versions: []fakeVersion{
			{
				versionID: "66666666-6666-6666-6666-666666666666", version: 1,
				displayName: "GPU single pool v1", description: "The only version.",
				status: "available", createdAt: "2026-02-11T09:00:00Z", k0sVersion: k0s134,
			},
		},
	},
	{
		id:          "gpu-inference",
		displayName: "GPU inference",
		description: "A version history built for upgrades.",
		status:      "available",
		version:     5,
		pools: []fakePool{
			controlPlanePool(),
			{id: "workers", role: "worker", displayName: "Workers", def: i32(2), min: i32(1), max: i32(8)},
		},
		versions: []fakeVersion{
			{
				versionID: "aaaaaaaa-0000-4000-8000-000000000001", version: 1,
				displayName: "GPU inference v1", status: "available",
				createdAt: "2026-03-01T09:00:00Z", k0sVersion: k0s134,
			},
			{
				versionID: "aaaaaaaa-0000-4000-8000-000000000002", version: 2,
				displayName: "GPU inference v2", description: "At most four workers.", status: "available",
				createdAt: "2026-04-01T09:00:00Z", k0sVersion: k0s134,
				poolMax: map[string]int32{"workers": 4},
			},
			{
				versionID: "aaaaaaaa-0000-4000-8000-000000000003", version: 3,
				displayName: "GPU inference v3", description: "Never published.", status: "draft",
				createdAt: "2026-05-01T09:00:00Z", k0sVersion: k0s135,
			},
			{
				versionID: "aaaaaaaa-0000-4000-8000-000000000004", version: 4,
				displayName: "GPU inference v4", status: "available",
				createdAt: "2026-06-01T09:00:00Z", k0sVersion: k0s135,
			},
			{
				versionID: "aaaaaaaa-0000-4000-8000-000000000005", version: 5,
				displayName: "GPU inference v5", description: "Its upgrade does not reconcile.", status: "available",
				createdAt: "2026-07-01T09:00:00Z", k0sVersion: k0s136,
				upgradeFails: true,
			},
		},
	},
	boundsType("gpu-minraise", "bbbbbbbb", "A later version raises the workers' minimum to 3.",
		fakeVersion{}, fakeVersion{poolMin: map[string]int32{"workers": 3}}),
	boundsType("gpu-minlower", "cccccccc", "A later version lowers the workers' minimum from 2 to 1.",
		fakeVersion{poolMin: map[string]int32{"workers": 2}}, fakeVersion{}),
	boundsType("gpu-chain", "dddddddd", "The third version allows one worker; the fourth is BMaaS-only.",
		fakeVersion{}, fakeVersion{}, fakeVersion{poolMax: map[string]int32{"workers": 1}},
		fakeVersion{bmaasOnly: true}, fakeVersion{}),
	poolGrowType(),
	{
		id:          "gpu-preview",
		displayName: "GPU preview",
		description: "Only a draft so far.",
		status:      "draft",
		version:     1,
		pools: []fakePool{
			{id: "workers", role: "worker", displayName: "Workers", def: i32(1), min: i32(1), max: i32(8)},
		},
		versions: []fakeVersion{
			{
				versionID: "ffffffff-0000-4000-8000-000000000001", version: 1,
				displayName: "GPU preview v1", status: "draft",
				createdAt: "2026-10-01T09:00:00Z", k0sVersion: k0s136,
			},
		},
	},
	{
		id:          "mixed-cpu-gpu",
		displayName: "Mixed CPU and GPU",
		description: "A CPU pool that can't be empty, and a GPU pool that starts empty and grows later.",
		status:      "available",
		version:     1,
		pools: []fakePool{
			controlPlanePool(),
			{id: "cpu-workers", role: "worker", displayName: "CPU workers", def: i32(1), min: i32(1), max: i32(4)},
			{id: "gpu-workers", role: "worker", displayName: "GPU workers", def: i32(0), min: i32(0), max: i32(8)},
		},
		versions: []fakeVersion{
			{
				versionID: "abababab-0000-4000-8000-000000000001", version: 1,
				displayName: "Mixed CPU and GPU v1", status: "available",
				createdAt: "2026-11-01T09:00:00Z", k0sVersion: k0s136,
				vpcs: []string{"fabric"},
			},
		},
	},
}

var vpcWaitTestCatalog = []fakeClusterType{
	{
		id:          "bare-metal-no-vpc",
		displayName: "Bare metal without a VPC",
		description: "A single worker pool and an empty network schema.",
		status:      "available",
		version:     1,
		pools: []fakePool{
			{id: "workers", role: "worker", displayName: "Workers", def: i32(1), min: i32(1), max: i32(8)},
		},
		versions: []fakeVersion{
			{
				versionID: "acacacac-0000-4000-8000-000000000001", version: 1,
				displayName: "Bare metal without a VPC v1", status: "available",
				createdAt: "2026-11-02T09:00:00Z", bmaasOnly: true, vpcs: []string{},
			},
		},
	},
	{
		id:               "bare-metal-unreadable-vpc",
		displayName:      "Bare metal with an unreadable type version",
		description:      "A type whose version read fails after create.",
		status:           "available",
		version:          1,
		versionReadFails: true,
		pools: []fakePool{
			{id: "workers", role: "worker", displayName: "Workers", def: i32(1), min: i32(1), max: i32(8)},
		},
		versions: []fakeVersion{
			{
				versionID: "adadadad-0000-4000-8000-000000000001", version: 1,
				displayName: "Bare metal with an unreadable type version v1", status: "available",
				createdAt: "2026-11-03T09:00:00Z", bmaasOnly: true, vpcs: []string{"fabric"},
			},
		},
	},
}

func poolGrowType() fakeClusterType {
	ct := boundsType("gpu-poolgrow", "eeeeeeee", "The second version brings a one-node system pool.",
		fakeVersion{}, fakeVersion{})
	ct.pools = append(ct.pools,
		fakePool{id: "system", role: "worker", displayName: "System", def: i32(1), min: i32(1), max: i32(1), since: 2})
	return ct
}

func controlPlanePool() fakePool {
	return fakePool{id: controlPlane, role: controlPlane, displayName: "Control plane", def: i32(1), min: i32(1), max: i32(1)}
}

const (
	controlPlane = "control-plane"
	k0s134       = "v1.34.0+k0s.0"
	k0s135       = "v1.35.1+k0s.0"
	k0s136       = "v1.36.0+k0s.0"
)

func boundsType(id, prefix, description string, versions ...fakeVersion) fakeClusterType {
	ct := fakeClusterType{
		id: id, displayName: id, description: description, status: "available",
		pools: []fakePool{
			controlPlanePool(),
			{id: "workers", role: "worker", displayName: "Workers", def: i32(2), min: i32(1), max: i32(8)},
		},
	}
	for _, v := range versions[:min(len(versions), math.MaxInt32)] {
		ct.version++
		n := ct.version
		v.versionID = fmt.Sprintf("%s-0000-4000-8000-%012d", prefix, n)
		v.version, v.status = n, "available"
		v.displayName = fmt.Sprintf("%s v%d", id, n)
		v.createdAt, v.k0sVersion = "2026-08-01T09:00:00Z", k0s135
		ct.versions = append(ct.versions, v)
	}
	return ct
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func findClusterType(id string) (fakeClusterType, bool) {
	for _, ct := range catalog {
		if ct.id == id {
			return ct, true
		}
	}
	return fakeClusterType{}, false
}

const contentType = "Content-Type"

func noSuchClusterType(w http.ResponseWriter) {
	apiError(w, http.StatusNotFound, "NOT_FOUND", "no such cluster type")
}

func clusterTypePath(region, id string) string {
	return regionPath(region) + clusterTypesSegment + id
}

const (
	clusterTypesSegment = "/compute/cluster-types/"
	versionsSegment     = "/versions/"
)

func regionPath(region string) string { return "/v1/regions/" + region }

func projectPath(region, project string) string { return regionPath(region) + "/projects/" + project }

func clusterPath(region, project, id string) string {
	return projectPath(region, project) + "/compute/clusters/" + id
}

func resolveClusterTypeRef(region, ref string) (string, fakeClusterType, fakeVersion, bool) {
	path := ref
	if i := strings.Index(path, "://"); i >= 0 {
		if j := strings.Index(path[i+3:], "/"); j >= 0 {
			path = path[i+3+j:]
		}
	}
	path = strings.TrimSuffix(path, "/")

	prefix := clusterTypePath(region, "")
	rest, ok := strings.CutPrefix(path, prefix)
	if !ok || rest == "" {
		return "", fakeClusterType{}, fakeVersion{}, false
	}

	slug, pin, pinned := strings.Cut(rest, versionsSegment)
	ct, found := findClusterType(slug)
	if !found {
		return "", fakeClusterType{}, fakeVersion{}, false
	}
	v, found := headVersion(ct)
	if pinned {
		v, found = findVersion(ct, pin)
	}
	if !found || v.status != "available" {
		return "", fakeClusterType{}, fakeVersion{}, false
	}
	// Always the pinned form, whichever arrived. An echo would pass a provider that compares strings.
	return versionRef(region, ct, v), ct, v, true
}

func clusterTypeURIHasForm(path string) bool {
	rest, ok := strings.CutPrefix(path, "/v1/regions/")
	if !ok || strings.ContainsAny(rest, "?#") {
		return false
	}
	region, tail, _ := strings.Cut(rest, clusterTypesSegment)
	slug, version, pinned := strings.Cut(tail, versionsSegment)
	if pinned && (version == "" || strings.Contains(version, "/")) {
		return false
	}
	if region == "" || slug == "" || strings.Contains(region, "/") || strings.Contains(slug, "/") {
		return false
	}
	return true
}

func (s *state) listRegions(w http.ResponseWriter, r *http.Request) {
	rows := make([]any, 0, len(fakeRegions))
	for _, region := range fakeRegions {
		rows = append(rows, region)
	}
	regionList.serve(w, r, rows)
}

func (s *state) listProjects(w http.ResponseWriter, r *http.Request) {
	org := r.URL.Query().Get("organizationId")
	search := strings.ToLower(r.URL.Query().Get("search"))
	status := r.URL.Query().Get("status")

	s.mu.Lock()
	defer s.mu.Unlock()

	matching := []any{}
	caller := scopedTo(r)
	for _, p := range projectKind.under(s.global(), "") {
		if (org != "" && p.org != org) || !caller.sees(p.org, p.id) {
			continue
		}
		if status != "" && p.status != status {
			continue
		}
		if search != "" && !strings.Contains(p.id, search) &&
			!strings.Contains(strings.ToLower(p.displayName), search) {
			continue
		}
		matching = append(matching, p.body())
	}
	projectList.serve(w, r, matching)
}

func (s *state) listClusterTypes(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")
	if region == "global" {
		gatewayNoRoute(w)
		return
	}
	include := r.URL.Query().Get("includeDeprecated") == "true"
	items := make([]any, 0, len(catalog))
	for _, ct := range catalog {
		head, ok := headVersion(ct)
		if !ok || ct.status != "available" && !include {
			continue
		}
		items = append(items, map[string]any{
			"id":          ct.id,
			"uid":         uidFor(scope{region: region}, "cluster-type", ct.id),
			"displayName": ct.displayName,
			"description": ct.description,
			"status":      ct.status,
			"version":     ct.version,
			"versionId":   head.versionID,
			"selfLink":    clusterTypePath(region, ct.id),
			"createdAt":   ct.versions[0].createdAt,
			"updatedAt":   ct.updatedAt(head),
		})
	}
	clusterTypeList.serve(w, r, items)
}

func (s *state) getClusterType(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")
	includeUnavailable := false
	if q := r.URL.Query(); q.Has("includeUnavailable") {
		v, err := strconv.ParseBool(strings.TrimSpace(q.Get("includeUnavailable")))
		if err != nil {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "includeUnavailable must be a boolean")
			return
		}
		includeUnavailable = v
	}
	ct, ok := findClusterType(r.PathValue("id"))
	if !ok {
		noSuchClusterType(w)
		return
	}
	v, ok := reportedVersion(ct, includeUnavailable)
	if !ok {
		apiError(w, http.StatusNotFound, "NOT_FOUND", "cluster type not found")
		return
	}
	out := clusterTypeJSON(region, ct, v)
	out["selfLink"] = clusterTypePath(region, ct.id)
	out["createdAt"] = ct.versions[0].createdAt
	writeJSON(w, http.StatusOK, out)
}

func reportedVersion(ct fakeClusterType, includeUnavailable bool) (fakeVersion, bool) {
	var newest, newestAvailable fakeVersion
	for _, v := range ct.versions {
		if v.version > newest.version {
			newest = v
		}
		if v.status == "available" && v.version > newestAvailable.version {
			newestAvailable = v
		}
	}
	switch {
	case newestAvailable.version > 0:
		return newestAvailable, true
	case includeUnavailable && newest.version > 0:
		return newest, true
	}
	return fakeVersion{}, false
}

func (s *state) listClusterTypeVersions(w http.ResponseWriter, r *http.Request) {
	ct, ok := findClusterType(r.PathValue("id"))
	if !ok {
		noSuchClusterType(w)
		return
	}

	want := r.URL.Query().Get("status")
	switch want {
	case "", "available", "draft", "deprecated":
	default:
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"status "+want+" is not one of available, draft, deprecated")
		return
	}

	items := []any{}
	for _, v := range ct.versions {
		if want != "" && v.status != want {
			continue
		}
		items = append(items, map[string]any{
			"versionId":   v.versionID,
			"version":     v.version,
			"displayName": v.displayName,
			"description": v.description,
			"status":      v.status,
			"createdAt":   v.createdAt,
			// No k0sVersion: the contract's list record has none, which is why the provider fans out.
		})
	}
	clusterTypeVersionList.serve(w, r, items)
}

func (s *state) getClusterTypeVersion(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")
	ct, ok := findClusterType(r.PathValue("id"))
	if !ok {
		noSuchClusterType(w)
		return
	}
	if ct.versionReadFails {
		apiError(w, http.StatusInternalServerError, "INTERNAL", "injected cluster type version read failure")
		return
	}

	id := r.PathValue("versionId")
	if !looksLikeUUID(id) {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "versionId is not a UUID")
		return
	}
	for _, v := range ct.versions {
		if v.versionID == id {
			writeJSON(w, http.StatusOK, clusterTypeJSON(region, ct, v))
			return
		}
	}
	apiError(w, http.StatusNotFound, "NOT_FOUND", "no such cluster type version")
}

func looksLikeUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
			if !isHex {
				return false
			}
		}
	}
	return true
}

func clusterTypeJSON(region string, ct fakeClusterType, version fakeVersion) map[string]any {
	loc := scope{region: region}
	pools := make([]any, 0, len(ct.pools))
	topology, replicas := "hcp", int32(3)
	for _, p := range ct.pools {
		if !p.at(version.version) {
			continue
		}
		if p.role == controlPlane {
			topology, replicas = "standalone", max(1, orZero(p.def))
		}
		pool := map[string]any{
			"id":                p.id,
			"uid":               uidFor(loc, "cluster-type-node-pool", ct.id+"/"+p.id),
			"role":              p.role,
			"displayName":       p.displayName,
			"machineType":       regionPath(region) + "/compute/machine-types/fake-" + p.id,
			"networkAttachment": map[string]any{},
			"versionIntroduced": max(1, p.since),
		}
		setPresent(pool, "nodeCountDefault", p.def)
		setPresent(pool, "nodeCountMin", p.min)
		setPresent(pool, "nodeCountMax", p.max)
		if lo, ok := version.poolMin[p.id]; ok {
			pool["nodeCountMin"] = lo
		}
		if hi, ok := version.poolMax[p.id]; ok {
			pool["nodeCountMax"] = hi
		}
		pools = append(pools, pool)
	}

	vpcIDs := version.vpcs
	if vpcIDs == nil {
		vpcIDs = []string{"fabric"}
	}
	vpcs := make([]map[string]any, 0, len(vpcIDs))
	for _, id := range vpcIDs {
		vpcs = append(vpcs, map[string]any{"id": id, "backend": "nico"})
	}
	networks := []map[string]any{}
	if len(vpcIDs) != 0 {
		networks = append(networks, map[string]any{
			"id": "mgmt", "vpc": vpcIDs[0], "type": "evpn", "evpn": map[string]any{"type": "l2vpn"},
		})
	}

	out := map[string]any{
		"id":            ct.id,
		"uid":           uidFor(loc, "cluster-type", ct.id),
		"displayName":   ct.displayName,
		"description":   ct.description,
		"status":        version.status,
		"version":       version.version,
		"versionId":     version.versionID,
		"selfLink":      clusterTypePath(region, ct.id) + versionsSegment + version.versionID,
		"createdAt":     version.createdAt,
		"updatedAt":     ct.updatedAt(version),
		"nodePools":     pools,
		"networkSchema": map[string]any{"vpcs": vpcs, "networks": networks},
	}
	if !version.bmaasOnly {
		out["k8s"] = clusterTypeKubernetes(version.k0sVersion, topology, replicas)
	}
	return out
}

func clusterTypeKubernetes(version, topology string, replicas int32) map[string]any {
	return map[string]any{
		"k0sVersion":             version,
		"k0sNetworkProvider":     "calico",
		"podCidrs":               []string{"10.0.0.0/17"},
		"serviceCidrs":           []string{"10.96.0.0/12"},
		"clusterTemplateName":    "fake-template",
		"clusterTemplateVersion": "v1-34-0",
		"services":               []any{},
		"controlPlane": map[string]any{
			"type": topology, "replicas": replicas, "bootstrapConfig": map[string]any{}, "opConfig": map[string]any{},
		},
		"workers": map[string]any{"defaults": map[string]any{}},
	}
}

func boundVersion(ref string) (fakeClusterType, fakeVersion, bool) {
	rest := ref[strings.Index(ref, "/cluster-types/")+len("/cluster-types/"):]
	slug, pin, _ := strings.Cut(rest, versionsSegment)
	ct, ok := findClusterType(slug)
	if !ok {
		return fakeClusterType{}, fakeVersion{}, false
	}
	for _, v := range ct.versions {
		if v.versionID == pin || fmt.Sprintf("%d", v.version) == pin {
			return ct, v, true
		}
	}
	return ct, fakeVersion{}, false
}

func poolsForVersion(ct fakeClusterType, version fakeVersion) []fakePool {
	var pools []fakePool
	for _, pool := range ct.pools {
		if pool.at(version.version) {
			pools = append(pools, pool)
		}
	}
	return pools
}

func admitComputeType(w http.ResponseWriter, region, ref string) (string, fakeClusterType, fakeVersion, bool) {
	if !clusterTypeURIHasForm(ref) {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"validation: clusterType is not a valid ClusterType URI")
		return "", fakeClusterType{}, fakeVersion{}, false
	}
	resolved, ct, version, ok := resolveClusterTypeRef(region, ref)
	if !ok {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"clusterType does not resolve to an available cluster type version in this region: "+ref)
	}
	return resolved, ct, version, ok
}

func (s *state) createCluster(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")

	var body struct {
		ID          *string            `json:"id"`
		ClusterType string             `json:"clusterType"`
		DisplayName *string            `json:"displayName"`
		Description *string            `json:"description"`
		Tags        *map[string]string `json:"tags"`
		NodePools   *[]struct {
			ID        string `json:"id"`
			NodeCount *int   `json:"nodeCount"`
		} `json:"nodePools"`
		SecurityGroups *[]string       `json:"securityGroups"`
		Storage        *clusterStorage `json:"storage"`
		SSHAccess      []sshUser       `json:"sshAccess"`
	}
	if !decode(w, r, &body) {
		return
	}
	if msg := invalidSSHAccess(body.SSHAccess); msg != "" {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", msg)
		return
	}
	if body.Storage != nil {
		if msg := ceilingRefusal(body.Storage); msg != "" {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "validation: "+msg)
			return
		}
	}
	if body.ClusterType == "" {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "clusterType is required")
		return
	}
	resolved, ct, version, ok := admitComputeType(w, region, body.ClusterType)
	if !ok {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o, _, ok := clusterKind.admit(s, w, r)
	if !ok {
		return
	}
	id, ok := clusterKind.claim(s, w, o, "", body.ID)
	if !ok {
		return
	}

	versionPools := poolsForVersion(ct, version)
	pools := make(map[string]int, len(versionPools))
	for _, pool := range versionPools {
		pools[pool.id] = 0
		if pool.def != nil {
			pools[pool.id] = int(*pool.def)
		}
	}
	if body.NodePools != nil {
		for _, override := range *body.NodePools {
			if _, known := pools[override.ID]; !known {
				apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
					fmt.Sprintf("no node pool %s on the bound cluster type", override.ID))
				return
			}
			if override.NodeCount != nil {
				pools[override.ID] = *override.NodeCount
			}
		}
	}
	if msg := outOfBounds(ct, version, pools); msg != "" {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", msg)
		return
	}
	var groups []string
	if body.SecurityGroups != nil {
		groups = *body.SecurityGroups
		if !o.admitsGroups(w, ct, groups) {
			return
		}
	}

	c := &cluster{
		id:          id,
		uid:         o.newUID("cluster", id),
		project:     r.PathValue("project"),
		ct:          ct,
		version:     version,
		clusterType: resolved,
		displayName: body.DisplayName,
		description: body.Description,
		pools:       pools,
		state:       "creating",

		securityGroups: groups,
		sshAccess:      o.keysAsCredentials(body.SSHAccess),
		endpointHeld:   nameCarries(body.DisplayName, endpointLate),
		legacyTimeoutEventStage: s.legacyTimeoutEventStage &&
			(nameCarries(body.DisplayName, createsSlowly) || nameCarries(body.DisplayName, neverSettles)),
	}
	if body.Storage != nil {
		c.ceiling = *body.Storage.CeilingGiB
	}
	if body.Tags != nil {
		c.tagsSent = true
		c.tags = *body.Tags
	}
	c.start("provisioning the cluster", "reserving-hardware", "provisioning-nodes", "bootstrapping-control-plane", joiningWorkers)
	clusterKind.put(o, "", id, c)
	o.vpcForOwner("cluster", id, c.uid)

	writeJSON(w, http.StatusCreated, s.clusterBody(region, c, false))
}

func (s *state) getCluster(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")

	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := clusterKind.read(w, r, s.in(r))
	if !ok {
		return
	}
	body := s.clusterBody(region, c, true)
	if r.URL.Query().Get("includeStages") == "true" && c.op != nil {
		op := c.op.json()
		op["progress"], op["stages"] = c.op.progress()
		body["operation"] = op
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *state) listClusterSSHAccess(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, _, ok := clusterKind.find(w, r, s.in(r))
	if !ok {
		return
	}
	writeBody(w, http.StatusOK, readSSHAccess(c.sshAccess, c.released))
}

func (s *state) listClusters(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")

	s.mu.Lock()
	defer s.mu.Unlock()
	clusters, _ := clusterKind.list(w, r, s.in(r))

	items := make([]any, 0, len(clusters))
	for _, c := range clusters {
		items = append(items, s.clusterBody(region, c, true))
	}
	clusterList.serve(w, r, items)
}

func (s *state) updateCluster(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")

	var body struct {
		DisplayName    *string            `json:"displayName"`
		Description    *string            `json:"description"`
		Tags           *map[string]string `json:"tags"`
		SecurityGroups *[]string          `json:"securityGroups"`
		Storage        *clusterStorage    `json:"storage"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.SecurityGroups != nil && (body.DisplayName != nil || body.Description != nil || body.Tags != nil) {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"securityGroups cannot be combined with other fields in one PATCH; send it on its own")
		return
	}
	if body.Storage != nil {
		msg := ceilingRefusal(body.Storage)
		if msg == "" && body.SecurityGroups != nil {
			msg = "storage cannot be combined with securityGroups"
		}
		if msg != "" {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "validation: "+msg)
			return
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)

	c, _, ok := clusterKind.find(w, r, o)
	if !ok {
		return
	}
	if body.SecurityGroups != nil {
		s.patchClusterGroups(w, region, o, c, *body.SecurityGroups)
		return
	}
	if c.state == "deleting" {
		apiError(w, http.StatusConflict, "CONFLICT", fmt.Sprintf("cluster %q is being deleted", c.id))
		return
	}
	if body.Storage != nil {
		want := *body.Storage.CeilingGiB
		if want < c.ceiling {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
				fmt.Sprintf("storage.ceilingGiB cannot be lowered from %d to %d", c.ceiling, want))
			return
		}
		if want != c.ceiling && c.state != "active" {
			errorEnvelope(w, http.StatusConflict, "", "conflict: cluster \""+c.id+"\" is "+c.state+
				"; a storage raise needs it active", nil)
			return
		}
		c.ceiling = want
	}

	c.displayName = patchString(c.displayName, body.DisplayName)
	c.description = patchString(c.description, body.Description)
	if body.Tags != nil {
		c.tagsSent = true
		c.tags = *body.Tags
	}

	writeJSON(w, http.StatusOK, s.clusterBody(region, c, false))
}

func (s *state) patchClusterGroups(w http.ResponseWriter, region string, o *objects, c *cluster, groups []string) {
	if c.released {
		msg := fmt.Sprintf("cluster %q has a delete that did not complete; retry the delete", c.id)
		if c.state == "deleting" {
			msg = fmt.Sprintf("cluster %q is being deleted", c.id)
		}
		apiError(w, http.StatusConflict, "CONFLICT", msg)
		return
	}
	if len(groups) > 0 && !o.admitsGroups(w, c.ct, groups) {
		return
	}
	if c.state != "active" && c.state != "failed" {
		apiError(w, http.StatusConflict, "CONFLICT",
			fmt.Sprintf("cluster %q cannot change its security groups in state %q", c.id, c.state))
		return
	}
	c.securityGroups = groups
	c.beginUpdate("applying security groups", "rendering-network-bundles")
	writeJSON(w, http.StatusAccepted, s.clusterBody(region, c, false))
}

func (s *state) scaleCluster(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")

	var body struct {
		NodePools []struct {
			ID        string `json:"id"`
			NodeCount int    `json:"nodeCount"`
		} `json:"nodePools"`
	}
	if !decode(w, r, &body) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)

	c, _, ok := clusterKind.find(w, r, o)
	if !ok {
		return
	}
	if c.state != "active" {
		errorEnvelope(w, http.StatusConflict, "", fmt.Sprintf("cluster %q is not ACTIVE", c.id), nil)
		return
	}
	if len(body.NodePools) == 0 {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "nodePools is required")
		return
	}

	up, down := false, false
	wanted := make(map[string]int, len(body.NodePools))
	for _, want := range body.NodePools {
		current, known := c.pools[want.ID]
		if !known {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", fmt.Sprintf("no node pool %s on this cluster", want.ID))
			return
		}
		if want.NodeCount == current {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
				fmt.Sprintf("pool %s is already at %d; there is nothing to scale", want.ID, current))
			return
		}
		up = up || want.NodeCount > current
		down = down || want.NodeCount < current
		wanted[want.ID] = want.NodeCount
	}
	if up && down {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"a single scale request may not mix increases with decreases")
		return
	}
	if msg := outOfBounds(c.ct, c.version, wanted); msg != "" {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", msg)
		return
	}

	c.targets = wanted
	c.beginUpdate("scaling node pools", "reserving-hardware", "provisioning-nodes")

	writeJSON(w, http.StatusOK, s.clusterBody(region, c, false))
}

func (c *cluster) beginUpdate(message string, stages ...string) {
	c.state, c.reads = "updating", 0
	c.start(message, stages...)
}

func (c *cluster) start(message string, stages ...string) {
	started := time.Now().UTC()
	c.op = &fakeOperation{
		executionID: fmt.Sprintf("%s-op-%d", c.id, executions.Add(1)),
		status:      "running",
		settled:     started,
		startedAt:   started.Format(time.RFC3339Nano),
		stages:      stages,
		note:        message,
	}
	c.eventStart = len(c.events)
	c.record("info", "cluster", "", message)
	c.stateReason, c.stateMessage = "", ""
	for _, stage := range stages {
		c.record("info", "cluster", stage, "stage "+stage+" in progress")
	}
}

func (c *cluster) finish(status string) error {
	if status == "failed" && (c.state == "active" || c.op.sawActive) {
		return errors.New("cannot fail an execution after its cluster became active")
	}
	c.op.sawActive = c.op.sawActive || status == "succeeded"
	// Strictly after the start and any earlier settle, which a coarse clock wouldn't keep.
	completed := time.Now().UTC()
	if !completed.After(c.op.settled) {
		completed = c.op.settled.Add(time.Nanosecond)
	}
	c.op.settled = completed
	c.op.status, c.op.completedAt = status, completed.Format(time.RFC3339Nano)
	if status != "succeeded" {
		c.op.reason, c.op.message = c.stateReason, c.stateMessage
		return nil
	}
	c.op.reason, c.op.message = "", ""
	return nil
}

func (o *fakeOperation) json() map[string]any {
	out := map[string]any{
		"executionId": o.executionID,
		"status":      o.status,
		"startedAt":   o.startedAt,
	}
	setNonEmpty(out, "message", o.message)
	setNonEmpty(out, "completedAt", o.completedAt)
	setNonEmpty(out, "reason", o.reason)
	return out
}

func (o *fakeOperation) progress() (map[string]any, []any) {
	stages := make([]any, 0, len(o.stages))
	current := ""
	for i, key := range o.stages {
		status := "pending"
		switch {
		case i < o.done:
			status = "done"
		case i == o.done && o.status == "running":
			status, current = "inProgress", key
		}
		stages = append(stages, map[string]any{"key": key, "label": key, "status": status})
	}
	total := len(o.stages)
	inProgress := 0
	if current != "" {
		inProgress = 1
	}
	progress := map[string]any{
		"completed":       o.done,
		"total":           total,
		"percentComplete": o.done * 100 / max(total, 1),
		"counts": map[string]any{
			"done": o.done, "inProgress": inProgress, "pending": total - o.done - inProgress,
			"failed": 0, "skipped": 0,
		},
	}
	setNonEmpty(progress, "current", current)
	return progress, stages
}

func (s *state) deleteCluster(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)

	c, where, ok := clusterKind.find(w, r, o)
	if !ok {
		return
	}
	switch c.state {
	case "creating", "updating":
		c.refusedBusy = true
		apiError(w, http.StatusConflict, "CONFLICT", fmt.Sprintf(
			"cluster %q is %s; delete requires active or failed. Cancel the in-flight operation first "+
				"(POST .../clusters/%s/cancel)", c.id, c.state, c.id))
		return
	case "deleting":
		recordedConflict(w, fmt.Sprintf(
			"conflict: cluster %q is already being deleted; wait for the delete to settle", c.id), "")
		return
	}
	c.released = true
	clusterKind.tearDown(o, where, c)
	c.stateReason, c.stateMessage = "", ""
	c.start("deleting the cluster", "draining", "releasing-hardware")
	w.WriteHeader(http.StatusNoContent)
}

func settlingRead(state string, displayName *string, reads *int) bool {
	*reads = *reads + 1
	lasts := settleAfter
	if state == "creating" && nameCarries(displayName, createsSlowly) {
		lasts = slowReads
	}
	if *reads < lasts {
		return false
	}
	*reads = 0
	return true
}

func (o *objects) advance(c *cluster) (bool, error) {
	if settled, err := c.settleCancel(); settled {
		return false, err
	}
	if c.state == "active" || (c.state == "updating" && c.upgradeTo != nil && nameCarries(c.displayName, holdsUpgrade)) {
		return false, nil
	}
	if (c.state == "creating" || c.state == "updating") && nameCarries(c.displayName, neverSettles) {
		return false, nil
	}
	if holdsUntilRefused(c.state, c.displayName, c.refusedBusy) {
		return false, nil
	}
	// Set on the first read in flight, not in start: the write's own answer carries no message.
	if c.op != nil && c.op.status == "running" && c.stateMessage == "" {
		c.stateMessage, c.op.message = c.op.note, c.op.note
	}
	if !settlingRead(c.state, c.displayName, &c.reads) {
		return false, nil
	}
	switch {
	case c.state == "creating" && nameCarries(c.displayName, createFails):
		c.state = "failed"
		c.stateReason, c.stateMessage = "RESERVATION_FAILED", "no hosts could be reserved for the node pools"
		return false, c.finish("failed")
	case c.state == "creating" && nameCarries(c.displayName, watchdogFails) && !c.watchdogDone:
		c.state = "failed"
		c.stateReason, c.stateMessage = "TIMEOUT", "the platform watchdog stopped the create"
		c.watchdogDone = true
	case c.state == "failed" && c.watchdogDone && c.failedReads < watchdogReads:
		c.failedReads++
	case c.state == "failed" && c.watchdogDone:
		c.stateReason, c.stateMessage = "", ""
		return false, c.complete()
	case c.state == "creating" || c.state == "updating":
		return false, c.complete()
	}
	return false, nil
}

func (c *cluster) complete() error {
	for id, target := range c.targets {
		c.pools[id] = target
	}
	c.targets = nil
	c.state = "active"
	c.stateMessage = ""
	if c.upgradeTo != nil {
		settleUpgrade(c)
	}
	c.op.done = len(c.op.stages)
	if c.state == "failed" {
		return c.finish("failed")
	}
	return c.finish("succeeded")
}

func (s *state) clusterBody(region string, c *cluster, read bool) map[string]any {
	pools := make([]any, 0, len(c.pools))
	total := 0
	for _, id := range sortedMapKeys(c.pools) {
		count := c.pools[id]
		pool := map[string]any{
			"id":                    id,
			"uid":                   uidFor(scope{region, c.project}, "cluster-node-pool", c.uid+"/"+id),
			"clusterTypeNodePoolId": id,
			"nodeCount":             count,
			"createdAt":             fixedTime,
			"updatedAt":             fixedTime,
		}
		if target, pending := c.targets[id]; pending {
			pool["targetNodeCount"] = target
		}
		pools = append(pools, pool)
		total += count
	}

	body := map[string]any{
		"id":              c.id,
		"clusterType":     c.clusterType,
		"nodePools":       pools,
		"nodeCount":       total,
		"state":           c.state,
		"securityGroups":  clusterGroups(c),
		"selfLink":        clusterPath(region, c.project, c.id),
		"uid":             c.uid,
		"createdAt":       fixedTime,
		"updatedAt":       fixedTime,
		"health":          clusterHealth(c),
		"clusterTypeName": c.ct.displayName,
	}
	if c.op != nil {
		body["operation"] = c.op.json()
	}
	controlPlane := map[string]any{}
	if hosted := hostedControlPlane(c); hosted != nil {
		controlPlane["hosted"] = hosted
	}
	if url := clusterEndpoint(region, c); url != "" {
		controlPlane["endpoint"] = map[string]any{"url": url}
	}
	if len(controlPlane) > 0 {
		body["controlPlane"] = controlPlane
	}
	setPresent(body, "displayName", c.displayName)
	setPresent(body, "description", c.description)
	body["tags"] = map[string]string{}
	if len(c.tags) > 0 {
		body["tags"] = c.tags
	}
	body["systemTags"] = map[string]string{}
	if c.ceiling > 0 {
		body["storage"] = map[string]any{"ceilingGiB": c.ceiling}
	}
	if c.upgradeTo != nil {
		body["targetClusterTypeVersionId"] = c.upgradeTo.versionID
	}
	setNonEmpty(body, "stateMessage", c.stateMessage)
	setNonEmpty(body, "stateReason", c.stateReason)
	if read {
		// Mutation responses "never populate it".
		if next, ok := nextAvailable(c.ct, c.version.version); ok {
			body["nextAvailableClusterTypeVersion"] = versionRef(region, c.ct, next)
		}
	}
	return body
}

// Unset fields are explicit nulls, not omitted, as the platform answers them.
func clusterHealth(c *cluster) map[string]any {
	health := map[string]any{"state": "unknown", "reason": nil, "observedAt": nil, "expiresAt": nil}
	switch c.state {
	case "creating":
		health["reason"] = "health assessment is withheld while the cluster is being created"
	case "deleting":
		health["reason"] = "health assessment is withheld while the cluster is being deleted"
	case "active", "updating":
		health["state"], health["observedAt"] = "healthy", fixedTime
	}
	return health
}

const fixedTime = "2026-09-21T00:00:00Z"

// The contract's deprecated counters are still always present beside state.
func hostedControlPlane(c *cluster) map[string]any {
	if c.state == "creating" {
		return nil
	}
	_, v, _ := boundVersion(c.clusterType)
	hosted := map[string]any{
		"state":               "ready",
		"message":             "3 of 3 control-plane replicas are ready",
		"version":             v.k0sVersion,
		"desiredReplicas":     3,
		"readyReplicas":       3,
		"observedAt":          fixedTime,
		"ready":               true,
		"initialized":         true,
		"replicas":            3,
		"updatedReplicas":     3,
		"unavailableReplicas": 0,
	}
	if c.upgradeTo != nil {
		hosted["state"] = "progressing"
		hosted["message"] = "1 of 3 control-plane replicas run the requested version"
		hosted["updatedReplicas"] = 1
	}
	return hosted
}

func clusterEndpoint(region string, c *cluster) string {
	if c.state == "creating" || c.endpointHeld {
		return ""
	}
	return fmt.Sprintf("https://%s.%s.k8s.example.invalid:%d", c.id, region, 6443+c.endpointMoves)
}

func (s *state) clusterEndpointHarness(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.in(r).clusters[at{id: r.PathValue("id")}]
	if !ok {
		http.Error(w, "no such cluster", http.StatusNotFound)
		return
	}
	switch r.PathValue("action") {
	case "publish":
		c.endpointHeld = false
	case "move":
		c.endpointMoves++
	default:
		http.Error(w, "want publish or move", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *state) dropVPCHarness(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)
	id := r.PathValue("id")
	if _, ok := o.vpcs[at{id: id}]; !ok {
		http.Error(w, "no such VPC", http.StatusNotFound)
		return
	}
	o.dropOwnerNetwork(id)
	o.dropVPC(id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *state) emptyOwnedVPCListHarness(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("count"))
	if err != nil || n < 0 {
		http.Error(w, "count must be a non-negative integer", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.emptyOwnedVPCLists = n
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *state) listKubeconfigs(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, _, ok := clusterKind.find(w, r, s.in(r))
	if !ok {
		return
	}
	failed := c.state == "active" && nameCarries(c.displayName, kubeconfigFails)
	if !failed && !c.kubeconfigReady() {
		kubeconfigList.serve(w, r, nil)
		return
	}
	id, uid := c.kubeconfigIdentity()
	row := map[string]any{
		"id":        id,
		"uid":       uid,
		"createdAt": fixedTime,
		"selfLink":  clusterPath(r.PathValue("region"), c.project, c.id) + "/kubeconfig",
	}
	if failed {
		row["status"] = "failed"
		row["failureReason"] = "the fake refused to issue this kubeconfig"
	} else {
		row["status"] = "active"
		row["issuedFor"] = "cluster-admin"
	}
	kubeconfigList.serve(w, r, []any{row})
}

func (c *cluster) kubeconfigIdentity() (id, uid string) {
	uid = uidFor(scope{project: c.project}, "kubeconfig", c.uid)
	return "kc-" + strings.ReplaceAll(uid, "-", ""), uid
}

// Issued settleAfter reads after active, since the contract calls the 404 transient.
func (c *cluster) kubeconfigReady() bool {
	if c.kubeconfigIssued {
		return true
	}
	if c.state != "active" || nameCarries(c.displayName, kubeconfigFails) {
		return false
	}
	c.kubeconfigReads++
	if c.kubeconfigReads > settleAfter {
		c.kubeconfigIssued = true
	}
	return c.kubeconfigIssued
}

func (s *state) downloadKubeconfig(w http.ResponseWriter, r *http.Request) {
	s.serveKubeconfig(w, r, r.PathValue("kid"))
}

func (s *state) getClusterKubeconfig(w http.ResponseWriter, r *http.Request) {
	s.serveKubeconfig(w, r, "")
}

func (s *state) serveKubeconfig(w http.ResponseWriter, r *http.Request, kid string) {
	id := r.PathValue("id")

	s.mu.Lock()
	defer s.mu.Unlock()
	c, _, ok := clusterKind.find(w, r, s.in(r))
	if !ok {
		return
	}
	expectedID, _ := c.kubeconfigIdentity()
	if kid != "" && kid != expectedID {
		apiError(w, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("kubeconfig %q", kid))
		return
	}
	if !c.kubeconfigReady() {
		apiError(w, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("cluster %q has no kubeconfig", id))
		return
	}
	c.kubeconfigServed++
	if nameCarries(c.displayName, kubeconfigReissueDenied) && c.kubeconfigServed == 2 {
		apiError(w, http.StatusForbidden, "PERMISSION_DENIED",
			fmt.Sprintf("the caller may no longer read the kubeconfig of cluster %q", id))
		return
	}
	w.Header().Set(contentType, "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", c.id+"-kubeconfig.yaml"))
	w.WriteHeader(http.StatusOK)
	if body, ok := s.expiringKubeconfig(c); ok {
		if _, err := io.WriteString(w, body); err != nil {
			log.Printf("fakeapi: write response: %v", err)
		}
		return
	}

	if _, err := fmt.Fprintf(w, `apiVersion: v1
kind: Config
# NOT A REAL CREDENTIAL. Served by internal/tools/fakeapi for local
# verification. It authenticates against nothing.
clusters:
  - name: %s
    cluster:
      server: https://%s.fake.invalid:6443
contexts:
  - name: %s
    context:
      cluster: %s
      user: fake-admin
current-context: %s
users:
  - name: fake-admin
    user:
      token: not-a-real-token
`, c.id, c.id, c.id, c.id, c.id); err != nil {
		log.Printf("fakeapi: write response: %v", err)
	}
}

func (s *state) createInstanceGroup(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")

	var body struct {
		ID          *string `json:"id"`
		ClusterType string  `json:"clusterType"`
		DisplayName *string `json:"displayName"`
		Description *string `json:"description"`
		NodePools   []struct {
			NodePool string `json:"nodePool"`
			Size     *int32 `json:"size"`
		} `json:"nodePools"`
		SSHAccess []sshUser `json:"sshAccess"`
	}
	if !decode(w, r, &body) {
		return
	}
	if msg := invalidSSHAccess(body.SSHAccess); msg != "" {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", msg)
		return
	}
	resolved, ct, version, ok := admitComputeType(w, region, body.ClusterType)
	if !ok {
		return
	}
	if len(body.NodePools) == 0 {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "nodePools is required")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o, _, ok := instanceGroupKind.admit(s, w, r)
	if !ok {
		return
	}
	id, ok := instanceGroupKind.claim(s, w, o, "", body.ID)
	if !ok {
		return
	}

	versionPools := poolsForVersion(ct, version)
	poolIDs := make(map[string]struct{}, len(versionPools))
	for _, pool := range versionPools {
		poolIDs[pool.id] = struct{}{}
	}
	sizes := make(map[string]*int32, len(body.NodePools))
	for _, p := range body.NodePools {
		if _, known := poolIDs[p.NodePool]; !known {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
				fmt.Sprintf("no node pool %s on the bound cluster type", p.NodePool))
			return
		}
		sizes[p.NodePool] = p.Size
	}
	pools := make(map[string]int32, len(versionPools))
	for _, cp := range versionPools {
		switch size := sizes[cp.id]; {
		case size != nil:
			pools[cp.id] = *size
		case cp.def != nil:
			pools[cp.id] = *cp.def
		default:
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
				"nodePools: pool "+cp.id+" has no nodeCountDefault, so nodeCount must be supplied")
			return
		}
	}

	g := &instanceGroup{
		id:          id,
		uid:         o.newUID("instance_group", id),
		project:     r.PathValue("project"),
		clusterType: resolved,
		displayName: body.DisplayName,
		description: body.Description,
		pools:       pools,
		sshAccess:   o.keysAsCredentials(body.SSHAccess),
		state:       "creating",
	}
	g.provisioning = sortedMapKeys(pools)
	for _, size := range pools {
		g.progressed = g.progressed || size > 0
	}
	g.run()
	instanceGroupKind.put(o, "", id, g)
	o.instanceGroupVPC(version, id, g.uid)
	writeJSON(w, http.StatusCreated, s.groupBody(region, g))
}

func (s *state) getInstanceGroup(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := instanceGroupKind.read(w, r, s.in(r))
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.groupBody(r.PathValue("region"), g))
}

func advanceGroup(_ *objects, g *instanceGroup) (bool, error) {
	if g.state == "active" {
		return false, nil
	}
	if !settlingRead(g.state, g.displayName, &g.reads) {
		return false, nil
	}
	switch {
	case g.state == "failed" && !g.cancelled:
	case g.cancelled && g.state == "failed":
		return true, nil
	case g.cancelled:
		g.state = "failed"
	case g.state == "creating" && nameCarries(g.displayName, createsForever):
	case g.state == "creating" && nameCarries(g.displayName, createFailsFired):
		g.rollBackUnfired()
	case g.state == "creating" && nameCarries(g.displayName, createFails):
		g.state, g.createFailed = "failed", true
	default:
		g.state = "active"
		g.provision()
	}
	return false, nil
}

func (g *instanceGroup) rollBackUnfired() {
	switch g.rollback {
	case "":
		for _, pool := range sortedMapKeys(g.pools) {
			switch {
			case g.pools[pool] == 0:
			case g.kept == "":
				g.kept = pool
			default:
				g.unfired = append(g.unfired, pool)
			}
		}
		g.rollback = "releasing"
		if len(g.unfired) == 0 {
			g.rollback = "released"
		}
	case "releasing":
		g.rollback = "released"
	default:
		g.rollback = ""
		g.state, g.held = "failed", map[string]int32{}
		if g.kept != "" {
			g.held[g.kept] = g.pools[g.kept]
		}
		g.provisioning = nil
	}
}

func (g *instanceGroup) keptReason() string {
	reason := fmt.Sprintf("provisioning failed; node pool(s) %s were kept because their hosts had started "+
		"provisioning; delete the group to remove them", g.kept)
	if len(g.unfired) > 0 {
		reason += fmt.Sprintf("; node pool(s) %s were released", strings.Join(g.unfired, ", "))
	}
	return reason
}

const rollbackInFlight = "provisioning failed; releasing the node pools that had not started provisioning"

func groupFailsTeardown(g *instanceGroup) bool {
	if !nameCarries(g.displayName, teardownFails) || g.teardownLost {
		return false
	}
	g.state, g.teardownLost = "failed", true
	return true
}

func clusterFailsTeardown(c *cluster) bool {
	if !nameCarries(c.displayName, teardownFails) || c.teardownLost {
		return false
	}
	c.state, c.teardownLost = "failed", true
	return true
}

func (s *state) listInstanceGroups(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")

	s.mu.Lock()
	defer s.mu.Unlock()
	groups, _ := instanceGroupKind.list(w, r, s.in(r))

	items := make([]any, 0, len(groups))
	for _, g := range groups {
		items = append(items, s.groupBody(region, g))
	}
	instanceGroupList.serve(w, r, items)
}

func (s *state) updateInstanceGroup(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")

	var body struct {
		DisplayName    *string   `json:"displayName"`
		Description    *string   `json:"description"`
		SecurityGroups *[]string `json:"securityGroups"`
	}
	if !decode(w, r, &body) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	g, _, ok := instanceGroupKind.find(w, r, s.in(r))
	if !ok {
		return
	}
	if body.SecurityGroups != nil {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"this fake does not model securityGroups")
		return
	}
	g.displayName = patchString(g.displayName, body.DisplayName)
	g.description = patchString(g.description, body.Description)
	writeJSON(w, http.StatusOK, s.groupBody(region, g))
}

func inUse(w http.ResponseWriter, message string) {
	errorEnvelope(w, http.StatusConflict, "", message,
		[]any{map[string]any{"reason": "CONFLICT_IN_USE", "message": message}})
}

func scaleConflict(w http.ResponseWriter, displayName *string, reason, message string) {
	if !nameCarries(displayName, apiV14) {
		inUse(w, message)
		return
	}
	errorEnvelope(w, http.StatusConflict, reason, message,
		[]any{map[string]any{"reason": reason, "message": message}})
}

const (
	scaleSettling = "fake-scale-settling"
	// Opt-in: the default shape is v1.3's, which the drift check compares the fake with.
	apiV14           = "fake-api-v1.4"
	scaleUnconfirmed = "fake-scale-unconfirmed"
	scaleOverQuota   = "fake-scale-over-quota"
	poolShort        = "fake-pool-short"
	scaleRefuses     = "fake-scale-refuses-"
	createsForever   = "fake-creates-forever"
	deletesSlowly    = "fake-deletes-slowly"
	createsSlowly    = "fake-creates-slowly"
	teardownFails    = "fake-teardown-fails"
	createFails      = "fake-create-fails"
	createFailsFired = "fake-create-fails-fired"
	watchdogFails    = "fake-watchdog-fails"
)

// More than an import and a plan's refreshes, fewer than an apply's provisional-failure wait.
const watchdogReads = 6

// More than a plan step's refreshes, few enough that a destroy's wait isn't noticed.
const slowTeardownReads = 8

// About 3s at the acceptance suite's 100ms poll, which outlasts a 1s timeout.
const slowReads = 30

const scaleRefusalsBeforeAdmit = 2

var refusedReason = regexp.MustCompile(regexp.QuoteMeta(scaleRefuses) + `([A-Z_]+)`)

func (g *instanceGroup) run() {
	g.execution = fmt.Sprintf("%s-op-%d", g.id, executions.Add(1))
}

var executions atomic.Int64

func (g *instanceGroup) provision() {
	if g.held == nil {
		g.held = map[string]int32{}
	}
	for _, id := range g.provisioning {
		if _, reserved := g.held[id]; !reserved && g.pools[id] == 0 {
			continue
		}
		held := g.pools[id]
		if nameCarries(g.displayName, poolShort) && held > 0 {
			held--
		}
		g.held[id] = held
	}
	g.provisioning = nil
}

func (s *state) scaleInstanceGroup(w http.ResponseWriter, r *http.Request) {
	region, project, id := r.PathValue("region"), r.PathValue("project"), r.PathValue("id")

	var body struct {
		NodePools []struct {
			NodePool string `json:"nodePool"`
			Size     int32  `json:"size"`
		} `json:"nodePools"`
	}
	if !decode(w, r, &body) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	g, _, ok := instanceGroupKind.find(w, r, s.in(r))
	if !ok {
		return
	}
	if g.state != "active" {
		scaleConflict(w, g.displayName, "CONFLICT_IN_USE",
			fmt.Sprintf("conflict: instance group %q is in state %s; scale requires the settled active state",
				id, g.state))
		return
	}
	if nameCarries(g.displayName, scaleUnconfirmed) && g.refusals < scaleRefusalsBeforeAdmit {
		g.refusals++
		message := fmt.Sprintf("instance group %q pool has an unconfirmed size and cannot be scaled right now", id)
		errorEnvelope(w, http.StatusServiceUnavailable, "", message,
			[]any{map[string]any{"reason": "UNAVAILABLE", "message": message}})
		return
	}
	if m := refusedReason.FindStringSubmatch(stringOr(g.displayName)); m != nil {
		message := "node pool cannot be scaled: " + m[1]
		errorEnvelope(w, http.StatusConflict, "", message,
			[]any{map[string]any{"reason": m[1], "message": message}})
		return
	}

	corrections, grows := map[string]int32{}, map[string]int32{}
	var increase int32
	for _, want := range body.NodePools {
		desired, known := g.pools[want.NodePool]
		if !known {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", fmt.Sprintf("no node pool %s on this group", want.NodePool))
			return
		}
		held := g.held[want.NodePool]
		switch {
		case desired != held && want.Size == held:
			corrections[want.NodePool] = held
		case desired != held:
			message := fmt.Sprintf("node pool %q asks for %d hosts but its reservation holds %d; "+
				"send size %d to record what it holds, then scale from there", want.NodePool, desired, held, held)
			errorEnvelope(w, http.StatusConflict, "", message,
				[]any{map[string]any{"reason": "POOL_COUNT_MISMATCH", "message": message}})
			return
		case held == 0 && want.Size > 0:
			message := fmt.Sprintf("node pool %q holds no hosts and cannot be scaled", want.NodePool)
			errorEnvelope(w, http.StatusConflict, "", message,
				[]any{map[string]any{"reason": "POOL_EMPTY", "message": message}})
			return
		case want.Size <= held:
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
				fmt.Sprintf("pool %s is at %d; a scale must exceed the settled count", want.NodePool, held))
			return
		default:
			grows[want.NodePool] = want.Size
			increase += want.Size - held
		}
	}
	if len(corrections) > 0 && len(grows) > 0 {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"a desired-size correction cannot be combined with a scale of another pool")
		return
	}
	if len(corrections) > 0 {
		for pool, size := range corrections {
			g.pools[pool] = size
		}
		writeJSON(w, http.StatusOK, s.groupBody(region, g))
		return
	}

	if nameCarries(g.displayName, scaleOverQuota) {
		var used int32
		for _, size := range g.held {
			used += size
		}
		const admissible = 1
		summary := fmt.Sprintf("node_count: requested %d, %d admissible (project limit binding)", increase, admissible)
		errorEnvelope(w, http.StatusConflict, "QUOTA_EXCEEDED",
			"conflict: instance group scale would exceed the quota: "+summary,
			[]any{map[string]any{
				"reason":  "QUOTA_EXCEEDED",
				"message": summary,
				"metadata": map[string]any{
					"dimension":    "node_count",
					"requested":    increase,
					"admissible":   admissible,
					"bindingScope": "project",
					"scopes": []any{map[string]any{
						"scope": "project", "targetId": project,
						"limit": used + admissible, "used": used, "headroom": admissible,
					}},
				},
			}})
		return
	}
	if nameCarries(g.displayName, scaleSettling) && g.refusals < scaleRefusalsBeforeAdmit {
		g.refusals++
		scaleConflict(w, g.displayName, "CONFLICT_STATE",
			"conflict: a previous size change on this resource is still settling; retry shortly")
		return
	}

	for _, pool := range sortedMapKeys(grows) {
		g.pools[pool] = grows[pool]
		g.provisioning = append(g.provisioning, pool)
	}
	g.progressed = true
	g.run()
	g.state = "updating"
	g.reads = 0
	g.refusals = 0
	writeJSON(w, http.StatusOK, s.groupBody(region, g))
}

func stringOr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (s *state) deleteInstanceGroup(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)

	g, where, ok := instanceGroupKind.find(w, r, o)
	if !ok {
		return
	}
	id := g.id
	switch g.state {
	case "updating", "deleting":
		recordedConflict(w, fmt.Sprintf(
			"conflict: instance group %q is in state %s; delete requires terminal state (active or failed)", id, g.state),
			"CONFLICT_IN_USE")
		return
	case "creating":
		g.cancelled, g.reads = true, 0
	default:
		instanceGroupKind.tearDown(o, where, g)
		g.released = true
		g.run()
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *instanceGroup) poolUID(where scope, pool string) string {
	return uidFor(where, "instance-group-node-pool", g.uid+"/"+pool)
}

func (s *state) groupBody(region string, g *instanceGroup) map[string]any {
	pools := make([]any, 0, len(g.pools))
	for _, id := range sortedMapKeys(g.pools) {
		pools = append(pools, groupPoolBody(region, g, id))
	}
	body := map[string]any{
		"id":             g.id,
		"clusterType":    g.clusterType,
		"nodePools":      pools,
		"state":          g.state,
		"securityGroups": []any{},
		"selfLink":       projectPath(region, g.project) + "/compute/instance-groups/" + g.id,
		"uid":            g.uid,
		"createdAt":      fixedTime,
		"updatedAt":      fixedTime,
		"serialConsole": map[string]bool{
			"generated":              false,
			"nicoKeyGroupRegistered": false,
			"nicoKeyRegistered":      false,
		},
	}
	groupProgress(body, g)
	setPresent(body, "displayName", g.displayName)
	setPresent(body, "description", g.description)
	body["sshAccess"] = readSSHAccess(g.sshAccess, g.released)
	return body
}

func groupPoolBody(region string, g *instanceGroup, id string) map[string]any {
	pool := map[string]any{
		"nodePool": id, "desiredCount": g.pools[id],
		"id":          g.poolUID(scope{region, g.project}, id),
		"machineType": regionPath(region) + "/compute/machine-types/fake-" + id,
	}
	if held, ok := g.held[id]; ok {
		pool["readyCount"], pool["notReadyCount"] = held, 0
		if id == g.kept && g.state == "failed" {
			pool["readyCount"], pool["notReadyCount"] = 0, held
		}
	}
	if g.rollback != "" && slices.Contains(g.unfired, id) {
		pool["reservationPhase"] = g.rollback
	}
	return pool
}

func groupProgress(body map[string]any, g *instanceGroup) {
	if g.progressed && g.reads > 0 && (g.state == "creating" || g.state == "updating") {
		body["progressUpdatedAt"] = fixedTime
	}
	switch {
	case g.state == "failed" && g.kept != "":
		message := g.keptReason()
		body["stateMessage"], body["statusReason"], body["stateReason"] = message, message, "INTERNAL"
	case g.state == "failed" && g.createFailed:
		const message = "the operation could not be completed: not enough capacity is available"
		body["stateMessage"], body["statusReason"], body["stateReason"] = message, message, "INSUFFICIENT_CAPACITY"
	case g.state == "creating" && g.rollback != "" && len(g.unfired) > 0:
		body["stateMessage"], body["statusReason"] = rollbackInFlight, rollbackInFlight
	}
	if g.state != "active" && g.execution != "" {
		body["executionId"] = g.execution
	}
}

func readSSHAccess(users []sshUser, released bool) []sshUser {
	out := []sshUser{}
	if !released {
		out = append(out, users...)
	}
	slices.SortFunc(out, func(a, b sshUser) int { return strings.Compare(a.Username, b.Username) })
	return out
}

type sshUser struct {
	Username                string   `json:"username"`
	SSHPublicKeys           []string `json:"sshPublicKeys,omitempty"`
	SSHPublicKeyCredentials []string `json:"sshPublicKeyCredentials,omitempty"`
	Sudo                    *string  `json:"sudo,omitempty"`
	DisplayName             *string  `json:"displayName,omitempty"`
}

func (o *objects) keysAsCredentials(users []sshUser) []sshUser {
	out := slices.Clone(users)
	for i := range out {
		refs := slices.Clone(out[i].SSHPublicKeyCredentials)
		for _, k := range out[i].SSHPublicKeys {
			ref := credentialRef(o.scope, strings.TrimSpace(k))
			o.registerSSHKey(ref, strings.TrimSpace(k))
			refs = append(refs, ref)
		}
		out[i].SSHPublicKeys, out[i].SSHPublicKeyCredentials = nil, refs
	}
	return out
}

func credentialRef(sc scope, key string) string {
	const crockford = "0123456789abcdefghjkmnpqrstvwxyz"
	sum := sha256.Sum256([]byte(key))
	id := make([]byte, 26)
	for i := range id {
		id[i] = crockford[sum[i]%32]
	}
	return projectPath(sc.region, sc.project) + "/credentials/mcred-" + string(id)
}

var sshUsernamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

func invalidSSHAccess(users []sshUser) string {
	for i, u := range users {
		if !sshUsernamePattern.MatchString(u.Username) {
			return fmt.Sprintf("sshAccess[%d].username %q does not match %s", i, u.Username, sshUsernamePattern)
		}
		keys, refs := len(u.SSHPublicKeys), len(u.SSHPublicKeyCredentials)
		if keys == 0 && refs == 0 {
			return fmt.Sprintf("sshAccess[%d] has no sshPublicKeys and no sshPublicKeyCredentials, want one or the other", i)
		}
		if keys > 32 || refs > 32 {
			return fmt.Sprintf("sshAccess[%d] has %d keys and %d credential references, want at most 32 of each", i, keys, refs)
		}
	}
	return ""
}

// A missing project or organization is the gateway's 403, not a 404: no service is asked.
func (s *state) gateway(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if scopedToProject(w, r) {
			return
		}
		s.mu.Lock()
		known, locked := true, ""
		switch org, project := r.PathValue("orgId"), r.PathValue("project"); {
		case org != "":
			known = s.organizations[org]
		case project != "":
			var p *fakeProject
			p, known = projectKind.rows(s.global())[at{id: project}]
			if known {
				locked = p.region
			}
		}
		s.mu.Unlock()
		if !known {
			writeBody(w, http.StatusForbidden, errorBody{Error: errorFields{
				Code: http.StatusForbidden, Message: "forbidden", RequestID: fakeRequestID,
			}})
			return
		}
		if region := r.PathValue("region"); locked != "" && region != "" && region != locked {
			apiError(w, http.StatusConflict, "PROJECT_REGION_MISMATCH",
				fmt.Sprintf("project %q is not in region %q", r.PathValue("project"), region))
			return
		}
		next(w, r)
	}
}

func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "cannot decode the request body: "+err.Error())
		return false
	}
	return true
}

func notFound(w http.ResponseWriter, _ *http.Request) {
	gatewayNoRoute(w)
}

// The gateway's bare shape, not the contract's envelope, so the provider never reads it as gone.
func gatewayNoRoute(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]any{
		"message":    "no Route matched with those values",
		"request_id": "fake-request-id",
	})
}

const fakeRequestID = "fake-request-id"

func apiError(w http.ResponseWriter, status int, reason, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":      status,
			"message":   message,
			"reason":    reason,
			"requestId": fakeRequestID,
		},
	})
}

func errorEnvelope(w http.ResponseWriter, status int, reason, message string, details []any) {
	body := map[string]any{"code": status, "message": message, "requestId": fakeRequestID}
	setNonEmpty(body, "reason", reason)
	if details != nil {
		body["details"] = details
	}
	writeJSON(w, status, map[string]any{"error": body})
}

func writeJSON(w http.ResponseWriter, status int, body map[string]any) {
	writeBody(w, status, body)
}

func writeBody(w http.ResponseWriter, status int, body any) {
	w.Header().Set(contentType, "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Printf("fakeapi: write response: %v", err)
	}
}

func setPresent[T any](body map[string]any, key string, value *T) {
	if value != nil {
		body[key] = *value
	}
}

func setNonEmpty(body map[string]any, key, value string) {
	if value != "" {
		body[key] = value
	}
}

func patchString(current, sent *string) *string {
	switch {
	case sent == nil:
		return current
	case *sent == "":
		return nil
	default:
		return sent
	}
}

func (o *objects) newUID(kind, id string) string {
	key := kind + "/" + id
	n := o.made[key]
	o.made[key] = n + 1
	if n == 0 {
		return uidFor(o.scope, kind, id)
	}
	return uidFor(o.scope, kind, fmt.Sprintf("%s#%d", id, n))
}

func uidFor(sc scope, kind, id string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(sc.region + "/" + sc.project + "/" + kind + "/" + id))
	return fmt.Sprintf("00000000-0000-4000-8000-%012x", h.Sum64()&0xffffffffffff)
}
