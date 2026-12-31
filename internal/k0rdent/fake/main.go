// Package fake implements the platform API used by the provider and SDK tests.
package fake

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"maps"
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

	endpointLate           = "fake-endpoint-late"
	standaloneControlPlane = "fake-standalone-control-plane"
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
	withCaller := flag.Bool("exit-with-stdin", false, "exit when stdin closes, following the launcher pipe convention")
	reservedTypes := flag.String("reserved-cluster-types", "", "comma-separated cluster types with simulated host reservations")
	kindCatalog := flag.Bool("kind-catalog", false, "seed GPU training without a network operator profile, like the local kind cluster types")
	emptyShareTypes := flag.Bool("empty-share-types", false, "start with no storage share types")
	kindStorageExports := flag.Bool("kind-storage-exports", false, "publish the single preferred mount target of the kind mock storage backend")
	validateContract := flag.Bool("validate-contract", false, "validate SDK requests against the pinned OpenAPI contract")
	vpcWaitTestTypes := flag.Bool("test-vpc-wait-types", false, "add the instance-group VPC-wait test cluster types")
	workloadNodes := flag.Bool("workload-nodes", false, "serve simulated Kubernetes Nodes for the hardware rehearsal")
	flag.Parse()
	middleware, contractErr := commandMiddleware(*validateContract)
	if contractErr != nil {
		log.Fatalf("fakeapi: load the request contract: %v", contractErr)
	}
	if *withCaller {
		go exitWhenStdinCloses()
	}

	if err := validateCommandInputs(*addr, *secretsFile); err != nil {
		log.Fatalf("fakeapi: %v", err)
	}
	secrets, err := newRunSecrets()
	if err != nil {
		log.Fatalf("fakeapi: %v", err)
	}
	s, err := newCommandState(commandCatalog{
		kind: *kindCatalog, hardware: *workloadNodes, withoutStorage: *emptyShareTypes,
		vpcWait: *vpcWaitTestTypes, reservations: *reservedTypes,
	})
	if err != nil {
		log.Fatal(err)
	}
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

	s.kindStorageExports = *kindStorageExports
	s.serveFake(ln, tcpAddr, secrets, *latency, middleware...)
}

func (s *state) serveFake(ln net.Listener, addr *net.TCPAddr, secrets runSecrets, latency time.Duration, middleware ...func(http.Handler) http.Handler) {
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
	s.legacyTimeoutEventStage = true
	handler := delayed(latency, newHandler(s, secrets, strconv.Itoa(addr.Port), shutdown, middleware...))
	srv = &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}

	// The harness reads this line for the URL. No fsync: it fails with EINVAL on a pipe.
	fmt.Printf("http://%s\n", ln.Addr().String())

	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("fakeapi: serve: %v", err)
	}
}

func exitWhenStdinCloses() {
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		log.Printf("fakeapi: reading stdin: %v", err)
	} else {
		log.Print("fakeapi: stdin closed, exiting")
	}
	os.Exit(0)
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
	mux.HandleFunc("GET /_harness/orphans", secrets.owner(s.orphanInventory()))
	mux.HandleFunc("POST /_harness/webhooks/{id}/disable", secrets.owner(s.disableWebhook))
	mux.HandleFunc("POST /_harness/regions/{region}/projects/{project}/credentials/{id}/{action}", secrets.owner(s.sshKeyHarness))
	mux.HandleFunc("POST /_harness/regions/{region}/projects/{project}/clusters/{id}/endpoint/{action}", secrets.owner(s.clusterEndpointHarness))
	mux.HandleFunc("POST /_harness/regions/{region}/projects/{project}/file-stores/{id}/absolute-self-link", secrets.owner(s.fileStoreAbsoluteLinkHarness))
	mux.HandleFunc("POST /_harness/regions/{region}/projects/{project}/file-stores/{id}/usage/{gib}", secrets.owner(s.fileStoreUsageHarness))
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
	mux.HandleFunc("POST /v1/regions/{region}/compute/cluster-types", authorized(s.createClusterType))
	mux.HandleFunc("GET /v1/regions/{region}/compute/cluster-types", authorized(s.listClusterTypes))
	mux.HandleFunc("GET /v1/regions/{region}/compute/cluster-types/{id}", authorized(s.getClusterType))
	mux.HandleFunc("POST /v1/regions/{region}/compute/cluster-types/{id}/versions", authorized(s.addClusterTypeVersion))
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
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/compute/instance-groups/{id}/deprovision", authorized(s.deprovisionInstances))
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
	mux.HandleFunc("POST /v1/regions/{region}/projects/{project}/storage/file-stores/{id}/confirm-removal", authorized(s.confirmFileStoreRemoval))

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
	reservations   map[string]string
	poolSlots      map[string]poolAllocation
	poolMetadata   map[string]fakePoolMetadata
	markedMachines map[string]bool // set only by unit tests
	id             string
	uid            string
	createdAt      string // when its create started
	project        string
	ct             fakeClusterType
	version        fakeVersion // the bound version
	upgradeTo      *fakeVersion
	clusterType    string // as resolved by the fake, not as sent
	standalone     bool
	displayName    *string
	description    *string
	tags           map[string]string
	tagsSent       bool // whether the create or update carried a `tags` key at all
	securityGroups []string
	render         fabricRender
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

	// In-flight `nodePools` changes, by pool: each sent field replaces the pool's set when it settles.
	metadataTargets map[string]poolMetadataSent

	replacementIncomplete   bool
	legacyTimeoutEventStage bool

	nodeTaintEdits map[string]nodeTaintEdit
	peeringProbe   string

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
	revision     int64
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
	stateReason  string
	stateMessage string
	reads        int
	refusals     int  // scales refused by a transient marker since the last admitted one
	cancelled    bool // deleted while creating
	released     bool // a delete started, so the SSH users are gone
	teardownLost bool // a teardownFails group has already failed its one teardown

	rollback string
	kept     string
	unfired  []string

	poolSlots      map[string]poolAllocation
	hosts          map[string]string // state by instance id, for the hosts that run nothing
	leaving        []fakeInstance    // hosts the release in flight hands back
	recheckMembers bool              // the settled group's row is written once more
}

type state struct {
	mu        sync.Mutex
	catalogMu sync.RWMutex
	catalog   []fakeClusterType
	scopes    map[scope]*objects
	seq       int
	subnetSeq int

	lockLost map[string]bool

	organizations map[string]bool

	clusterAPI       *clusterAPI
	workloadNodes    bool
	credentialMarker string

	shareTypes              []fakeShareType
	kindStorageExports      bool
	legacyTimeoutEventStage bool
	emptyOwnedVPCLists      int
}

type scope struct{ region, project string }

type objects struct {
	scope            scope
	sshKeys          map[string]*fakeSSHKey // by credential id: see ssh_key_credentials.go
	clusters         table[*cluster]
	groups           table[*instanceGroup]
	networks         table[*fakeNetwork]
	subnets          table[*fakeSubnet] // under their network
	vpcs             table[*fakeVPC]
	groupsSec        table[*fakeSecurityGroup]
	peerings         table[*fakePeering] // under their VPC
	fileStores       table[*fakeFileStore]
	forcedFileStores map[string]fileStoreTombstone // keyed by UID
	released         []fakeInstance
	power            map[string]powered
	made             map[string]int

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
		catalog:          cloneCatalog(catalogFixture),
		shareTypes:       shareTypeFixture,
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
	labels      map[string]string
	taints      []fakeTaint
	// nico marks hosts that are provisioned with host-login SSH access.
	nico bool
}

type fakeTaint struct {
	Key    string  `json:"key"`
	Value  *string `json:"value,omitempty"`
	Effect string  `json:"effect"`
}

type fakePoolMetadata struct {
	labels map[string]string
	taints []fakeTaint
}

func poolMetadataAt(pool fakePool, version fakeVersion) fakePoolMetadata {
	if metadata, ok := version.poolMetadata[pool.id]; ok {
		return metadata
	}
	return fakePoolMetadata{labels: pool.labels, taints: pool.taints}
}

func setPoolMetadata(out map[string]any, pool fakePool, version fakeVersion) {
	writePoolMetadata(out, poolMetadataAt(pool, version))
}

func writePoolMetadata(out map[string]any, pool fakePoolMetadata) {
	if len(pool.labels) > 0 {
		labels := make(map[string]any, len(pool.labels))
		for key, value := range pool.labels {
			labels[key] = value
		}
		out["labels"] = labels
	}
	if len(pool.taints) > 0 {
		out["taints"] = taintBodies(pool.taints)
	}
}

// taintBodies is taints as the contract answers them, sorted by key and effect.
func taintBodies(taints []fakeTaint) []any {
	out := make([]any, 0, len(taints))
	ordered := slices.Clone(taints)
	slices.SortFunc(ordered, compareTaints)
	for _, taint := range ordered {
		entry := map[string]any{"key": taint.Key, "effect": taint.Effect}
		if taint.Value != nil {
			entry["value"] = *taint.Value
		}
		out = append(out, entry)
	}
	return out
}

func (p fakePool) at(v int32) bool { return p.since == 0 || v >= p.since }

type fakeClusterType struct {
	reservesPools      bool
	id                 string
	displayName        string
	description        string
	status             string
	version            int32
	pools              []fakePool
	versions           []fakeVersion
	noGroupInterface   bool
	versionReadFails   bool
	kindMockStandalone bool
	// ownControlPlane means the cluster type supplies its own control plane pool,
	// so the platform doesn't host the control plane.
	ownControlPlane bool
}

func (ct fakeClusterType) updatedAt(version fakeVersion) string {
	if len(ct.versions) == 0 {
		return version.createdAt
	}
	return ct.versions[len(ct.versions)-1].createdAt
}

type fakeVersion struct {
	versionID              string
	version                int32
	displayName            string
	description            string
	status                 string
	createdAt              string
	k0sVersion             string
	networkOperatorProfile string
	poolMin, poolMax       map[string]int32
	poolMetadata           map[string]fakePoolMetadata
	upgradeFails           bool
	bmaasOnly              bool
	vpcs                   []string

	clusterTemplateName, clusterTemplateVersion string
}

func i32(v int32) *int32 { return &v }

var catalogFixture = []fakeClusterType{
	{
		id:          "gpu-training",
		displayName: "GPU training",
		description: "Two node pools: a control plane and a scalable GPU worker pool.",
		status:      "available",
		version:     3,
		pools: []fakePool{
			controlPlanePool(),
			{
				id: gpuWorkersPoolID, role: "worker", displayName: "GPU workers", def: i32(2), min: i32(0), max: i32(16),
				labels: map[string]string{"accelerator": "gpu", "node.kubernetes.io/gpu": "true"},
				taints: []fakeTaint{
					{Key: "accelerator", Effect: "NoExecute"},
					{Key: "gpu", Value: ptr("reserved"), Effect: "NoSchedule"},
				},
			},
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
				networkOperatorProfile: "fabric-v2",
				displayName:            "GPU training v2", description: "Adds the control-plane pool.",
				status: "available", createdAt: "2026-04-18T09:00:00Z", k0sVersion: k0s135,
			},
			{
				versionID: "33333333-3333-3333-3333-333333333333", version: 3,
				networkOperatorProfile: "fabric-v3",
				displayName:            "GPU training v3", description: "Wider GPU worker bounds, same Kubernetes.",
				status: "available", createdAt: "2026-08-02T09:00:00Z", k0sVersion: k0s135,
			},
			{
				versionID: "44444444-4444-4444-4444-444444444444", version: 4,
				displayName: "GPU training v4", description: "Not published yet.",
				status: "draft", createdAt: "2026-09-15T09:00:00Z", k0sVersion: k0s136,
			},
		},
	},
	singleWorkerType(fakeClusterType{
		id:               "cpu-general",
		displayName:      "CPU general purpose",
		description:      "A single worker pool, for the case where no pool is created implicitly.",
		status:           "available",
		noGroupInterface: true,
	}, fakeVersion{
		versionID:   "55555555-5555-5555-5555-555555555555",
		displayName: "CPU general v1", description: "The only version.",
		status: "available", createdAt: "2026-02-11T09:00:00Z", k0sVersion: k0s134,
	}),
	singleWorkerType(fakeClusterType{
		id:          "gpu-single",
		displayName: "GPU single pool",
		description: "A single worker pool that takes security groups.",
		status:      "available",
	}, fakeVersion{
		versionID:   "66666666-6666-6666-6666-666666666666",
		displayName: "GPU single pool v1", description: "The only version.",
		status: "available", createdAt: "2026-02-11T09:00:00Z", k0sVersion: k0s134,
	}),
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
		fakeVersion{},
		fakeVersion{poolMetadata: map[string]fakePoolMetadata{
			"workers": {
				labels: map[string]string{"accelerator": "gpu"},
				taints: []fakeTaint{{Key: "gpu", Effect: "PreferNoSchedule"}},
			},
		}},
		fakeVersion{poolMax: map[string]int32{"workers": 1}, poolMetadata: map[string]fakePoolMetadata{
			"workers": {
				labels: map[string]string{"accelerator": "gpu", "workload": "training"},
				taints: []fakeTaint{{Key: "gpu", Effect: "NoSchedule"}},
			},
		}},
		fakeVersion{bmaasOnly: true}, fakeVersion{}),
	poolGrowType(),
	poolGrowSkipType(),
	singleWorkerType(fakeClusterType{
		id:          "gpu-preview",
		displayName: "GPU preview",
		description: "Only a draft so far.",
		status:      "draft",
	}, fakeVersion{
		versionID:   "ffffffff-0000-4000-8000-000000000001",
		displayName: "GPU preview v1", status: "draft",
		createdAt: "2026-10-01T09:00:00Z", k0sVersion: k0s136,
	}),
	{
		id:          "mixed-cpu-gpu",
		displayName: "Mixed CPU and GPU",
		description: "A CPU pool that can't be empty, and a GPU pool that starts empty and grows later.",
		status:      "available",
		version:     1,
		pools: []fakePool{
			controlPlanePool(),
			{id: "cpu-workers", role: "worker", displayName: "CPU workers", def: i32(1), min: i32(1), max: i32(4)},
			{id: gpuWorkersPoolID, role: "worker", displayName: "GPU workers", def: i32(0), min: i32(0), max: i32(8)},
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
	singleWorkerType(fakeClusterType{
		id:          "bare-metal-no-vpc",
		displayName: "Bare metal without a VPC",
		description: "A single worker pool and an empty network schema.",
		status:      "available",
	}, fakeVersion{
		versionID:   "acacacac-0000-4000-8000-000000000001",
		displayName: "Bare metal without a VPC v1", status: "available",
		createdAt: "2026-11-02T09:00:00Z", bmaasOnly: true, vpcs: []string{},
	}),
	singleWorkerType(fakeClusterType{
		id:               "bare-metal-unreadable-vpc",
		displayName:      "Bare metal with an unreadable type version",
		description:      "A type whose version read fails after create.",
		status:           "available",
		versionReadFails: true,
	}, fakeVersion{
		versionID:   "adadadad-0000-4000-8000-000000000001",
		displayName: "Bare metal with an unreadable type version v1", status: "available",
		createdAt: "2026-11-03T09:00:00Z", bmaasOnly: true, vpcs: []string{"fabric"},
	}),
	{
		id: "bare-metal-nico", displayName: "Bare metal that needs SSH access",
		description: "Its machine type is provisioned with host-login SSH access.",
		status:      "available", version: 1,
		pools: []fakePool{
			{id: "workers", role: "worker", displayName: "Workers", def: i32(1), min: i32(1), max: i32(8), nico: true},
		},
		versions: []fakeVersion{{
			versionID: "aeadaead-0000-4000-8000-000000000001", version: 1,
			displayName: "Bare metal that needs SSH access v1", status: "available",
			createdAt: "2026-12-22T09:00:00Z", bmaasOnly: true, vpcs: []string{},
		}},
	},
}

func singleWorkerType(ct fakeClusterType, version fakeVersion) fakeClusterType {
	version.version = 1
	ct.version = version.version
	ct.versions = []fakeVersion{version}
	ct.pools = []fakePool{
		{id: "workers", role: "worker", displayName: "Workers", def: i32(1), min: i32(1), max: i32(8)},
	}
	return ct
}

func poolGrowType() fakeClusterType {
	ct := boundsType("gpu-poolgrow", "eeeeeeee",
		"The second version brings a one-node system pool; the third gives that pool a label.",
		fakeVersion{}, fakeVersion{},
		fakeVersion{poolMetadata: map[string]fakePoolMetadata{"system": {labels: map[string]string{"role": "v3"}}}})
	ct.pools = append(ct.pools,
		fakePool{id: "system", role: "worker", displayName: "System", def: i32(1), min: i32(1), max: i32(1), since: 2})
	return ct
}

// poolGrowSkipType is gpu-poolgrow with its second version deprecated, so an
// upgrade from the first to the third skips it and the `system` pool first
// appears at the third, labelled `role = "v3"`.
func poolGrowSkipType() fakeClusterType {
	ct := poolGrowType()
	ct.id, ct.displayName = "gpu-poolgrow-skip", "gpu-poolgrow-skip"
	ct.description = "gpu-poolgrow with the second version deprecated, so the system pool first appears at the third."
	for i := range ct.versions {
		ct.versions[i].versionID = strings.Replace(ct.versions[i].versionID, "eeeeeeee", "aeaeaeae", 1)
		ct.versions[i].displayName = fmt.Sprintf("%s v%d", ct.id, ct.versions[i].version)
	}
	ct.versions[1].status = "deprecated"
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

func cloneCatalog(seed []fakeClusterType) []fakeClusterType {
	catalog := slices.Clone(seed)
	for i, ct := range seed {
		catalog[i].pools = slices.Clone(ct.pools)
		for j, pool := range ct.pools {
			catalog[i].pools[j].labels = maps.Clone(pool.labels)
			catalog[i].pools[j].taints = slices.Clone(pool.taints)
		}
		catalog[i].versions = slices.Clone(ct.versions)
		for j, version := range ct.versions {
			catalog[i].versions[j].poolMin = maps.Clone(version.poolMin)
			catalog[i].versions[j].poolMax = maps.Clone(version.poolMax)
			metadata := maps.Clone(version.poolMetadata)
			for pool, config := range metadata {
				metadata[pool] = fakePoolMetadata{labels: maps.Clone(config.labels), taints: slices.Clone(config.taints)}
			}
			catalog[i].versions[j].poolMetadata = metadata
			catalog[i].versions[j].vpcs = slices.Clone(version.vpcs)
		}
	}
	return catalog
}

func (s *state) findInCatalog(id string) (fakeClusterType, bool) {
	ct, _, found := s.findCatalogEntry(id)
	return ct, found
}

func (s *state) findCatalogEntry(id string) (fakeClusterType, int, bool) {
	for i, ct := range s.catalog {
		if ct.id == id {
			return ct, i, true
		}
	}
	return fakeClusterType{}, 0, false
}

func (s *state) findClusterType(id string) (fakeClusterType, bool) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	return s.findInCatalog(id)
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

// fakeMachineTypePath names the machine type that the fake gives a node pool.
func fakeMachineTypePath(region, pool string) string {
	return regionPath(region) + "/compute/machine-types/fake-" + pool
}

func projectPath(region, project string) string { return regionPath(region) + "/projects/" + project }

func clusterPath(region, project, id string) string {
	return projectPath(region, project) + "/compute/clusters/" + id
}

func (s *state) resolveClusterTypeRef(region, ref string) (string, fakeClusterType, fakeVersion, bool) {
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
	ct, found := s.findClusterType(slug)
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
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	include, ok := readIncludeUnavailable(w, r)
	if !ok {
		return
	}
	include = include || r.URL.Query().Get("includeDeprecated") == "true"
	items := make([]any, 0, len(s.catalog))
	for _, ct := range s.catalog {
		head, ok := reportedVersion(ct, include)
		if !ok {
			continue
		}
		item := clusterTypeFields(region, ct, head)
		item["status"], item["version"] = head.status, head.version
		if head.version != ct.version {
			item["displayName"], item["description"] = head.displayName, head.description
		}
		item["selfLink"], item["createdAt"] = clusterTypePath(region, ct.id), ct.versions[0].createdAt
		items = append(items, item)
	}
	clusterTypeList.serve(w, r, items)
}

func readIncludeUnavailable(w http.ResponseWriter, r *http.Request) (bool, bool) {
	q := r.URL.Query()
	if !q.Has("includeUnavailable") {
		return false, true
	}
	include, err := strconv.ParseBool(strings.TrimSpace(q.Get("includeUnavailable")))
	if err != nil {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "includeUnavailable must be a boolean")
	}
	return include, err == nil
}

func (s *state) getClusterType(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")
	includeUnavailable, ok := readIncludeUnavailable(w, r)
	if !ok {
		return
	}
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	ct, ok := s.findInCatalog(r.PathValue("id"))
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
	var available fakeVersion
	for _, v := range ct.versions {
		if v.status == "available" && v.version > available.version {
			available = v
		}
	}
	if available.version > 0 {
		return available, true
	}
	if includeUnavailable {
		newest := newestCatalogVersion(ct)
		return newest, newest.version > 0
	}
	return fakeVersion{}, false
}

func (s *state) listClusterTypeVersions(w http.ResponseWriter, r *http.Request) {
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	ct, ok := s.findInCatalog(r.PathValue("id"))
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
	s.catalogMu.RLock()
	defer s.catalogMu.RUnlock()
	ct, ok := s.findInCatalog(r.PathValue("id"))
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
	if v, ok := findVersion(ct, id); ok {
		writeJSON(w, http.StatusOK, clusterTypeJSON(region, ct, v))
		return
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

func clusterTypeFields(region string, ct fakeClusterType, version fakeVersion) map[string]any {
	return map[string]any{
		"id":          ct.id,
		"uid":         uidFor(scope{region: region}, "cluster-type", ct.id),
		"displayName": ct.displayName,
		"description": ct.description,
		"versionId":   version.versionID,
		"updatedAt":   ct.updatedAt(version),
	}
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
			"machineType":       fakeMachineTypePath(region, p.id),
			"networkAttachment": map[string]any{},
			"versionIntroduced": max(1, p.since),
		}
		setPoolMetadata(pool, p, version)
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

	out := clusterTypeFields(region, ct, version)
	out["status"], out["version"] = version.status, version.version
	out["selfLink"], out["createdAt"] = versionRef(region, ct, version), version.createdAt
	out["nodePools"] = pools
	out["networkSchema"] = map[string]any{"vpcs": vpcs, "networks": networks}
	if !version.bmaasOnly {
		k8s := clusterTypeKubernetes(version.k0sVersion, topology, replicas)
		setNonEmpty(k8s, "networkOperatorProfile", version.networkOperatorProfile)
		setNonEmpty(k8s, "clusterTemplateName", version.clusterTemplateName)
		setNonEmpty(k8s, "clusterTemplateVersion", version.clusterTemplateVersion)
		out["k8s"] = k8s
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

func (s *state) boundVersion(ref string) (fakeClusterType, fakeVersion, bool) {
	rest := ref[strings.Index(ref, "/cluster-types/")+len("/cluster-types/"):]
	slug, pin, _ := strings.Cut(rest, versionsSegment)
	ct, ok := s.findClusterType(slug)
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

func (s *state) admitComputeType(w http.ResponseWriter, region, ref string) (string, fakeClusterType, fakeVersion, bool) {
	if !clusterTypeURIHasForm(ref) {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"validation: clusterType is not a valid ClusterType URI")
		return "", fakeClusterType{}, fakeVersion{}, false
	}
	resolved, ct, version, ok := s.resolveClusterTypeRef(region, ref)
	if !ok {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"clusterType does not resolve to an available cluster type version in this region: "+ref)
	}
	return resolved, ct, version, ok
}

type clusterCreate struct {
	ID             *string            `json:"id"`
	ClusterType    string             `json:"clusterType"`
	DisplayName    *string            `json:"displayName"`
	Description    *string            `json:"description"`
	Tags           *map[string]string `json:"tags"`
	NodePools      json.RawMessage    `json:"nodePools"`
	SecurityGroups *[]string          `json:"securityGroups"`
	Storage        *clusterStorage    `json:"storage"`
	SSHAccess      []sshUser          `json:"sshAccess"`
}

func (s *state) createCluster(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")

	var body clusterCreate
	if !decode(w, r, &body) {
		return
	}
	if !body.valid(w) {
		return
	}
	overrides, ok := decodeCreatePools(w, body.NodePools)
	if !ok {
		return
	}
	resolved, ct, version, ok := s.admitComputeType(w, region, body.ClusterType)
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

	pools, poolMetadata, ok := admitCreatePoolOverrides(w, ct, version, overrides)
	if !ok {
		return
	}
	var groups []string
	if body.SecurityGroups != nil {
		groups = *body.SecurityGroups
		if !o.admitsGroups(w, ct, groups) {
			return
		}
	}
	if nameCarries(body.DisplayName, legacyReservedTaint) {
		addLegacyReservedTaint(poolMetadata)
	}

	c := &cluster{
		id:           id,
		uid:          o.newUID("cluster", id),
		project:      r.PathValue("project"),
		ct:           ct,
		poolMetadata: poolMetadata,
		version:      version,
		clusterType:  resolved,
		standalone:   nameCarries(body.DisplayName, standaloneControlPlane),
		displayName:  body.DisplayName,
		description:  body.Description,
		pools:        pools,
		state:        "creating",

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
	// Only a create has the stages deploying-cluster and bootstrapping-cluster.
	c.start("provisioning the cluster", "reserving-hardware", "deploying-cluster", "bootstrapping-cluster", joiningWorkers)
	c.createdAt = c.op.startedAt
	clusterKind.put(o, "", id, c)
	o.vpcForOwner("cluster", id, c.uid)

	writeJSON(w, http.StatusCreated, s.clusterBody(region, c, false))
}

func admitCreatePoolOverrides(w http.ResponseWriter, ct fakeClusterType, version fakeVersion, overrides []createPoolEntry) (map[string]int, map[string]fakePoolMetadata, bool) {
	versionPools := poolsForVersion(ct, version)
	pools := make(map[string]int, len(versionPools))
	poolMetadata := make(map[string]fakePoolMetadata, len(versionPools))
	roles := make(map[string]string, len(versionPools))
	for _, pool := range versionPools {
		metadata := poolMetadataAt(pool, version)
		poolMetadata[pool.id] = fakePoolMetadata{labels: maps.Clone(metadata.labels), taints: slices.Clone(metadata.taints)}
		roles[pool.id] = pool.role
		pools[pool.id] = 0
		if pool.def != nil {
			pools[pool.id] = int(*pool.def)
		}
	}
	seen := make(map[string]bool, len(overrides))
	for i, override := range overrides {
		if _, known := pools[override.ID]; !known {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
				fmt.Sprintf("no node pool %s on the bound cluster type", override.ID))
			return nil, nil, false
		}
		field := fmt.Sprintf("nodePools[%d]", i)
		// Overrides apply in order, so a repeated pool would let a later entry win.
		if msg := repeatedPool(field, override.ID, seen); msg != "" {
			metadataError(w, msg)
			return nil, nil, false
		}
		if override.NodeCount != nil {
			pools[override.ID] = *override.NodeCount
		}
		// Sent labels or taints replace the source pool's as a whole.
		sent, msg := decodePoolMetadata(field, override.Labels, override.Taints)
		if msg == "" {
			msg = sent.validate(field, roles[override.ID], !version.bmaasOnly)
		}
		if msg != "" {
			metadataError(w, msg)
			return nil, nil, false
		}
		poolMetadata[override.ID] = sent.over(poolMetadata[override.ID])
	}
	for _, id := range sortedMapKeys(poolMetadata) {
		if key := machineReservedSchedulingKey(poolMetadata[id]); key != "" {
			metadataError(w, fmt.Sprintf("node pool %q carries a key %q reserved on its machines", id, key))
			return nil, nil, false
		}
	}
	if msg := outOfBounds(ct, version, pools, false); msg != "" {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", msg)
		return nil, nil, false
	}
	return pools, poolMetadata, true
}

func (body clusterCreate) valid(w http.ResponseWriter) bool {
	if msg := invalidSSHAccess(body.SSHAccess); msg != "" {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", msg)
		return false
	}
	if body.Storage != nil {
		if msg := ceilingRefusal(body.Storage); msg != "" {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "validation: "+msg)
			return false
		}
	}
	if body.ClusterType == "" {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "clusterType is required")
		return false
	}
	return true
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
		if len(c.op.stages) > 0 {
			op["progress"], op["stages"] = c.op.progress()
		}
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
	serveObjects(s, w, r, clusterKind, clusterList, func(o *objects, c *cluster) map[string]any {
		return s.clusterBody(o.scope.region, c, true)
	}, nil)
}

type clusterPatch struct {
	DisplayName    *string            `json:"displayName"`
	Description    *string            `json:"description"`
	Tags           *map[string]string `json:"tags"`
	SecurityGroups *[]string          `json:"securityGroups"`
	Storage        *clusterStorage    `json:"storage"`
	NodePools      json.RawMessage    `json:"nodePools"`
	// Deprecated and ignored, as the contract says.
	KubernetesVersion json.RawMessage `json:"kubernetesVersion"`
}

func (s *state) updateCluster(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")

	var body clusterPatch
	raw, ok := readBody(w, r)
	if !ok || !decodeBytes(w, raw, &body) {
		return
	}
	entries, ok := patchPoolEntries(w, raw)
	if !ok {
		return
	}
	if !body.valid(w) {
		return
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
	if entries != nil {
		s.patchPoolMetadata(w, region, c, *entries)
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

func (body clusterPatch) valid(w http.ResponseWriter) bool {
	if body.SecurityGroups != nil && (body.DisplayName != nil || body.Description != nil || body.Tags != nil) {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"securityGroups cannot be combined with other fields in one PATCH; send it on its own")
		return false
	}
	if body.Storage != nil {
		msg := ceilingRefusal(body.Storage)
		if msg == "" && body.SecurityGroups != nil {
			msg = "storage cannot be combined with securityGroups"
		}
		if msg != "" {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "validation: "+msg)
			return false
		}
	}
	return true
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
	c.render.begin(groups...)
	// The platform maps no stages for a group change.
	c.beginUpdate("applying security groups")
	writeJSON(w, http.StatusAccepted, s.clusterBody(region, c, false))
}

// patchPoolMetadata changes pools' labels and taints: 202 while the change
// runs, 200 with nothing started when every entry equals the pool's set.
func (s *state) patchPoolMetadata(w http.ResponseWriter, region string, c *cluster, entries []poolUpdateEntry) {
	changes, ok := c.admitPoolMetadata(w, entries)
	if !ok {
		return
	}
	if c.released || c.state != "active" {
		errorEnvelope(w, http.StatusConflict, "", fmt.Sprintf("cluster %q is %s; a node pool change needs it active", c.id, c.state), nil)
		return
	}
	if len(changes) == 0 {
		writeJSON(w, http.StatusOK, s.clusterBody(region, c, false))
		return
	}
	c.metadataTargets = changes
	c.beginUpdate("applying node pool labels and taints", "rendering-pool-configuration")
	writeJSON(w, http.StatusAccepted, s.clusterBody(region, c, false))
}

type clusterScalePool struct {
	ID        string          `json:"id"`
	NodeCount int             `json:"nodeCount"`
	Labels    json.RawMessage `json:"labels"`
	Taints    json.RawMessage `json:"taints"`
}

func (s *state) scaleCluster(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")

	var body struct {
		NodePools []clusterScalePool `json:"nodePools"`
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

	wanted, down, ok := c.clusterScaleTargets(w, body.NodePools)
	if !ok {
		return
	}
	if msg := outOfBounds(c.ct, c.version, wanted, down && c.standalone); msg != "" {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", msg)
		return
	}

	c.targets = wanted
	c.beginUpdate("scaling node pools", "reserving-hardware", "provisioning-nodes")

	writeJSON(w, http.StatusOK, s.clusterBody(region, c, false))
}

func (c *cluster) clusterScaleTargets(w http.ResponseWriter, requests []clusterScalePool) (map[string]int, bool, bool) {
	up, down := false, false
	controlPlane := c.controlPlanePoolID()
	wanted := make(map[string]int, len(requests))
	for _, want := range requests {
		current, known := c.pools[want.ID]
		_, duplicate := wanted[want.ID]
		switch {
		case want.Labels != nil || want.Taints != nil:
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "scale changes node counts only")
			return nil, false, false
		case !known:
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", fmt.Sprintf("no node pool %s on this cluster", want.ID))
			return nil, false, false
		case duplicate:
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "duplicate pool "+want.ID)
			return nil, false, false
		case want.ID == controlPlane && !c.admitsControlPlaneScale(current, want.NodeCount, len(requests)):
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "invalid control-plane scale")
			return nil, false, false
		case c.refusesControlPlaneGrowth(controlPlane, want.ID, current, want.NodeCount):
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "this fake scale marker requires a worker pool for growth")
			return nil, false, false
		case want.NodeCount == current:
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
				fmt.Sprintf("pool %s is already at %d; there is nothing to scale", want.ID, current))
			return nil, false, false
		}
		up = up || want.NodeCount > current
		down = down || want.NodeCount < current
		wanted[want.ID] = want.NodeCount
	}
	if up && down {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"a single scale request may not mix increases with decreases")
		return nil, false, false
	}
	return wanted, down, true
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
	if settled, err := c.settleCancel(o); settled {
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
	return false, o.settleClusterRead(c)
}

func (o *objects) settleClusterRead(c *cluster) error {
	if handled, err := c.settleCreateFailure(o); handled {
		return err
	}
	switch {
	case c.state == "updating" && c.targets != nil && c.upgradeTo == nil:
		return c.settleScale(o)
	case c.state == "updating" && c.metadataTargets != nil:
		return c.settlePoolMetadata(o)
	case c.state == "updating" && c.render.failing:
		c.render.failing, c.render.failed = false, true
		c.state = "failed"
		c.stateReason, c.stateMessage = "INTERNAL", "the security group render did not land"
		return c.finish("failed")
	case c.state == "creating" || c.state == "updating":
		return c.complete(o)
	}
	return nil
}

func (c *cluster) settleCreateFailure(o *objects) (bool, error) {
	switch {
	case c.state == "creating" && nameCarries(c.displayName, createFails):
		c.state = "failed"
		c.stateReason, c.stateMessage = "RESERVATION_FAILED", "no hosts could be reserved for the node pools"
		return true, c.finish("failed")
	case c.state == "creating" && nameCarries(c.displayName, watchdogFails) && !c.watchdogDone:
		c.state = "failed"
		c.stateReason, c.stateMessage = "TIMEOUT", "the platform watchdog stopped the create"
		c.watchdogDone = true
	case c.state == "failed" && c.watchdogDone && c.failedReads < watchdogReads:
		c.failedReads++
	case c.state == "failed" && c.watchdogDone:
		c.stateReason, c.stateMessage = "", ""
		return true, c.complete(o)
	default:
		return false, nil
	}
	return true, nil
}

func partialScaleReason(displayName *string) string {
	switch {
	case nameCarries(displayName, scalePartialTimeout):
		return "TIMEOUT"
	case nameCarries(displayName, scalePartialCancel):
		return "CANCELLED"
	}
	return ""
}

// API v1.3.1, spec/openapi.yaml:878-893,1204-1209. A partial scale
// can finish on retry. Joining every node does not imply readiness.
func (c *cluster) settleScale(o *objects) error {
	if id := c.controlPlanePoolID(); c.standalone && c.targets[id] > 0 {
		return c.settleControlPlaneScale(o, id)
	}
	status := "failed"
	reason := partialScaleReason(c.displayName)
	notReady := nameCarries(c.displayName, scaleNotReady)
	noneJoined := nameCarries(c.displayName, scaleNoneJoined)
	if notReady || noneJoined {
		reason = "TIMEOUT"
	}
	switch {
	case nameCarries(c.displayName, scaleRefusedUnchanged):
		c.stateReason = "INSUFFICIENT_CAPACITY"
		c.stateMessage = "Scale-up failed, nothing changed: no GPU servers are available."
	case reason != "":
		joined, requested := c.joinScaleNodes(noneJoined, notReady)
		c.reserveJoinedPools()
		if requested == 0 || (joined == requested && !notReady) {
			return c.complete(o)
		}
		c.stateReason = reason
		c.stateMessage = fmt.Sprintf("%d of %d requested worker nodes joined.", joined, requested)
		if reason == "CANCELLED" {
			status = "cancelled"
		}
	default:
		return c.complete(o)
	}
	if err := c.finish(status); err != nil {
		return err
	}
	if status == "cancelled" {
		c.stateReason = ""
	}
	c.targets = nil
	c.state = "active"
	return nil
}

func (c *cluster) joinScaleNodes(noneJoined, allJoined bool) (joined, requested int) {
	for id, target := range c.targets {
		if target <= c.pools[id] {
			continue
		}
		switch {
		case allJoined:
			c.pools[id] = target
		case !noneJoined:
			c.pools[id]++
		}
		requested += target
		joined += c.pools[id]
	}
	return joined, requested
}

func (c *cluster) complete(o *objects) error {
	if id := c.controlPlanePoolID(); c.standalone && c.targets[id] > 0 {
		c.replacementIncomplete = c.targets[id] < c.pools[id]
	}
	c.removeScaleDownVictims(o)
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
	c.reserveJoinedPools()
	return c.finish("succeeded")
}

func clusterPoolBodies(region string, c *cluster) ([]any, int) {
	pools := make([]any, 0, len(c.pools))
	total := 0
	for _, id := range sortedMapKeys(c.pools) {
		count := c.pools[id]
		pool := map[string]any{
			"id":                    id,
			"uid":                   c.instanceOwner().poolUID(scope{region, c.project}, id),
			"clusterTypeNodePoolId": id,
			"nodeCount":             count,
			"createdAt":             fixedTime,
			"updatedAt":             fixedTime,
		}
		setNonEmpty(pool, "reservationId", c.reservations[id])
		writePoolMetadata(pool, c.readPoolMetadata(id))
		if target, pending := c.targets[id]; pending {
			pool["targetNodeCount"] = target
		}
		writePoolMetadataTargets(pool, c.metadataTargets[id])
		pools = append(pools, pool)
		total += count
	}
	return pools, total
}

func (s *state) clusterBody(region string, c *cluster, read bool) map[string]any {
	pools, total := clusterPoolBodies(region, c)
	body := map[string]any{
		"id":              c.id,
		"clusterType":     c.clusterType,
		"nodePools":       pools,
		"nodeCount":       total,
		"state":           c.state,
		"securityGroups":  append([]string{}, c.securityGroups...),
		"selfLink":        clusterPath(region, c.project, c.id),
		"uid":             c.uid,
		"createdAt":       cmp.Or(c.createdAt, fixedTime),
		"updatedAt":       fixedTime,
		"health":          clusterHealth(c),
		"clusterTypeName": c.ct.displayName,
	}
	if c.op != nil {
		body["operation"] = c.op.json()
	}
	if controlPlane := s.clusterControlPlane(region, c); len(controlPlane) > 0 {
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

func (s *state) clusterControlPlane(region string, c *cluster) map[string]any {
	controlPlane := map[string]any{}
	if c.replacementIncomplete {
		controlPlane["replacementIncomplete"] = true
	}
	hosted := s.hostedControlPlane(c)
	if hosted != nil {
		controlPlane["hosted"] = hosted
	}
	if url := clusterEndpoint(region, c); url != "" {
		endpoint := map[string]any{"url": url}
		if hosted == nil && !c.ct.ownControlPlane && s.clusterAPI != nil {
			endpoint["caCertificate"] = string(s.clusterAPI.caPEM)
		}
		controlPlane["endpoint"] = endpoint
	}
	return controlPlane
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
		if !c.ct.kindMockStandalone {
			health["state"], health["observedAt"] = "healthy", fixedTime
		}
	}
	return health
}

var fixedEpoch = time.Date(2026, time.September, 21, 0, 0, 0, 0, time.UTC)
var fixedTime = fixedEpoch.Format(time.RFC3339)

// The contract's deprecated counters are still always present beside state.
func (s *state) hostedControlPlane(c *cluster) map[string]any {
	if c.state == "creating" || c.standalone || c.ct.ownControlPlane || c.ct.kindMockStandalone {
		return nil
	}
	_, v, _ := s.boundVersion(c.clusterType)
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
	if c.state == "creating" || c.endpointHeld || c.ct.kindMockStandalone {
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
	if body, ok := s.clusterKubeconfig(c); ok {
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
	resolved, ct, version, ok := s.admitComputeType(w, region, body.ClusterType)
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
	pools, msg := groupPoolSizes(sizes, versionPools)
	if msg != "" {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", msg)
		return
	}

	if msg := missingSSHAccess(region, body.SSHAccess, versionPools); msg != "" {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", msg)
		return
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
	writeJSON(w, http.StatusCreated, groupBody(o, g))
}

// groupPoolSizes gives every pool its requested size or its default, or says
// which pool has neither.
func groupPoolSizes(sizes map[string]*int32, versionPools []fakePool) (map[string]int32, string) {
	pools := make(map[string]int32, len(versionPools))
	for _, cp := range versionPools {
		switch size := sizes[cp.id]; {
		case size != nil:
			pools[cp.id] = *size
		case cp.def != nil:
			pools[cp.id] = *cp.def
		default:
			return nil, "nodePools: pool " + cp.id + " has no nodeCountDefault, so nodeCount must be supplied"
		}
	}
	return pools, ""
}

// missingSSHAccess refuses a group without sshAccess when a pool's hosts are
// provisioned with it, as API v1.3.3 does before it reserves anything. Earlier
// versions accepted the create and failed minutes later.
func missingSSHAccess(region string, access []sshUser, pools []fakePool) string {
	if len(access) > 0 {
		return ""
	}
	for _, pool := range pools {
		if pool.nico {
			return fmt.Sprintf("sshAccess: required: node pool %q uses machine type %q (infrastructureProvider nico), "+
				"whose hosts are provisioned with host-login SSH access",
				pool.id, fakeMachineTypePath(region, pool.id))
		}
	}
	return ""
}

func (s *state) getInstanceGroup(w http.ResponseWriter, r *http.Request) {
	serveObject(s, w, r, instanceGroupKind, groupBody)
}

// advanceGroup simulates writes to the group row by advancing its revision.
// Each write changes updatedAt even if a read shows no other change.
func advanceGroup(o *objects, g *instanceGroup) (bool, error) {
	if g.state == "active" {
		if g.recheckMembers {
			g.recheckMembers = false
			g.revision++
		}
		return false, nil
	}
	if !settlingRead(g.state, g.displayName, &g.reads) {
		if g.state != "failed" {
			g.revision++ // The API moves the operation's deadline while it runs.
		}
		return false, nil
	}
	switch {
	case g.state == "failed":
		return g.cancelled, nil
	case g.cancelled:
		g.state = "failed"
	case g.holdsCreation():
		return false, nil
	default:
		g.settleOperation(o)
	}
	g.revision++
	return false, nil
}

// settleOperation completes the create or scale using the outcome specified by
// the display name.
func (g *instanceGroup) settleOperation(o *objects) {
	switch {
	case g.state == "creating" && g.settleGroupCreateFailure():
	case g.state == "updating" && g.settlePartialScale():
	case g.state == "updating" && g.refusesScaleCapacity():
		g.state = "active"
		g.provisioning = nil
		g.stateReason = "INSUFFICIENT_CAPACITY"
		g.stateMessage = "Scale-up failed, nothing changed: no GPU servers are available."
	default:
		g.state = "active"
		g.stateReason, g.stateMessage = "", ""
		g.provision()
		g.settleHosts(o)
	}
}

func (g *instanceGroup) holdsCreation() bool {
	return g.state == "creating" && nameCarries(g.displayName, createsForever)
}

func (g *instanceGroup) settleGroupCreateFailure() bool {
	switch {
	case nameCarries(g.displayName, createFailsFired):
		g.rollBackUnfired()
	case nameCarries(g.displayName, createFails):
		g.state, g.createFailed = "failed", true
	default:
		return false
	}
	return true
}

func (g *instanceGroup) refusesScaleCapacity() bool {
	return nameCarries(g.displayName, scaleRefusedUnchanged) ||
		(nameCarries(g.displayName, scaleRefusedGPUWorkers) && slices.Contains(g.provisioning, gpuWorkersPoolID))
}

// API v1.3.1, spec/openapi.yaml:2503-2517,11643. A failed grow
// leaves desiredCount at the request and reports the hosts actually held.
func (g *instanceGroup) settlePartialScale() bool {
	reason := partialScaleReason(g.displayName)
	if reason == "" {
		return false
	}
	for _, id := range g.provisioning {
		if g.pools[id]-g.held[id] > 1 {
			g.held[id]++
			g.provisioning = nil
			g.state, g.stateReason = "active", reason
			g.stateMessage = "Only 1 additional host was reserved."
			return true
		}
	}
	return false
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
	g.revision++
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
	serveObjects(s, w, r, instanceGroupKind, instanceGroupList, groupBody, nil)
}

func (s *state) updateInstanceGroup(w http.ResponseWriter, r *http.Request) {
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
	o := s.in(r)
	g, _, ok := instanceGroupKind.find(w, r, o)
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
	g.revision++
	writeJSON(w, http.StatusOK, groupBody(o, g))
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
	apiV131               = "fake-api-v131"
	apiV14                = "fake-api-v1.4"
	scaleUnconfirmed      = "fake-scale-unconfirmed"
	scaleOverQuota        = "fake-scale-over-quota"
	poolShort             = "fake-pool-short"
	scaleRefuses          = "fake-scale-refuses-"
	createsForever        = "fake-creates-forever"
	deletesSlowly         = "fake-deletes-slowly"
	createsSlowly         = "fake-creates-slowly"
	teardownFails         = "fake-teardown-fails"
	createFails           = "fake-create-fails"
	scaleRefusedUnchanged = "fake-scale-refused-unchanged"
	scalePartialTimeout   = "fake-scale-partial-timeout"
	scalePartialCancel    = "fake-scale-partial-cancel"
	scaleNoneJoined       = "fake-scale-none-joined"
	scaleNotReady         = "fake-scale-not-ready"
	createFailsFired      = "fake-create-fails-fired"
	watchdogFails         = "fake-watchdog-fails"
	// A `nodePools` change fails, and every pool keeps its current labels and taints.
	poolMetadataFails = "fake-pool-metadata-fails"
	// An undone `nodePools` change can't confirm the previous sets, so the cluster settles failed.
	poolMetadataRollbackUnconfirmed = "fake-pool-metadata-rollback-unconfirmed"
	// A cancel of a `nodePools` change arrives before the change runs, so the cluster settles failed.
	poolMetadataCancelEarly = "fake-pool-metadata-cancel-early"
	// The cluster's cpu-workers pool carries a taint key reserved on its machines, as a
	// cluster built from a ClusterType stored before such keys were refused does.
	legacyReservedTaint = "fake-legacy-reserved-taint"
)

const gpuWorkersPoolID = "gpu-workers"

const scaleRefusedGPUWorkers = "fake-scale-refused-gpu-workers"

// More than an import and a plan's refreshes, fewer than an apply's provisional-failure wait.
const watchdogReads = 6

// More than a plan step's refreshes, few enough that a destroy's wait isn't noticed.
const slowTeardownReads = 8

// About 3s at the acceptance suite's 100ms poll, which outlasts a 1s timeout.
const slowReads = 30

const scaleRefusalsBeforeAdmit = 2

var refusedReason = regexp.MustCompile(regexp.QuoteMeta(scaleRefuses) + `([A-Z_]+)`)

func (g *instanceGroup) run() {
	g.revision++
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

// refusesScale rejects a scale based on the group's state or display name
// before checking the requested pools and instances.
func (g *instanceGroup) refusesScale(w http.ResponseWriter) bool {
	if g.state != "active" {
		scaleConflict(w, g.displayName, "CONFLICT_IN_USE",
			fmt.Sprintf("conflict: instance group %q is in state %s; scale requires the settled active state",
				g.id, g.state))
		return true
	}
	if nameCarries(g.displayName, scaleUnconfirmed) && g.refusals < scaleRefusalsBeforeAdmit {
		g.refusals++
		message := fmt.Sprintf("instance group %q pool has an unconfirmed size and cannot be scaled right now", g.id)
		errorEnvelope(w, http.StatusServiceUnavailable, "", message,
			[]any{map[string]any{"reason": "UNAVAILABLE", "message": message}})
		return true
	}
	if m := refusedReason.FindStringSubmatch(stringOr(g.displayName)); m != nil {
		message := "node pool cannot be scaled: " + m[1]
		errorEnvelope(w, http.StatusConflict, "", message,
			[]any{map[string]any{"reason": m[1], "message": message}})
		return true
	}
	return false
}

// refuseOverQuota rejects growth that would exceed the project's node quota.
func (g *instanceGroup) refuseOverQuota(w http.ResponseWriter, project string, increase int32) {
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
}

type groupScalePool struct {
	NodePool string `json:"nodePool"`
	Size     int32  `json:"size"`
}

func (s *state) scaleInstanceGroup(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")

	var body struct {
		NodePools         []groupScalePool `json:"nodePools"`
		InstancesToDelete []string         `json:"instancesToDelete"`
	}
	if !decode(w, r, &body) {
		return
	}
	if (len(body.NodePools) == 0) == (len(body.InstancesToDelete) == 0) {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "supply exactly one of nodePools and instancesToDelete")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)
	g, _, ok := instanceGroupKind.find(w, r, o)
	if !ok {
		return
	}
	if g.refusesScale(w) {
		return
	}

	if len(body.InstancesToDelete) > 0 {
		if g.releaseInstances(w, o, body.InstancesToDelete) {
			writeJSON(w, http.StatusOK, groupBody(o, g))
		}
		return
	}

	corrections, grows, increase, ok := g.groupScaleTargets(w, body.NodePools)
	if !ok {
		return
	}
	if len(corrections) > 0 {
		for pool, size := range corrections {
			g.pools[pool] = size
		}
		g.revision++
		writeJSON(w, http.StatusOK, groupBody(o, g))
		return
	}

	if nameCarries(g.displayName, scaleOverQuota) {
		g.refuseOverQuota(w, project, increase)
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
	g.startUpdate()
	writeJSON(w, http.StatusOK, groupBody(o, g))
}

func (g *instanceGroup) groupScaleTargets(w http.ResponseWriter, requests []groupScalePool) (corrections, grows map[string]int32, increase int32, ok bool) {
	corrections, grows = map[string]int32{}, map[string]int32{}
	for _, want := range requests {
		desired, known := g.pools[want.NodePool]
		if !known {
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", fmt.Sprintf("no node pool %s on this group", want.NodePool))
			return nil, nil, 0, false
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
			return nil, nil, 0, false
		case held == 0 && want.Size > 0 && g.poolSlots[want.NodePool].next == 0:
			message := fmt.Sprintf("node pool %q holds no hosts and cannot be scaled", want.NodePool)
			errorEnvelope(w, http.StatusConflict, "", message,
				[]any{map[string]any{"reason": "POOL_EMPTY", "message": message}})
			return nil, nil, 0, false
		case want.Size <= held:
			apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
				fmt.Sprintf("pool %s is at %d; a scale must exceed the settled count", want.NodePool, held))
			return nil, nil, 0, false
		default:
			grows[want.NodePool] = want.Size
			increase += want.Size - held
		}
	}
	if len(corrections) > 0 && len(grows) > 0 {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"a desired-size correction cannot be combined with a scale of another pool")
		return nil, nil, 0, false
	}
	return corrections, grows, increase, true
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
		g.revision++
	default:
		instanceGroupKind.tearDown(o, where, g)
		g.released = true
		g.run()
	}
	w.WriteHeader(http.StatusNoContent)
}

func groupBody(o *objects, g *instanceGroup) map[string]any {
	region := o.scope.region
	pools := make([]any, 0, len(g.pools))
	for _, id := range sortedMapKeys(g.pools) {
		pools = append(pools, groupPoolBody(o, g, id))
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
		"updatedAt":      fixedEpoch.Add(time.Duration(g.revision) * time.Second).Format(time.RFC3339),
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

func groupPoolBody(o *objects, g *instanceGroup, id string) map[string]any {
	region := o.scope.region
	pool := map[string]any{
		"nodePool": id, "desiredCount": g.pools[id],
		"id":          g.instanceOwner().poolUID(scope{region, g.project}, id),
		"machineType": fakeMachineTypePath(region, id),
	}
	if held, ok := g.held[id]; ok {
		idle := g.idleHosts(o, id)
		pool["readyCount"], pool["notReadyCount"] = held-idle, idle
		if id == g.kept && g.state == "failed" {
			pool["readyCount"], pool["notReadyCount"] = 0, held
		}
	}
	if g.rollback != "" && slices.Contains(g.unfired, id) {
		pool["reservationPhase"] = g.rollback
	}
	acquiring := g.acquires(id)
	if _, held := g.held[id]; held || acquiring || slices.Contains(g.unfired, id) {
		pool["reservationId"] = g.reservation(o.scope, id)
	}
	if acquiring && g.rollback == "" {
		pool["hostsFired"], pool["reservationPhase"] = g.pools[id], "reserved"
		if g.reads == 1 {
			pool["reservationPhase"] = "acquiring"
		}
	}
	return pool
}

// acquires is whether the running operation has reported hosts for the pool.
func (g *instanceGroup) acquires(pool string) bool {
	return g.hasProgressUpdate() && g.pools[pool] > 0 && slices.Contains(g.provisioning, pool)
}

func (g *instanceGroup) reservation(where scope, pool string) string {
	return uidFor(where, "group-reservation", g.uid+"/"+pool)
}

func groupProgress(body map[string]any, g *instanceGroup) {
	if g.hasProgressUpdate() {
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
	if g.state == "active" && g.stateReason != "" {
		body["stateReason"] = g.stateReason
		body["stateMessage"], body["statusReason"] = g.stateMessage, g.stateMessage
	}
	if g.state != "active" && g.execution != "" {
		body["executionId"] = g.execution
	}
}

func (g *instanceGroup) hasProgressUpdate() bool {
	return g.progressed && g.reads > 0 && (g.state == "creating" || g.state == "updating")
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
		// The platform stores an empty sudo or display name as none.
		out[i].Sudo, out[i].DisplayName = nilIfEmpty(out[i].Sudo), nilIfEmpty(out[i].DisplayName)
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

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "cannot read the request body: "+err.Error())
		return nil, false
	}
	return raw, true
}

// decodeBytes is decode for a body already read.
func decodeBytes(w http.ResponseWriter, raw []byte, into any) bool {
	if err := strictJSON(raw, into); err != nil {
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
	body := errorFieldsJSON(status, message)
	body["reason"] = reason
	writeJSON(w, status, map[string]any{"error": body})
}

func errorEnvelope(w http.ResponseWriter, status int, reason, message string, details []any) {
	body := errorFieldsJSON(status, message)
	setNonEmpty(body, "reason", reason)
	if details != nil {
		body["details"] = details
	}
	writeJSON(w, status, map[string]any{"error": body})
}

func errorFieldsJSON(status int, message string) map[string]any {
	return map[string]any{"code": status, "message": message, "requestId": fakeRequestID}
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
