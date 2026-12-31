package realapi

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// HardwareSweepSnapshot set to 1 makes a sweep record what's there under a
// test's name, and delete nothing.
const HardwareSweepSnapshot = "HARDWARE_SWEEP_SNAPSHOT"

// HardwareSweepRun identifies the run that owns the list.
const HardwareSweepRun = "HARDWARE_SWEEP_RUN"

// Record prefixes in the sweep list, alongside the kind and ID recorded before
// each create.
const (
	SweepBefore = "before"
	SweepUID    = "uid"
)

var (
	sweepRunID = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	sweepUID   = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)
)

// SweepList identifies the run and endpoint allowed to append to the list.
type SweepList struct{ Path, Run, Endpoint string }

func sweepListFromEnv(get func(string) string) SweepList {
	return SweepList{Path: get(HardwareSweepNames), Run: get(HardwareSweepRun), Endpoint: get(envVar("ENDPOINT"))}
}

// StartHardwareSweep creates a new list bound to a run and endpoint.
func StartHardwareSweep(path, run, endpoint string) error {
	list := SweepList{Path: path, Run: run, Endpoint: endpoint}
	return list.start()
}

func (list SweepList) start() error {
	if !sweepRunID.MatchString(list.Run) {
		return errors.New("invalid hardware sweep run")
	}
	target, err := sweepEndpoint(list.Endpoint)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(list.Path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return writeSweepLine(f, "run\t"+list.Run+"\t"+target+"\n")
}

func sweepEndpoint(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("invalid hardware sweep endpoint")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	escaped := u.EscapedPath()
	u.RawPath = strings.TrimRight(escaped, "/")
	u.Path = u.Path[:len(u.Path)-(len(escaped)-len(u.RawPath))]
	return u.String(), nil
}

// HardwareSweepList holds the usable records and descriptions of damaged lines.
type HardwareSweepList struct {
	Names   map[string]bool
	Before  map[SweepObject]bool
	Made    map[SweepObject]bool
	Proofs  []SweepCreateProof
	Damaged []string
}

// ReadHardwareSweep checks the binding before reading the list's records.
func ReadHardwareSweep(path, run, endpoint string) (HardwareSweepList, error) {
	binding := SweepList{Path: path, Run: run, Endpoint: endpoint}
	records, err := binding.readRecords()
	if err != nil {
		return HardwareSweepList{}, err
	}
	list, pending := readSweepRecords(records)
	list.Damaged = append(list.Damaged, pending.unresolved()...)
	list.Proofs = slices.DeleteFunc(list.Proofs, func(proof SweepCreateProof) bool {
		return proof.receipt != "" && pending[proof.receipt] == ""
	})
	return list, nil
}

func readSweepRecords(records string) (HardwareSweepList, sweepPendingCreates) {
	list := HardwareSweepList{Names: map[string]bool{}, Before: map[SweepObject]bool{}, Made: map[SweepObject]bool{}}
	pending := make(sweepPendingCreates)
	number := 1
	for line := range strings.Lines(records) {
		number++
		if err := pending.readLine(&list, line); err != nil {
			list.Damaged = append(list.Damaged, fmt.Sprintf("line %d: %v", number, err))
		}
	}
	return list, pending
}

func (list SweepList) readRecords() (string, error) {
	raw, err := os.ReadFile(list.Path)
	if err != nil {
		return "", err
	}
	header, records, whole := strings.Cut(string(raw), "\n")
	if !whole {
		return "", errors.New("missing or incomplete hardware sweep run line")
	}
	if err := list.checkHeader(header); err != nil {
		return "", err
	}
	return records, nil
}

func (list SweepList) checkHeader(header string) error {
	fields, err := parseSweepHeader(header)
	if err != nil {
		return err
	}
	if fields[1] != list.Run {
		return fmt.Errorf("hardware sweep run does not match %s", HardwareSweepRun)
	}
	return matchSweepEndpoint(fields[2], list.Endpoint)
}

func parseSweepHeader(header string) ([]string, error) {
	fields := strings.Split(header, "\t")
	if len(fields) != 3 || fields[0] != "run" || !sweepRunID.MatchString(fields[1]) {
		return nil, errors.New("invalid hardware sweep run line")
	}
	return fields, nil
}

func matchSweepEndpoint(recorded, endpoint string) error {
	recorded, err := sweepEndpoint(recorded)
	if err != nil {
		return err
	}
	target, err := sweepEndpoint(endpoint)
	if err != nil {
		return err
	}
	if recorded != target {
		return errors.New("hardware sweep endpoint does not match")
	}
	return nil
}

func (list *HardwareSweepList) readLine(line string) error {
	record, whole := strings.CutSuffix(line, "\n")
	if !whole || strings.HasSuffix(record, "!torn") {
		return errors.New("torn hardware sweep record")
	}
	fields := strings.Split(record, "\t")
	switch fields[0] {
	case "run":
		return errors.New("unexpected hardware sweep run line")
	case SweepUID:
		o, err := ParseSweepObject(record)
		if err != nil {
			return err
		}
		list.Made[o] = true
	case sweepCreateProof:
		proof, err := parseSweepCreateProof(fields)
		if err != nil {
			return err
		}
		list.Proofs = append(list.Proofs, proof)
	case SweepBefore:
		if len(fields) != 7 || !validSweepFields(fields) {
			return errors.New("invalid hardware sweep before record")
		}
		o := sweepObjectFromFields(fields)
		if err := checkSweepBefore(o); err != nil {
			return err
		}
		list.Before[o] = true
	default:
		if len(fields) != 2 || !validSweepFields(fields) {
			return errors.New("invalid hardware sweep name record")
		}
		list.Names[record] = true
	}
	return nil
}

// ValidSweepUID reports whether uid is a nonzero UUID in hyphenated form.
func ValidSweepUID(uid string) bool {
	return sweepUID.MatchString(uid) && uid != "00000000-0000-0000-0000-000000000000"
}

// RecordSweepBefore notes an object that was there before the run.
func RecordSweepBefore(list SweepList, o SweepObject) error {
	if err := checkSweepBefore(o); err != nil {
		return err
	}
	return appendSweepLine(list, sweepObjectFields(SweepBefore, o)...)
}

func checkSweepBefore(o SweepObject) error {
	if o.UID != "" && !ValidSweepUID(o.UID) {
		return errors.New("invalid hardware sweep before UID")
	}
	return checkSweepIdentity(o)
}

// SweepObject identifies a platform object. The parent is a subnet's network, a
// peering's VPC, or a project's organization. Fields a kind doesn't have are
// empty.
type SweepObject struct{ Kind, ID, UID, Region, Project, Parent string }

// noSweepField stands for an empty field of a SweepObject.
const noSweepField = "-"

// RecordSweepUID notes what one of the run's creates made. The sweep only writes
// to an object for which every field matches.
func RecordSweepUID(list SweepList, o SweepObject) error {
	if list.Path == "" {
		return nil
	}
	fields, err := sweepUIDFields(o)
	if err != nil {
		return err
	}
	return appendSweepLine(list, fields...)
}

func sweepUIDFields(o SweepObject) ([]string, error) {
	if !ValidSweepUID(o.UID) {
		return nil, errors.New("invalid hardware sweep UID")
	}
	return sweepObjectFields(SweepUID, o), nil
}

func sweepObjectFields(record string, o SweepObject) []string {
	fields := []string{record, o.Kind, o.ID, strings.ToLower(o.UID), o.Region, o.Project, o.Parent}
	for i := range fields {
		fields[i] = cmp.Or(fields[i], noSweepField)
	}
	return fields
}

// ParseSweepObject reads a line that RecordSweepUID wrote.
func ParseSweepObject(line string) (SweepObject, error) {
	fields := strings.Split(line, "\t")
	if len(fields) != 7 || fields[0] != SweepUID || strings.ContainsAny(line, "\r\n") {
		return SweepObject{}, errors.New("incomplete hardware sweep UID")
	}
	if !ValidSweepUID(fields[3]) {
		return SweepObject{}, errors.New("invalid hardware sweep UID")
	}
	o := sweepObjectFromFields(fields)
	if err := checkSweepScope(o); err != nil {
		return SweepObject{}, err
	}
	return o, nil
}

func sweepObjectFromFields(fields []string) SweepObject {
	for i, field := range fields {
		if field == noSweepField {
			fields[i] = ""
		}
	}
	return SweepObject{Kind: fields[1], ID: fields[2], UID: strings.ToLower(fields[3]), Region: fields[4], Project: fields[5], Parent: fields[6]}
}

func checkSweepIdentity(o SweepObject) error {
	if !knownSweepKind(o.Kind) {
		return errors.New("unknown hardware sweep kind")
	}
	if o.ID == "" || o.ID == noSweepField {
		return errors.New("missing hardware sweep ID")
	}
	return nil
}

func checkSweepScope(o SweepObject) error {
	if err := checkSweepIdentity(o); err != nil {
		return err
	}
	if o.Kind != "project" && o.Kind != "webhook subscription" && (o.Region == "" || o.Project == "") {
		return errors.New("missing hardware sweep region or project")
	}
	switch o.Kind {
	case objectSubnet, objectPeering, "project":
		if o.Parent == "" {
			return errors.New("missing hardware sweep parent")
		}
	}
	return nil
}

// CreatedObject identifies the object in a 2xx create response. Other responses
// yield an empty kind. The caller can reread the response body.
func CreatedObject(resp *http.Response) (SweepObject, error) {
	return createdSweepObject(resp, "")
}

func createdSweepObject(resp *http.Response, base string) (SweepObject, error) {
	if resp == nil || resp.Request == nil || resp.Request.URL == nil ||
		resp.Request.Method != http.MethodPost || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SweepObject{}, nil
	}
	o := sweepCreateCollection(resp.Request.URL, base)
	if o.Kind == "" {
		return o, nil
	}
	err := readSweepCreate(resp, &o)
	return o, err
}

// LostCreate is in the error of a create whose UID isn't in the list. A step with
// this error isn't tried again.
const LostCreate = "a create isn't safely in the sweep's list"

// RecordCreate records the UID in the platform's answer to a create.
func RecordCreate(list SweepList, resp *http.Response) error {
	return recordCreate(list, resp, nil)
}

func recordCreate(list SweepList, resp *http.Response, upstream *url.URL) error {
	if list.Path == "" {
		return nil
	}
	if upstream == nil {
		var err error
		if upstream, err = url.Parse(list.Endpoint); err != nil {
			return fmt.Errorf(LostCreate+": invalid sweep endpoint: %w", err)
		}
	}
	o, err := createdSweepObject(resp, strings.TrimSuffix(upstream.EscapedPath(), "/"))
	if o.Kind == "" {
		return nil
	}
	if err == nil {
		err = appendSweepCreate(list, o)
		if err == nil {
			err = recordWalkthroughServer(o)
		}
	}
	if o.Kind == objectCluster && o.UID != "" {
		// The release runner counts the servers of each of its tests.
		err = errors.Join(err, hardwareturn.FromEnv().Made(o.UID))
	}
	if err != nil {
		uid := "no UID"
		if o.UID != "" {
			uid = fmt.Sprintf("UID %q", o.UID)
		}
		return fmt.Errorf(LostCreate+": record %s %q in region %q, project %q, parent %q with %s: %w", o.Kind, o.ID, o.Region, o.Project, o.Parent, uid, err)
	}
	return nil
}

var sweepCreateCollections = map[[2]string]string{
	{"compute", "clusters"}:           objectCluster,
	{"compute", "instance-groups"}:    objectGroup,
	{"storage", "file-stores"}:        objectFileStore,
	{"networking", "networks"}:        objectNetwork,
	{"networking", "security-groups"}: objectSecurityGroup,
}

func sweepCreateCollection(u *url.URL, base string) SweepObject {
	escaped, absolute := strings.CutPrefix(u.EscapedPath(), base+"/")
	if !absolute {
		return SweepObject{}
	}
	parts := strings.Split(escaped, "/")
	for i, part := range parts {
		decoded, err := url.PathUnescape(part)
		if err != nil || decoded == "" {
			return SweepObject{}
		}
		parts[i] = decoded
	}
	if len(parts) == 6 && parts[0] == "v1" && parts[1] == "regions" && parts[2] == "global" &&
		parts[3] == "organizations" && parts[5] == "projects" {
		return SweepObject{Kind: "project", Parent: parts[4]}
	}
	if len(parts) < 7 || parts[0] != "v1" || parts[1] != "regions" || parts[3] != "projects" {
		return SweepObject{}
	}
	return scopedSweepCreate(parts[2], parts[4], parts[5:])
}

func scopedSweepCreate(region, project string, parts []string) SweepObject {
	o := SweepObject{Region: region, Project: project}
	if len(parts) == 2 {
		o.Kind = sweepCreateCollections[[2]string{parts[0], parts[1]}]
	}
	if len(parts) == 4 && parts[0] == "networking" {
		switch [2]string{parts[1], parts[3]} {
		case [2]string{"networks", "subnets"}:
			o.Kind, o.Parent = objectSubnet, parts[2]
		case [2]string{"vpcs", "peerings"}:
			o.Kind, o.Parent = objectPeering, parts[2]
		}
	}
	return o
}

type sweepBody struct {
	io.Reader
	io.Closer
}

type sweepReadError struct{ err error }

func (e sweepReadError) Read([]byte) (int, error) { return 0, e.err }

func readSweepCreate(resp *http.Response, o *SweepObject) error {
	if resp.Body == nil {
		return errors.New("missing create response body")
	}
	raw, err := io.ReadAll(resp.Body)
	replay := sweepBody{Reader: bytes.NewReader(raw), Closer: resp.Body}
	if err != nil {
		replay.Reader = io.MultiReader(replay.Reader, sweepReadError{err})
	}
	resp.Body = replay
	if err != nil {
		return err
	}
	decoded, err := decodeSweepCreate(raw, resp.Header.Get("Content-Encoding"))
	if err != nil {
		return err
	}
	var row struct{ ID, UID string }
	err = json.Unmarshal(decoded, &row)
	o.ID, o.UID = row.ID, row.UID
	return err
}

func decodeSweepCreate(raw []byte, encoding string) ([]byte, error) {
	if !strings.EqualFold(encoding, "gzip") {
		return raw, nil
	}
	reader, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

func appendSweepCreate(list SweepList, o SweepObject) error {
	if err := checkSweepScope(o); err != nil {
		return err
	}
	return RecordSweepUID(list, o)
}

func checkSweepBinding(f *os.File, list SweepList) error {
	line, err := bufio.NewReader(f).ReadString('\n')
	if errors.Is(err, io.EOF) {
		return errors.New("missing or incomplete hardware sweep run line")
	}
	if err != nil {
		return err
	}
	return list.checkHeader(strings.TrimSuffix(line, "\n"))
}

func knownSweepKind(kind string) bool {
	switch kind {
	case objectCluster, objectGroup, objectFileStore, objectPeering, objectNetwork, objectSubnet, objectSecurityGroup, "project", "webhook subscription":
		return true
	}
	return false
}

func checkSweepList(list SweepList) error {
	f, err := os.Open(list.Path)
	if err != nil {
		return err
	}
	return errors.Join(checkSweepBinding(f, list), f.Close())
}

// startSweepProxy records creates during apply. It gives Terraform a private
// path on the loopback recorder and closes the recorder when the apply ends.
func startSweepProxy(cmd *exec.Cmd, action tfAction, endpoint string, lost, warn func(error)) (func(), error) {
	if action.operation != tfApply || endpoint == "" {
		return func() {
			// No recorder was started for this command.
		}, nil
	}
	environment := cmd.Environ()
	list := sweepListFromEnv(func(key string) string { return sweepEnvValue(environment, key) })
	if list.Path == "" {
		return func() {
			// No sweep list was configured.
		}, nil
	}
	key := envVar("ENDPOINT")
	upstream, err := url.Parse(list.Endpoint)
	if err != nil || upstream.Hostname() == "" || (upstream.Scheme != "http" && upstream.Scheme != "https") {
		return nil, errors.New("invalid upstream endpoint for the sweep recorder")
	}
	// Only a recorder on this machine may stand between Terraform and the API.
	if !k0rdent.IsLoopbackHost(upstream.Hostname()) {
		if err = matchSweepEndpoint(list.Endpoint, endpoint); err != nil {
			return nil, fmt.Errorf("the recorder would send to another API than the list's: %w", err)
		}
	}
	list.Endpoint = endpoint
	if err = checkSweepList(list); err != nil {
		return nil, fmt.Errorf("the sweep's list isn't this run's: %w", err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("start sweep recorder: %w", err)
	}
	address := listener.Addr().String()
	prefix, handler := ProtectSweepRecorder(sweepProxyHandler(address, upstream, list, lost))
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if serveErr := server.Serve(listener); !errors.Is(serveErr, http.ErrServerClosed) {
			warn(fmt.Errorf("serve sweep recorder: %w", serveErr))
		}
	}()
	cmd.Env = append(environment, key+"=http://"+address+prefix)
	return func() {
		// A create can still be on its way after Terraform was killed.
		ctx, cancel := context.WithTimeout(context.Background(), sweepAnswerLimit)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			warn(fmt.Errorf("a request was still open when the sweep recorder stopped: %w", err))
			_ = server.Close()
		}
	}, nil
}

// sweepAnswerLimit is how long the recorder waits for the platform's answer.
const sweepAnswerLimit = 2 * time.Minute

func sweepEnvValue(environment []string, key string) string {
	for _, entry := range slices.Backward(environment) {
		if value, ok := strings.CutPrefix(entry, key+"="); ok {
			return value
		}
	}
	return ""
}

// dropConnection ends a request without an answer, as if the platform's own
// connection had failed.
func dropConnection(w http.ResponseWriter) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "the sweep recorder lost the platform's answer", http.StatusBadGateway)
		return
	}
	_ = conn.Close()
}

func sweepProxyHandler(address string, upstream *url.URL, list SweepList, lost func(error)) http.Handler {
	proxy := &httputil.ReverseProxy{
		Transport: k0rdent.PaceHardwareMints(nil, os.Getenv),
		Rewrite:   func(req *httputil.ProxyRequest) { req.SetURL(upstream) },
		ModifyResponse: func(resp *http.Response) error {
			if err := RecordSweepCreateAnswer(resp); err != nil {
				lost(err)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { dropConnection(w) },
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Host != address || sweepProxyBrowser(req.Header) {
			http.Error(w, "request refused by the sweep recorder", http.StatusForbidden)
			return
		}
		// Keep the create request open after Terraform exits so the recorder can
		// capture the response.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), sweepAnswerLimit)
		defer cancel()
		tracked, err := RecordSweepCreateRequest(list, req.WithContext(ctx))
		if err != nil {
			lost(err)
			http.Error(w, "the sweep recorder could not record the create", http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, tracked)
	})
}

func sweepProxyBrowser(headers http.Header) bool {
	for key := range headers {
		key = strings.ToLower(key)
		if key == "origin" || strings.HasPrefix(key, "sec-fetch-") {
			return true
		}
	}
	return false
}

func validSweepFields(fields []string) bool {
	for _, field := range fields {
		if field == "" || strings.ContainsAny(field, "\r\n\t") {
			return false
		}
	}
	return true
}

func appendSweepLine(list SweepList, fields ...string) error {
	if !validSweepFields(fields) {
		return errors.New("invalid hardware sweep record")
	}
	return appendCheckedSweepLine(list, strings.Join(fields, "\t"), nil)
}

func appendCheckedSweepLine(list SweepList, record string, check func(*os.File) error) error {
	f, err := os.OpenFile(list.Path, os.O_APPEND|os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err = lockSweepFile(f); err != nil {
		return errors.Join(err, f.Close())
	}
	if err = checkSweepBinding(f, list); err != nil {
		return errors.Join(err, f.Close())
	}
	if check != nil {
		if err = check(f); err != nil {
			return errors.Join(err, f.Close())
		}
	}
	prefix, err := sweepLinePrefix(f)
	if err != nil {
		return errors.Join(err, f.Close())
	}
	return writeSweepLine(f, prefix+record+"\n")
}

func sweepLinePrefix(f *os.File) (string, error) {
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil || end == 0 {
		return "", err
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], end-1); err != nil {
		return "", err
	}
	if last[0] != '\n' {
		return "\t!torn\n", nil
	}
	return "", nil
}

func writeSweepLine(f *os.File, line string) error {
	_, err := f.WriteString(line)
	return errors.Join(err, f.Sync(), f.Close())
}
