// Package homenative is the Home Native v2 client. It discovers nodes, keeps
// each node's descriptor current, and sends every invocation to a node whose
// offering matches the request. The protocol is specified in
// docs/home-native/protocol.md and the contracts in docs/home-native/contracts.md.
package homenative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edwinzhancn/lumen-sdk/pkg/config"
	"github.com/edwinzhancn/lumen-sdk/pkg/discovery"
	pb "github.com/edwinzhancn/lumen-sdk/proto/home_native/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	// ServiceType is the DNS-SD service type that nodes advertise.
	ServiceType = "_homenative._tcp"
	// ProtocolMajor is the protocol major version that this client uses.
	ProtocolMajor = 2
	// HealthService is the gRPC health service name of a node.
	HealthService = "home_native.v2.HomeNative"

	bodyPartBytes  = 1 << 20
	defaultTimeout = 30 * time.Second
	maxAttempts    = 3
	minBackoff     = 250 * time.Millisecond
	maxBackoff     = 5 * time.Second
)

// Selector narrows the offerings that may serve a request. The zero value
// selects each node's default offering for the contract.
type Selector struct {
	// Model selects by ID and, when Revision is set, by revision.
	Model *pb.ModelRef
	// Attributes must all be present with equal values on the offering.
	Attributes map[string]string
}

func (s Selector) constrained() bool { return s.Model != nil || len(s.Attributes) != 0 }

func (s Selector) matches(contract string, offering *pb.Offering) bool {
	if offering.GetContract() != contract || offering.GetModel().GetId() == "" {
		return false
	}
	if s.Model != nil {
		if offering.GetModel().GetId() != s.Model.GetId() {
			return false
		}
		if revision := s.Model.GetRevision(); revision != "" && offering.GetModel().GetRevision() != revision {
			return false
		}
	}
	for key, value := range s.Attributes {
		if actual, ok := offering.GetAttributes()[key]; !ok || actual != value {
			return false
		}
	}
	return true
}

// Request is one operation.
type Request struct {
	Contract    string
	Select      Selector
	ContentType string
	// Params is encoded as the contract's JSON parameter object. Nil sends
	// no parameters; a json.RawMessage is sent as is.
	Params any
	Body   []byte
}

// Response is the result of one operation.
type Response struct {
	// Model is the model that served the request.
	Model       *pb.ModelRef
	ContentType string
	// Items holds one entry per response item, as the contract defines them.
	Items [][]byte
}

// Node is a snapshot of one discovered node.
type Node struct {
	ID      string
	Address string
	Sources []string
	// Descriptor is nil until the node describes itself and while the client
	// reconnects to it.
	Descriptor *pb.NodeDescriptor
	// Problem explains why a described node is not used, for example an
	// unsupported protocol version. It is empty for a usable node.
	Problem string
	// LastError is why the latest attempt to follow the node's descriptor
	// failed. It is cleared when a descriptor arrives.
	LastError string
	// LastObserved is when discovery last saw the node, if it reports that.
	LastObserved time.Time
}

// Client routes Home Native invocations across discovered nodes.
type Client struct {
	resolver       discovery.NodeResolver
	connectTimeout time.Duration
	logger         *zap.Logger

	mu     sync.RWMutex
	nodes  map[string]*node
	cancel context.CancelFunc
	closed bool

	ready     chan struct{}
	readyOnce sync.Once
	next      atomic.Uint64
}

type node struct {
	resolved   discovery.ResolvedNode
	cancel     context.CancelFunc
	api        pb.HomeNativeClient // nil while the node is unusable
	descriptor *pb.NodeDescriptor
	problem    string
	lastError  string
	// inFlight counts this client's calls that the node has not finished.
	inFlight atomic.Int64
}

// NewClient builds a client over every discovery source that cfg enables. An
// empty ServiceType means ServiceType.
func NewClient(cfg config.DiscoveryConfig, logger *zap.Logger) (*Client, error) {
	if logger == nil {
		logger = zap.NewNop()
	}
	if cfg.ServiceType == "" {
		cfg.ServiceType = ServiceType
	}
	var resolvers []discovery.NodeResolver
	if cfg.MDNSEnabled {
		resolvers = append(resolvers, discovery.NewMDNSResolver(&cfg, logger))
	}
	if brokerURL := cfg.EffectiveBrokerURL(); brokerURL != "" {
		resolvers = append(resolvers, discovery.NewBrokerResolverWithDeployment(brokerURL, cfg.DeploymentID, logger))
	}
	if len(cfg.StaticNodes) != 0 {
		resolvers = append(resolvers, discovery.NewStaticResolver(cfg.StaticNodes, cfg.DeploymentID, logger))
	}
	if len(resolvers) == 0 {
		return nil, errors.New("homenative: no discovery source is configured")
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 10 * time.Second
	}
	return &Client{
		resolver:       discovery.NewCompositeResolverWithLogger(logger, resolvers...),
		connectTimeout: cfg.ConnectTimeout,
		logger:         logger,
		nodes:          make(map[string]*node),
		ready:          make(chan struct{}),
	}, nil
}

// Start begins discovery. It returns when the first node lists an offering
// or the connect timeout passes, whichever is first; nodes found later are
// used as they appear.
func (c *Client) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.closed || c.cancel != nil {
		c.mu.Unlock()
		return errors.New("homenative: client has already started or closed")
	}
	ctx, cancel := context.WithCancel(ctx)
	events, err := c.resolver.Watch(ctx)
	if err != nil {
		cancel()
		c.mu.Unlock()
		return err
	}
	c.cancel = cancel
	c.mu.Unlock()
	go c.track(ctx, events)

	timer := time.NewTimer(c.connectTimeout)
	defer timer.Stop()
	select {
	case <-c.ready:
	case <-timer.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// Close stops discovery and releases every node connection.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		c.cancel()
	}
	c.closed = true
	for _, n := range c.nodes {
		n.cancel()
	}
	clear(c.nodes)
	return nil
}

// Nodes returns a snapshot of every discovered node, ordered by ID.
func (c *Client) Nodes() []Node {
	c.mu.RLock()
	defer c.mu.RUnlock()
	result := make([]Node, 0, len(c.nodes))
	for key, n := range c.nodes {
		var descriptor *pb.NodeDescriptor
		if n.descriptor != nil {
			descriptor = proto.CloneOf(n.descriptor)
		}
		result = append(result, Node{
			ID: key, Address: n.resolved.Endpoint(),
			Sources:    append([]string(nil), n.resolved.Sources...),
			Descriptor: descriptor, Problem: n.problem, LastError: n.lastError,
			LastObserved: n.resolved.LastObserved,
		})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}

// DiscoveryStatuses reports the state of each discovery source.
func (c *Client) DiscoveryStatuses() []discovery.ResolverStatus {
	return discovery.Statuses(c.resolver)
}

// Available reports whether some usable node offers the contract for sel.
func (c *Client) Available(contract string, sel Selector) bool {
	targets, err := c.targets(contract, sel, 0)
	return err == nil && len(targets) != 0
}

// Invoke runs one operation on a node chosen by contract and selector. When
// a node is unavailable or its queue is full before it answers, the request
// moves to another matching node.
func (c *Client) Invoke(ctx context.Context, request Request) (*Response, error) {
	params, err := encodeParams(request.Params)
	if err != nil {
		return nil, err
	}
	targets, err := c.targets(request.Contract, request.Select, len(request.Body))
	if err != nil {
		return nil, err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
	}
	targets = rank(targets, int(c.next.Add(1)-1))
	var lastErr error
	for attempt := 0; attempt < len(targets) && attempt < maxAttempts; attempt++ {
		target := targets[attempt]
		target.inFlight.Add(1)
		response, retry, err := invokeOnce(ctx, target, request, params)
		target.inFlight.Add(-1)
		if err == nil {
			return response, nil
		}
		lastErr = err
		if !retry || ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

type target struct {
	key      string
	api      pb.HomeNativeClient
	model    *pb.ModelRef
	gpu      bool
	inFlight *atomic.Int64
}

// rank orders the targets of one request. GPU offerings come first, and an
// offering without AttrExecDevice counts as CPU. Within each device class, a
// node with fewer of this client's calls in flight comes first, and start
// rotates nodes that are equally loaded. Later targets are fallbacks.
func rank(targets []target, start int) []target {
	ranked := make([]target, 0, len(targets))
	for _, gpu := range []bool{true, false} {
		var class []target
		for _, target := range targets {
			if target.gpu == gpu {
				class = append(class, target)
			}
		}
		if len(class) == 0 {
			continue
		}
		rotated := make([]target, 0, len(class))
		offset := start % len(class)
		rotated = append(append(rotated, class[offset:]...), class[:offset]...)
		load := make(map[string]int64, len(rotated))
		for _, target := range rotated {
			load[target.key] = target.inFlight.Load()
		}
		sort.SliceStable(rotated, func(i, j int) bool { return load[rotated[i].key] < load[rotated[j].key] })
		ranked = append(ranked, rotated...)
	}
	return ranked
}

// targets lists one matching offering per usable node, in a stable order.
func (c *Client) targets(contract string, sel Selector, size int) ([]target, error) {
	if contract == "" {
		return nil, status.Error(codes.InvalidArgument, "homenative: contract is required")
	}
	if sel.Model != nil && sel.Model.GetId() == "" {
		return nil, status.Error(codes.InvalidArgument, "homenative: a model selector needs an ID")
	}
	type candidate struct {
		target
		isDefault bool
	}
	var candidates []candidate
	matched := false
	c.mu.RLock()
	for key, n := range c.nodes {
		if n.api == nil {
			continue
		}
		for _, offering := range n.descriptor.GetOfferings() {
			if !sel.matches(contract, offering) {
				continue
			}
			matched = true
			if limit := offering.GetMaxBodyBytes(); limit > 0 && uint64(size) > limit {
				continue
			}
			candidates = append(candidates, candidate{target{
				key: key, api: n.api, model: proto.CloneOf(offering.GetModel()),
				gpu:      offering.GetAttributes()[AttrExecDevice] == ExecDeviceGPU,
				inFlight: &n.inFlight,
			}, offering.GetIsDefault()})
		}
	}
	c.mu.RUnlock()

	if !sel.constrained() {
		defaults := candidates[:0:0]
		for _, candidate := range candidates {
			if candidate.isDefault {
				defaults = append(defaults, candidate)
			}
		}
		if len(defaults) != 0 {
			candidates = defaults
		}
	}
	// One offering per node: its GPU offering when it has one.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].key != candidates[j].key {
			return candidates[i].key < candidates[j].key
		}
		if candidates[i].gpu != candidates[j].gpu {
			return candidates[i].gpu
		}
		return candidates[i].model.GetId() < candidates[j].model.GetId()
	})
	var targets []target
	for _, candidate := range candidates {
		if len(targets) == 0 || targets[len(targets)-1].key != candidate.key {
			targets = append(targets, candidate.target)
		}
	}
	if len(targets) == 0 {
		if matched {
			return nil, status.Errorf(codes.InvalidArgument, "homenative: the request body exceeds every node's limit for %s", contract)
		}
		return nil, status.Errorf(codes.Unavailable, "homenative: no usable node offers %s for the selection", contract)
	}
	return targets, nil
}

// invokeOnce runs the request on one node. It reports whether another node
// may retry the request, which is only before the node has answered.
func invokeOnce(ctx context.Context, target target, request Request, params string) (*Response, bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := target.api.Invoke(ctx)
	if err != nil {
		return nil, retryable(err), err
	}
	body := request.Body
	first := body[:min(len(body), bodyPartBytes)]
	err = stream.Send(&pb.InvokeRequest{
		Header: &pb.RequestHeader{
			Contract: request.Contract, Model: target.model,
			ContentType: request.ContentType, Params: params,
		},
		Body: first,
	})
	for offset := len(first); err == nil && offset < len(body); offset += bodyPartBytes {
		err = stream.Send(&pb.InvokeRequest{Body: body[offset:min(len(body), offset+bodyPartBytes)]})
	}
	if err == nil {
		err = stream.CloseSend()
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, retryable(err), err
	}
	// io.EOF from Send means the node ended the call; Recv reports why.

	var response *Response
	for {
		message, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			if response == nil {
				return nil, false, status.Error(codes.Internal, "homenative: the node ended the call without a response header")
			}
			return response, false, nil
		}
		if err != nil {
			return nil, response == nil && retryable(err), err
		}
		if response == nil {
			header := message.GetHeader()
			if header == nil {
				return nil, false, status.Error(codes.Internal, "homenative: the node's first message has no header")
			}
			response = &Response{Model: header.GetModel(), ContentType: header.GetContentType()}
			if len(message.GetBody()) != 0 {
				response.Items = append(response.Items, message.GetBody())
			}
			continue
		}
		response.Items = append(response.Items, message.GetBody())
	}
}

func retryable(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.ResourceExhausted:
		return true
	default:
		return false
	}
}

func encodeParams(params any) (string, error) {
	if params == nil {
		return "", nil
	}
	data, ok := params.(json.RawMessage)
	if !ok {
		var err error
		if data, err = json.Marshal(params); err != nil {
			return "", status.Errorf(codes.InvalidArgument, "homenative: encode parameters: %v", err)
		}
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		return "", status.Error(codes.InvalidArgument, "homenative: parameters must be a JSON object")
	}
	return string(data), nil
}

func (c *Client) track(ctx context.Context, events <-chan discovery.NodeEvent) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			if event.Type == discovery.NodeResolveFailed {
				continue
			}
			c.apply(ctx, event)
		}
	}
}

func (c *Client) apply(ctx context.Context, event discovery.NodeEvent) {
	resolved := event.Resolved
	key := resolved.Key()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if old := c.nodes[key]; old != nil {
		if event.Type == discovery.NodeDiscovered && old.resolved.Endpoint() == resolved.Endpoint() {
			old.resolved = resolved
			return
		}
		old.cancel()
		delete(c.nodes, key)
	}
	if event.Type != discovery.NodeDiscovered || resolved.Endpoint() == "" {
		return
	}
	nodeCtx, cancel := context.WithCancel(ctx)
	n := &node{resolved: resolved, cancel: cancel}
	c.nodes[key] = n
	go c.watch(nodeCtx, key, n, resolved.Endpoint())
}

// watch follows one node's descriptor stream and reconnects when it ends.
func (c *Client) watch(ctx context.Context, key string, n *node, endpoint string) {
	connection, err := grpc.NewClient("passthrough:///"+endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		c.update(key, n, func(n *node) { n.problem = err.Error() })
		return
	}
	defer connection.Close()
	api := pb.NewHomeNativeClient(connection)
	backoff := minBackoff
	for ctx.Err() == nil {
		stream, err := api.Describe(ctx, &pb.DescribeRequest{Watch: true})
		for err == nil {
			var descriptor *pb.NodeDescriptor
			if descriptor, err = stream.Recv(); err == nil {
				c.update(key, n, func(n *node) { c.accept(n, api, descriptor) })
				backoff = minBackoff
			}
		}
		if ctx.Err() != nil {
			return
		}
		c.update(key, n, func(n *node) {
			n.api, n.descriptor, n.lastError = nil, nil, status.Convert(err).Message()
		})
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
		backoff = min(2*backoff, maxBackoff)
	}
}

// update applies change while n is still the node registered under key.
func (c *Client) update(key string, n *node, change func(*node)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed && c.nodes[key] == n {
		change(n)
	}
}

// accept installs a descriptor unless it is older than the one held. It runs
// with c.mu held.
func (c *Client) accept(n *node, api pb.HomeNativeClient, descriptor *pb.NodeDescriptor) {
	previous := n.descriptor
	if previous != nil && previous.GetInstanceId() == descriptor.GetInstanceId() &&
		descriptor.GetGeneration() <= previous.GetGeneration() {
		return
	}
	n.descriptor, n.lastError = descriptor, ""
	if major, ok := protocolMajor(descriptor.GetProtocolVersion()); !ok || major != ProtocolMajor {
		n.api = nil
		n.problem = fmt.Sprintf("unsupported protocol version %q", descriptor.GetProtocolVersion())
		return
	}
	n.api, n.problem = api, ""
	if len(descriptor.GetOfferings()) != 0 {
		c.readyOnce.Do(func() { close(c.ready) })
	}
}

func protocolMajor(version string) (int, bool) {
	major, _, _ := strings.Cut(strings.TrimSpace(version), ".")
	value, err := strconv.Atoi(major)
	return value, err == nil
}
