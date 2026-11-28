package homenative

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edwinzhancn/lumen-sdk/pkg/config"
	pb "github.com/edwinzhancn/lumen-sdk/proto/home_native/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type invocation struct {
	header *pb.RequestHeader
	body   []byte
	parts  int
}

type fakeNode struct {
	pb.UnimplementedHomeNativeServer
	addr string

	mu         sync.Mutex
	descriptor *pb.NodeDescriptor
	changed    chan struct{}
	calls      []invocation
	respond    func(invocation) (string, [][]byte, error)
}

func startNode(t *testing.T, descriptor *pb.NodeDescriptor, respond func(invocation) (string, [][]byte, error)) *fakeNode {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	node := &fakeNode{addr: listener.Addr().String(), descriptor: descriptor, changed: make(chan struct{}), respond: respond}
	server := grpc.NewServer()
	pb.RegisterHomeNativeServer(server, node)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return node
}

func (n *fakeNode) publish(descriptor *pb.NodeDescriptor) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.descriptor = descriptor
	close(n.changed)
	n.changed = make(chan struct{})
}

func (n *fakeNode) invocations() []invocation {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]invocation(nil), n.calls...)
}

func (n *fakeNode) Describe(request *pb.DescribeRequest, stream grpc.ServerStreamingServer[pb.NodeDescriptor]) error {
	for {
		n.mu.Lock()
		descriptor, changed := n.descriptor, n.changed
		n.mu.Unlock()
		if err := stream.Send(descriptor); err != nil || !request.GetWatch() {
			return err
		}
		select {
		case <-changed:
		case <-stream.Context().Done():
			return nil
		}
	}
}

func (n *fakeNode) Invoke(stream grpc.BidiStreamingServer[pb.InvokeRequest, pb.InvokeResponse]) error {
	var call invocation
	for {
		message, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if call.parts == 0 {
			call.header = message.GetHeader()
		}
		call.parts++
		call.body = append(call.body, message.GetBody()...)
	}
	n.mu.Lock()
	n.calls = append(n.calls, call)
	n.mu.Unlock()
	contentType, items, err := n.respond(call)
	if err != nil {
		return err
	}
	header := &pb.ResponseHeader{Model: call.header.GetModel(), ContentType: contentType}
	if len(items) == 0 {
		return stream.Send(&pb.InvokeResponse{Header: header})
	}
	for i, item := range items {
		message := &pb.InvokeResponse{Body: item}
		if i == 0 {
			message.Header = header
		}
		if err := stream.Send(message); err != nil {
			return err
		}
	}
	return nil
}

func descriptor(instance string, generation uint64, offerings ...*pb.Offering) *pb.NodeDescriptor {
	return &pb.NodeDescriptor{
		InstanceId: instance, Generation: generation, ProtocolVersion: "2.0",
		Node: &pb.NodeInfo{Name: instance, Software: "fake/1"}, Offerings: offerings,
	}
}

func embedOffering(model, space string, isDefault bool) *pb.Offering {
	return &pb.Offering{
		Contract: ContractEmbedText, Model: &pb.ModelRef{Id: model, Revision: "v1"}, IsDefault: isDefault,
		Attributes: map[string]string{AttrEmbeddingSpace: space, AttrEmbeddingDim: "2"},
	}
}

// embedder answers with the space of the selected model.
func embedder(spaces map[string]string) func(invocation) (string, [][]byte, error) {
	return func(call invocation) (string, [][]byte, error) {
		body, err := json.Marshal(Embedding{Vector: []float32{1, 0}, Space: spaces[call.header.GetModel().GetId()]})
		return contentTypeJSON, [][]byte{body}, err
	}
}

func startClient(t *testing.T, nodes ...*fakeNode) *Client {
	t.Helper()
	cfg := config.DiscoveryConfig{ConnectTimeout: 2 * time.Second}
	for _, node := range nodes {
		cfg.StaticNodes = append(cfg.StaticNodes, node.addr)
	}
	client, err := NewClient(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return client
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSelectionHonorsModelAndAttributes(t *testing.T) {
	spaces := map[string]string{"base": "base/v1", "large": "large/v1"}
	base := startNode(t, descriptor("a", 1, embedOffering("base", "base/v1", true)), embedder(spaces))
	large := startNode(t, descriptor("b", 1, embedOffering("large", "large/v1", true)), embedder(spaces))
	client := startClient(t, base, large)
	eventually(t, "both nodes", func() bool {
		return len(client.Nodes()) == 2 && client.Available(ContractEmbedText, Selector{Model: &pb.ModelRef{Id: "large"}}) && client.Available(ContractEmbedText, Selector{Model: &pb.ModelRef{Id: "base"}})
	})

	ctx := context.Background()
	for range 4 {
		result, err := client.EmbedText(ctx, "a photo", Selector{Attributes: map[string]string{AttrEmbeddingSpace: "large/v1"}})
		if err != nil {
			t.Fatal(err)
		}
		if result.Space != "large/v1" || result.Model.GetId() != "large" {
			t.Fatalf("space selection reached %+v", result)
		}
	}
	if _, err := client.EmbedText(ctx, "a photo", Selector{Model: &pb.ModelRef{Id: "base", Revision: "v1"}}); err != nil {
		t.Fatal(err)
	}
	if got := len(base.invocations()); got != 1 {
		t.Fatalf("base node received %d calls, want 1", got)
	}
	if _, err := client.EmbedText(ctx, "a photo", Selector{Model: &pb.ModelRef{Id: "base", Revision: "v2"}}); status.Code(err) != codes.Unavailable {
		t.Fatalf("unknown revision error = %v", err)
	}
	if call := base.invocations()[0]; call.header.GetContentType() != contentTypeText || string(call.body) != "a photo" {
		t.Fatalf("unexpected request %+v", call)
	}
}

func TestUnconstrainedSelectionUsesDefaultsAndRotates(t *testing.T) {
	spaces := map[string]string{"base": "base/v1", "other": "other/v1"}
	first := startNode(t, descriptor("a", 1, embedOffering("other", "other/v1", false), embedOffering("base", "base/v1", true)), embedder(spaces))
	second := startNode(t, descriptor("b", 1, embedOffering("base", "base/v1", true)), embedder(spaces))
	client := startClient(t, first, second)
	eventually(t, "both nodes", func() bool {
		targets, err := client.targets(ContractEmbedText, Selector{}, 0)
		return err == nil && len(targets) == 2
	})
	for range 4 {
		result, err := client.EmbedText(context.Background(), "x", Selector{})
		if err != nil {
			t.Fatal(err)
		}
		if result.Model.GetId() != "base" {
			t.Fatalf("unconstrained request used %q, want the default", result.Model.GetId())
		}
	}
	if len(first.invocations()) != 2 || len(second.invocations()) != 2 {
		t.Fatalf("calls were not rotated: %d and %d", len(first.invocations()), len(second.invocations()))
	}
}

func TestInvokeRetriesAnotherNodeWhenQueueIsFull(t *testing.T) {
	spaces := map[string]string{"base": "base/v1"}
	var busyCalls atomic.Int32
	busy := startNode(t, descriptor("a", 1, embedOffering("base", "base/v1", true)), func(invocation) (string, [][]byte, error) {
		busyCalls.Add(1)
		return "", nil, status.Error(codes.ResourceExhausted, "queue is full")
	})
	idle := startNode(t, descriptor("b", 1, embedOffering("base", "base/v1", true)), embedder(spaces))
	client := startClient(t, busy, idle)
	eventually(t, "both nodes", func() bool {
		targets, err := client.targets(ContractEmbedText, Selector{}, 0)
		return err == nil && len(targets) == 2
	})
	for range 3 {
		if _, err := client.EmbedText(context.Background(), "x", Selector{}); err != nil {
			t.Fatal(err)
		}
	}
	if busyCalls.Load() == 0 {
		t.Fatal("the busy node was never tried")
	}
}

func TestInvokeSplitsLargeBodies(t *testing.T) {
	offering := &pb.Offering{Contract: ContractEmbedImage, Model: &pb.ModelRef{Id: "base"}, IsDefault: true, MaxBodyBytes: 4 << 20}
	node := startNode(t, descriptor("a", 1, offering), func(invocation) (string, [][]byte, error) {
		return contentTypeJSON, [][]byte{[]byte(`{"embedding":[1],"space":"s"}`)}, nil
	})
	client := startClient(t, node)
	image := bytes.Repeat([]byte{7}, 2*bodyPartBytes+5)
	if _, err := client.EmbedImage(context.Background(), image, "image/webp", Selector{}); err != nil {
		t.Fatal(err)
	}
	call := node.invocations()[0]
	if call.parts != 3 || !bytes.Equal(call.body, image) || call.header.GetContentType() != "image/webp" {
		t.Fatalf("received %d parts of %d bytes", call.parts, len(call.body))
	}
	tooLarge := make([]byte, 4<<20+1)
	if _, err := client.EmbedImage(context.Background(), tooLarge, "image/webp", Selector{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("oversized body error = %v", err)
	}
}

func TestDescriptorChangesAndProtocolMajor(t *testing.T) {
	node := startNode(t, descriptor("a", 1), embedder(map[string]string{"base": "base/v1"}))
	client := startClient(t, node)
	eventually(t, "the empty descriptor", func() bool {
		nodes := client.Nodes()
		return len(nodes) == 1 && nodes[0].Descriptor != nil
	})
	if client.Available(ContractEmbedText, Selector{}) {
		t.Fatal("a node without offerings was available")
	}

	node.publish(descriptor("a", 2, embedOffering("base", "base/v1", true)))
	eventually(t, "the loaded model", func() bool { return client.Available(ContractEmbedText, Selector{}) })

	// An older generation of the same instance is ignored.
	node.publish(descriptor("a", 1))
	time.Sleep(50 * time.Millisecond)
	if !client.Available(ContractEmbedText, Selector{}) {
		t.Fatal("an older generation replaced the descriptor")
	}

	future := descriptor("b", 1, embedOffering("base", "base/v1", true))
	future.ProtocolVersion = "3.0"
	node.publish(future)
	eventually(t, "the unsupported version", func() bool { return !client.Available(ContractEmbedText, Selector{}) })
	if problem := client.Nodes()[0].Problem; problem == "" {
		t.Fatal("an unsupported node reported no problem")
	}
}

func TestEmbedRejectsAnotherSpace(t *testing.T) {
	node := startNode(t, descriptor("a", 1, embedOffering("base", "base/v1", true)), func(invocation) (string, [][]byte, error) {
		return contentTypeJSON, [][]byte{[]byte(`{"embedding":[1],"space":"other/v1"}`)}, nil
	})
	client := startClient(t, node)
	_, err := client.EmbedText(context.Background(), "x", Selector{Attributes: map[string]string{AttrEmbeddingSpace: "base/v1"}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("mismatched space error = %v", err)
	}
}

func TestEncodeParamsRequiresAnObject(t *testing.T) {
	if params, err := encodeParams(map[string]int{"top_k": 3}); err != nil || params != `{"top_k":3}` {
		t.Fatalf("params = %q, %v", params, err)
	}
	for _, invalid := range []any{json.RawMessage(`[1]`), 3, json.RawMessage(`null`)} {
		if _, err := encodeParams(invalid); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%v was accepted: %v", invalid, err)
		}
	}
}

func TestUnreachableNodeReportsItsError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	client, err := NewClient(config.DiscoveryConfig{StaticNodes: []string{address}, ConnectTimeout: 50 * time.Millisecond}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the connection error", func() bool {
		nodes := client.Nodes()
		return len(nodes) == 1 && nodes[0].Descriptor == nil && nodes[0].LastError != ""
	})
}
