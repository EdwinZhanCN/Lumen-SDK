// Package conformance checks a running Home Native node against the
// protocol in docs/home-native/protocol.md and the contract files of package
// contracts.
//
// Run talks to one node directly, without discovery or selection. It reads
// the descriptor, invokes every offering of a registered contract with a
// sample body and checks the response item against the contract, and sends
// the malformed requests that the protocol says a node rejects. Offerings of
// contracts without a contract file are skipped.
package conformance

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/edwinzhancn/lumen-sdk/contracts"
	"github.com/edwinzhancn/lumen-sdk/pkg/homenative"
	pb "github.com/edwinzhancn/lumen-sdk/proto/home_native/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

//go:embed samples/portrait.jpg
var portrait []byte

//go:embed samples/poster.jpg
var poster []byte

// HealthService is the health service name that a node reports as serving
// while it lists an offering.
const HealthService = "home_native.v2.HomeNative"

// Samples are the request bodies of the checks.
type Samples struct {
	// Text is the body of text contracts.
	Text string
	// Portrait is a JPEG of one upright face. Image contracts without a
	// sample of their own use it.
	Portrait []byte
	// Poster is a JPEG with printed text, for hn.ocr/1.
	Poster []byte
}

// DefaultSamples returns the samples described in samples/README.md.
func DefaultSamples() Samples {
	return Samples{Text: "a photo of a cat", Portrait: portrait, Poster: poster}
}

// Options configure Run.
type Options struct {
	Samples Samples
	// Timeout bounds each call to the node. Zero means one minute.
	Timeout time.Duration
}

// Status is the outcome of one check.
type Status string

const (
	Pass Status = "PASS"
	Fail Status = "FAIL"
	Skip Status = "SKIP"
)

// Result is the outcome of one check.
type Result struct {
	Status Status
	Check  string
	Detail string
}

// Failed reports whether any result failed.
func Failed(results []Result) bool {
	for _, result := range results {
		if result.Status == Fail {
			return true
		}
	}
	return false
}

const (
	jpeg      = "image/jpeg"
	partSize  = 1 << 20
	maxProbe  = 64 << 20
	unknownID = "hn-conformance-unknown"
)

var (
	contractID      = regexp.MustCompile(`^[a-z][a-z0-9]*(\.[a-z0-9_-]+)+/[1-9][0-9]*$`)
	protocolVersion = regexp.MustCompile(`^2\.(0|[1-9][0-9]*)$`)
)

type runner struct {
	ctx     context.Context
	conn    grpc.ClientConnInterface
	api     pb.HomeNativeClient
	options Options
	results []Result
}

// Run checks the node behind conn and returns one result per check.
func Run(ctx context.Context, conn grpc.ClientConnInterface, options Options) []Result {
	if options.Timeout == 0 {
		options.Timeout = time.Minute
	}
	r := &runner{ctx: ctx, conn: conn, api: pb.NewHomeNativeClient(conn), options: options}
	descriptor := r.describe()
	if descriptor == nil {
		return r.results
	}
	r.health()
	first := map[string]*pb.Offering{}
	var offered []*contracts.Contract
	for _, offering := range descriptor.GetOfferings() {
		contract, err := contracts.Lookup(offering.GetContract())
		if err != nil {
			r.add(Skip, "offering "+label(offering), "no contract file for "+offering.GetContract())
			continue
		}
		r.offering(contract, offering)
		if first[contract.ID] == nil {
			first[contract.ID] = offering
			offered = append(offered, contract)
		}
	}
	for _, contract := range offered {
		r.rejections(contract, first[contract.ID])
	}
	if len(offered) != 0 {
		r.framing(offered[0], first[offered[0].ID])
	}
	return r.results
}

func (r *runner) add(status Status, check, detail string) {
	r.results = append(r.results, Result{Status: status, Check: check, Detail: detail})
}

func (r *runner) record(check string, err error) {
	if err != nil {
		r.add(Fail, check, err.Error())
	} else {
		r.add(Pass, check, "")
	}
}

func (r *runner) call() (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.ctx, r.options.Timeout)
}

func label(offering *pb.Offering) string {
	model := offering.GetModel()
	name := offering.GetContract() + " " + model.GetId()
	if model.GetRevision() != "" {
		name += "@" + model.GetRevision()
	}
	return name
}

// describe reads one descriptor without watching and checks it.
func (r *runner) describe() *pb.NodeDescriptor {
	ctx, cancel := r.call()
	defer cancel()
	stream, err := r.api.Describe(ctx, &pb.DescribeRequest{})
	if err != nil {
		r.add(Fail, "describe", err.Error())
		return nil
	}
	descriptor, err := stream.Recv()
	if err != nil {
		r.add(Fail, "describe", err.Error())
		return nil
	}
	var problems []string
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		problems = append(problems, fmt.Sprintf("the stream did not end after one descriptor without watch (%v)", err))
	}
	if descriptor.GetInstanceId() == "" {
		problems = append(problems, "instance_id is empty")
	}
	if !protocolVersion.MatchString(descriptor.GetProtocolVersion()) {
		problems = append(problems, fmt.Sprintf("protocol_version %q is not 2.<minor>", descriptor.GetProtocolVersion()))
	}
	if len(descriptor.GetOfferings()) == 0 {
		problems = append(problems, "no offerings")
	}
	seen := map[string]bool{}
	for _, offering := range descriptor.GetOfferings() {
		if !contractID.MatchString(offering.GetContract()) {
			problems = append(problems, fmt.Sprintf("contract %q is not <namespace>.<name>/<major>", offering.GetContract()))
		}
		if offering.GetModel().GetId() == "" {
			problems = append(problems, offering.GetContract()+" has no model ID")
		}
		if seen[label(offering)] {
			problems = append(problems, label(offering)+" is listed twice")
		}
		seen[label(offering)] = true
	}
	r.record("describe", joined(problems))
	return descriptor
}

func (r *runner) health() {
	ctx, cancel := r.call()
	defer cancel()
	response, err := healthpb.NewHealthClient(r.conn).Check(ctx, &healthpb.HealthCheckRequest{Service: HealthService})
	if err == nil && response.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		err = fmt.Errorf("%s is %s while the node lists offerings", HealthService, response.GetStatus())
	}
	r.record("health", err)
}

// body returns the sample body and its content type for an offering, or an
// empty content type when the offering accepts none of the samples.
func (r *runner) body(contract *contracts.Contract, offering *pb.Offering) ([]byte, string) {
	if contract.Request.Body == contracts.BodyText {
		return []byte(r.options.Samples.Text), contracts.TextContentType
	}
	accepted := false
	for _, accept := range offering.GetAccepts() {
		accepted = accepted || mediaType(accept) == jpeg
	}
	if !accepted {
		return nil, ""
	}
	if contract.ID == homenative.ContractOCR {
		return r.options.Samples.Poster, jpeg
	}
	return r.options.Samples.Portrait, jpeg
}

func (r *runner) offering(contract *contracts.Contract, offering *pb.Offering) {
	name := label(offering)
	var problems []string
	if err := contract.ValidateAttributes(offering.GetAttributes()); err != nil {
		problems = append(problems, err.Error())
	}
	accepts := offering.GetAccepts()
	switch contract.Request.Body {
	case contracts.BodyImage:
		if len(accepts) == 0 {
			problems = append(problems, "accepts is empty, but the offering's accepts fix the image types")
		}
		for _, accept := range accepts {
			if !strings.HasPrefix(mediaType(accept), "image/") {
				problems = append(problems, fmt.Sprintf("accepts %q, which is not an image type", accept))
			}
		}
	case contracts.BodyText:
		for _, accept := range accepts {
			if mediaType(accept) != "text/plain" {
				problems = append(problems, fmt.Sprintf("accepts %q, but the contract fixes %s", accept, contracts.TextContentType))
			}
		}
	}
	r.record("offering "+name, joined(problems))

	body, contentType := r.body(contract, offering)
	if contentType == "" {
		r.add(Skip, "invoke "+name, "the offering does not accept the JPEG samples")
		return
	}
	r.invokeAndCheck("invoke "+name, contract, offering, body, contentType, "")
	if contract.ID == homenative.ContractClassifyImage {
		r.invokeAndCheck("invoke "+name+` with {"top_k": 1}`, contract, offering, body, contentType, `{"top_k": 1}`)
	}
}

func (r *runner) invokeAndCheck(check string, contract *contracts.Contract, offering *pb.Offering, body []byte, contentType, params string) {
	header, items, err := r.invoke(request(&pb.RequestHeader{
		Contract: contract.ID, Model: offering.GetModel(), ContentType: contentType, Params: params,
	}, body))
	if err != nil {
		r.add(Fail, check, err.Error())
		return
	}
	var problems []string
	if got, want := header.GetModel(), offering.GetModel(); got.GetId() != want.GetId() ||
		(want.GetRevision() != "" && got.GetRevision() != want.GetRevision()) {
		problems = append(problems, fmt.Sprintf("the response header names model %s@%s, want %s@%s",
			got.GetId(), got.GetRevision(), want.GetId(), want.GetRevision()))
	}
	if got := mediaType(header.GetContentType()); got != contract.Response.ContentType {
		problems = append(problems, fmt.Sprintf("response content type %q, want %s", header.GetContentType(), contract.Response.ContentType))
	}
	if len(items) != 1 {
		problems = append(problems, fmt.Sprintf("%d response items, want 1", len(items)))
	}
	for _, item := range items {
		if err := r.item(contract, offering, item, params); err != nil {
			problems = append(problems, err.Error())
		}
	}
	r.record(check, joined(problems))
}

// item checks one response item against the contract's schema and against
// the rules of docs/home-native/contracts.md that a schema cannot state.
func (r *runner) item(contract *contracts.Contract, offering *pb.Offering, item []byte, params string) error {
	if err := contract.ValidateItem(item); err != nil {
		return fmt.Errorf("response item: %v", err)
	}
	var value map[string]any
	if err := json.Unmarshal(item, &value); err != nil {
		return err
	}
	attributes := offering.GetAttributes()
	var problems []string
	if space, ok := attributes["embedding.space"]; ok && value["space"] != space {
		problems = append(problems, fmt.Sprintf("space %v differs from the embedding.space attribute %q", value["space"], space))
	}
	if dim, ok := attributes["embedding.dim"]; ok {
		want, _ := strconv.Atoi(dim)
		for _, length := range embeddingLengths(value) {
			if length != want {
				problems = append(problems, fmt.Sprintf("an embedding has %d values, embedding.dim is %d", length, want))
				break
			}
		}
	}
	if _, defined := contract.Attributes["image.scores"]; defined {
		var want []string
		if names := attributes["image.scores"]; names != "" {
			want = strings.Split(names, ",")
		}
		scores, _ := value["scores"].(map[string]any)
		if got := sortedKeys(scores); strings.Join(got, ",") != strings.Join(sorted(want), ",") {
			problems = append(problems, fmt.Sprintf("scores %v differ from the image.scores attribute %v", got, want))
		}
	}
	if labelSet, ok := attributes["classify.label_set"]; ok && value["label_set"] != labelSet {
		problems = append(problems, fmt.Sprintf("label_set %v differs from the classify.label_set attribute %q", value["label_set"], labelSet))
	}
	switch contract.ID {
	case homenative.ContractClassifyImage:
		labels, _ := value["labels"].([]any)
		topK := defaultParam(contract, "top_k")
		if params != "" {
			var values map[string]float64
			_ = json.Unmarshal([]byte(params), &values)
			topK = values["top_k"]
		}
		if len(labels) == 0 || float64(len(labels)) > topK {
			problems = append(problems, fmt.Sprintf("%d labels, want 1 to %v", len(labels), topK))
		}
		for index := 1; index < len(labels); index++ {
			if score(labels[index]) > score(labels[index-1]) {
				problems = append(problems, "labels are not in descending score order")
				break
			}
		}
	case homenative.ContractFaceRecognize:
		faces, _ := value["faces"].([]any)
		if len(faces) == 0 {
			problems = append(problems, "no face in the portrait sample")
		}
		for _, face := range faces {
			points, _ := face.(map[string]any)["landmarks"].([]any)
			if len(points) == 5 && (x(points[0]) > x(points[1]) || x(points[3]) > x(points[4])) {
				problems = append(problems, "landmark pairs are not ordered left to right")
				break
			}
		}
	case homenative.ContractOCR:
		regions, _ := value["regions"].([]any)
		if len(regions) == 0 {
			problems = append(problems, "no text region in the poster sample")
		}
		for _, region := range regions {
			polygon, _ := region.(map[string]any)["polygon"].([]any)
			if signedArea(polygon) <= 0 {
				problems = append(problems, fmt.Sprintf("polygon %v is not clockwise", polygon))
				break
			}
		}
	}
	return joined(problems)
}

// rejections sends the malformed requests that a node rejects for every
// contract.
func (r *runner) rejections(contract *contracts.Contract, offering *pb.Offering) {
	body, contentType := r.body(contract, offering)
	if contentType == "" {
		r.add(Skip, contract.ID+": rejections", "the offering does not accept the JPEG samples")
		return
	}
	header := func(params string) *pb.RequestHeader {
		return &pb.RequestHeader{Contract: contract.ID, Model: offering.GetModel(), ContentType: contentType, Params: params}
	}
	expect := func(check string, code codes.Code, messages []*pb.InvokeRequest) {
		r.expect(contract.ID+": "+check, code, messages)
	}
	expect("rejects an unknown parameter", codes.InvalidArgument, request(header(`{"`+unknownID+`": true}`), body))
	expect("rejects params that are not an object", codes.InvalidArgument, request(header(`[]`), body))
	for _, params := range invalidParams(contract) {
		expect("rejects params "+params, codes.InvalidArgument, request(header(params), body))
	}
	unaccepted := header("")
	unaccepted.ContentType = "application/x-" + unknownID
	expect("rejects an unaccepted content type", codes.InvalidArgument, request(unaccepted, body))
	expect("rejects an empty body", codes.InvalidArgument, request(header(""), nil))
	malformed := []byte("not an image")
	if contract.Request.Body == contracts.BodyText {
		malformed = []byte{0xff, 0xfe, 0xfd}
	}
	expect("rejects a malformed body", codes.InvalidArgument, request(header(""), malformed))
	if limit := offering.GetMaxBodyBytes(); limit > 0 && limit < maxProbe {
		expect("rejects a body over max_body_bytes", codes.InvalidArgument, request(header(""), make([]byte, limit+1)))
	}
	unknownModel := header("")
	unknownModel.Model = &pb.ModelRef{Id: unknownID}
	expect("rejects an unknown model", codes.NotFound, request(unknownModel, body))
}

// framing sends requests whose message framing is wrong.
func (r *runner) framing(contract *contracts.Contract, offering *pb.Offering) {
	body, contentType := r.body(contract, offering)
	if contentType == "" {
		return
	}
	header := &pb.RequestHeader{Contract: contract.ID, Model: offering.GetModel(), ContentType: contentType}
	expect := func(check string, code codes.Code, messages []*pb.InvokeRequest) {
		r.expect("node: "+check, code, messages)
	}
	unknown := &pb.RequestHeader{Contract: "hn." + unknownID + "/1", ContentType: contentType}
	expect("rejects an unknown contract", codes.NotFound, request(unknown, body))
	expect("rejects a call without messages", codes.InvalidArgument, nil)
	expect("rejects a first message without a header", codes.InvalidArgument, []*pb.InvokeRequest{{Body: body}})
	half := len(body) / 2
	expect("rejects a header in a later message", codes.InvalidArgument, []*pb.InvokeRequest{
		{Header: header, Body: body[:half]}, {Header: header, Body: body[half:]},
	})
}

// expect runs one call that the node must end with code.
func (r *runner) expect(check string, code codes.Code, messages []*pb.InvokeRequest) {
	_, _, err := r.invoke(messages)
	if got := status.Code(err); got != code {
		r.add(Fail, check, fmt.Sprintf("got %s (%v), want %s", got, err, code))
	} else {
		r.add(Pass, check, "")
	}
}

// invoke runs one call and returns the response header and items, or the
// call's status error, or an error describing broken response framing.
func (r *runner) invoke(messages []*pb.InvokeRequest) (*pb.ResponseHeader, [][]byte, error) {
	ctx, cancel := r.call()
	defer cancel()
	stream, err := r.api.Invoke(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, message := range messages {
		// io.EOF means the node ended the call; Recv returns its status.
		if err := stream.Send(message); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, nil, err
		}
	}
	if err := stream.CloseSend(); err != nil {
		return nil, nil, err
	}
	var header *pb.ResponseHeader
	var items [][]byte
	for index := 0; ; index++ {
		message, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		switch {
		case index == 0 && message.GetHeader() == nil:
			return nil, nil, errors.New("the first response message has no header")
		case index == 0:
			header = message.GetHeader()
			if len(message.GetBody()) != 0 {
				items = append(items, message.GetBody())
			}
		case message.GetHeader() != nil:
			return nil, nil, errors.New("a later response message carries a header")
		default:
			items = append(items, message.GetBody())
		}
	}
	if header == nil {
		return nil, nil, errors.New("the call ended with OK and no response")
	}
	return header, items, nil
}

// request splits body into messages of at most 1 MiB, as the SDK does.
func request(header *pb.RequestHeader, body []byte) []*pb.InvokeRequest {
	first := min(len(body), partSize)
	messages := []*pb.InvokeRequest{{Header: header, Body: body[:first]}}
	for offset := first; offset < len(body); offset += partSize {
		messages = append(messages, &pb.InvokeRequest{Body: body[offset:min(offset+partSize, len(body))]})
	}
	return messages
}

// invalidParams returns params just outside each integer parameter's range,
// and of the wrong type.
func invalidParams(contract *contracts.Contract) []string {
	var schema struct {
		Properties map[string]struct {
			Type    string   `json:"type"`
			Minimum *float64 `json:"minimum"`
			Maximum *float64 `json:"maximum"`
		} `json:"properties"`
	}
	_ = json.Unmarshal(contract.Request.Params, &schema)
	var params []string
	for _, name := range sortedKeys(schema.Properties) {
		property := schema.Properties[name]
		if property.Type != "integer" {
			continue
		}
		quoted, _ := json.Marshal(name)
		if property.Minimum != nil {
			params = append(params, fmt.Sprintf(`{%s: %v}`, quoted, *property.Minimum-1))
		}
		if property.Maximum != nil {
			params = append(params, fmt.Sprintf(`{%s: %v}`, quoted, *property.Maximum+1))
		}
		params = append(params, fmt.Sprintf(`{%s: "1"}`, quoted))
	}
	return params
}

func defaultParam(contract *contracts.Contract, name string) float64 {
	var schema struct {
		Properties map[string]struct {
			Default *float64 `json:"default"`
		} `json:"properties"`
	}
	_ = json.Unmarshal(contract.Request.Params, &schema)
	if value := schema.Properties[name].Default; value != nil {
		return *value
	}
	return math.Inf(1)
}

// embeddingLengths returns the length of every "embedding" array in value.
func embeddingLengths(value any) []int {
	var lengths []int
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			if array, ok := child.([]any); ok && key == "embedding" {
				lengths = append(lengths, len(array))
			} else {
				lengths = append(lengths, embeddingLengths(child)...)
			}
		}
	case []any:
		for _, child := range value {
			lengths = append(lengths, embeddingLengths(child)...)
		}
	}
	return lengths
}

// signedArea is positive for a polygon that is clockwise in image
// coordinates, whose y axis points down.
func signedArea(polygon []any) float64 {
	var area float64
	for index := range polygon {
		a, _ := polygon[index].([]any)
		b, _ := polygon[(index+1)%len(polygon)].([]any)
		if len(a) != 2 || len(b) != 2 {
			return 0
		}
		area += number(a[0])*number(b[1]) - number(b[0])*number(a[1])
	}
	return area / 2
}

func score(label any) float64 {
	value, _ := label.(map[string]any)
	return number(value["score"])
}

func x(point any) float64 {
	value, _ := point.([]any)
	if len(value) == 0 {
		return 0
	}
	return number(value[0])
}

func number(value any) float64 {
	n, _ := value.(float64)
	return n
}

func mediaType(contentType string) string {
	media, _, _ := strings.Cut(contentType, ";")
	return strings.ToLower(strings.TrimSpace(media))
}

func joined(problems []string) error {
	if len(problems) == 0 {
		return nil
	}
	return errors.New(strings.Join(problems, "; "))
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sorted(values []string) []string {
	values = append([]string(nil), values...)
	sort.Strings(values)
	return values
}
