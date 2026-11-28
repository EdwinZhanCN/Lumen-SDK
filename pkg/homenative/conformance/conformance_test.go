package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/edwinzhancn/lumen-sdk/contracts"
	pb "github.com/edwinzhancn/lumen-sdk/proto/home_native/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// fake is a node that follows the contracts unless a test changes it.
type fake struct {
	pb.UnimplementedHomeNativeServer
	descriptor *pb.NodeDescriptor
	// items returns the response item of a contract for top_k labels.
	items           map[string]func(topK int) string
	lenientParams   bool
	unknownContract codes.Code
	servedModel     *pb.ModelRef
}

const fakeLimit = 2 << 20

func newFake() *fake {
	image := []string{"image/jpeg", "image/png"}
	return &fake{
		descriptor: &pb.NodeDescriptor{
			InstanceId: "fake-1", Generation: 1, ProtocolVersion: "2.0",
			Node: &pb.NodeInfo{Name: "fake", Software: "conformance-test"},
			Offerings: []*pb.Offering{
				{Contract: "hn.embed.text/1", Model: &pb.ModelRef{Id: "embedder", Revision: "v1"}, IsDefault: true,
					MaxBodyBytes: fakeLimit, Attributes: map[string]string{"embedding.space": "embedder/v1", "embedding.dim": "3"}},
				{Contract: "hn.classify.image/1", Model: &pb.ModelRef{Id: "classifier", Revision: "v1"}, IsDefault: true,
					Accepts: image, MaxBodyBytes: fakeLimit,
					Attributes: map[string]string{"classify.domain": "species", "classify.label_set": "birds"}},
				{Contract: "hn.ocr/1", Model: &pb.ModelRef{Id: "reader", Revision: "v1"}, IsDefault: true,
					Accepts: image, MaxBodyBytes: fakeLimit, Attributes: map[string]string{"ocr.languages": "en"}},
				{Contract: "lumen.private/1", Model: &pb.ModelRef{Id: "private"}},
			},
		},
		items: map[string]func(int) string{
			"hn.embed.text/1": func(int) string { return `{"embedding": [0.1, 0.2, 0.3], "space": "embedder/v1"}` },
			"hn.classify.image/1": func(topK int) string {
				labels := []string{`{"label": "a", "score": 0.5}`, `{"label": "b", "score": 0.3}`, `{"label": "c", "score": 0.1}`}
				return `{"labels": [` + strings.Join(labels[:min(topK, len(labels))], ", ") + `], "label_set": "birds"}`
			},
			"hn.ocr/1": func(int) string {
				return `{"regions": [{"text": "EXIT", "confidence": 0.9, "polygon": [[10, 10], [90, 10], [90, 30], [10, 30]]}]}`
			},
		},
		unknownContract: codes.NotFound,
	}
}

func (f *fake) Describe(_ *pb.DescribeRequest, stream grpc.ServerStreamingServer[pb.NodeDescriptor]) error {
	return stream.Send(f.descriptor)
}

func (f *fake) Invoke(stream grpc.BidiStreamingServer[pb.InvokeRequest, pb.InvokeResponse]) error {
	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "no messages")
	} else if err != nil {
		return err
	}
	header := first.GetHeader()
	if header == nil {
		return status.Error(codes.InvalidArgument, "no header")
	}
	body := first.GetBody()
	for {
		message, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		if message.GetHeader() != nil {
			return status.Error(codes.InvalidArgument, "a second header")
		}
		if body = append(body, message.GetBody()...); len(body) > fakeLimit {
			return status.Error(codes.InvalidArgument, "body too large")
		}
	}
	var offering *pb.Offering
	for _, candidate := range f.descriptor.GetOfferings() {
		if candidate.GetContract() == header.GetContract() &&
			(header.GetModel() == nil && candidate.GetIsDefault() || candidate.GetModel().GetId() == header.GetModel().GetId()) {
			offering = candidate
		}
	}
	contract, err := contracts.Lookup(header.GetContract())
	if offering == nil || err != nil {
		code := codes.NotFound
		if err != nil {
			code = f.unknownContract
		}
		return status.Error(code, "not offered")
	}
	if err := contract.ValidateParams(header.GetParams()); err != nil && !f.lenientParams {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	accepted := contract.Request.Body == contracts.BodyText && mediaType(header.GetContentType()) == "text/plain" ||
		slices.Contains(offering.GetAccepts(), mediaType(header.GetContentType()))
	switch {
	case !accepted:
		return status.Error(codes.InvalidArgument, "content type")
	case len(body) == 0:
		return status.Error(codes.InvalidArgument, "empty body")
	case contract.Request.Body == contracts.BodyText && !utf8.Valid(body),
		contract.Request.Body == contracts.BodyImage && !bytes.HasPrefix(body, []byte{0xff, 0xd8}):
		return status.Error(codes.InvalidArgument, "malformed body")
	}
	var params struct {
		TopK *int `json:"top_k"`
	}
	_ = json.Unmarshal([]byte(header.GetParams()), &params)
	topK := 5
	if params.TopK != nil {
		topK = *params.TopK
	}
	model := offering.GetModel()
	if f.servedModel != nil {
		model = f.servedModel
	}
	return stream.Send(&pb.InvokeResponse{
		Header: &pb.ResponseHeader{Model: model, ContentType: "application/json"},
		Body:   []byte(f.items[contract.ID](topK)),
	})
}

func run(t *testing.T, node *fake) []Result {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	pb.RegisterHomeNativeServer(server, node)
	checker := health.NewServer()
	checker.SetServingStatus(HealthService, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(server, checker)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return Run(ctx, conn, Options{Samples: DefaultSamples(), Timeout: 10 * time.Second})
}

func TestConformingNodePasses(t *testing.T) {
	results := run(t, newFake())
	passed := 0
	for _, result := range results {
		switch result.Status {
		case Pass:
			passed++
		case Fail:
			t.Errorf("%s: %s", result.Check, result.Detail)
		case Skip:
			if result.Check != "offering lumen.private/1 private" {
				t.Errorf("skipped %s: %s", result.Check, result.Detail)
			}
		}
	}
	if passed < 30 {
		t.Errorf("only %d checks passed", passed)
	}
}

func TestDriftFails(t *testing.T) {
	for _, drift := range []struct {
		name   string
		change func(*fake)
		check  string
	}{
		{"renamed field", func(f *fake) {
			f.items["hn.ocr/1"] = func(int) string {
				return `{"regions": [{"text": "EXIT", "confidence": 0.9, "points": [[10, 10], [90, 10], [90, 30], [10, 30]]}]}`
			}
		}, "invoke hn.ocr/1 reader@v1"},
		{"counterclockwise polygon", func(f *fake) {
			f.items["hn.ocr/1"] = func(int) string {
				return `{"regions": [{"text": "EXIT", "confidence": 0.9, "polygon": [[10, 10], [10, 30], [90, 30], [90, 10]]}]}`
			}
		}, "invoke hn.ocr/1 reader@v1"},
		{"ascending labels", func(f *fake) {
			f.items["hn.classify.image/1"] = func(int) string {
				return `{"labels": [{"label": "a", "score": 0.1}, {"label": "b", "score": 0.3}], "label_set": "birds"}`
			}
		}, "invoke hn.classify.image/1 classifier@v1"},
		{"top_k ignored", func(f *fake) {
			items := f.items["hn.classify.image/1"]
			f.items["hn.classify.image/1"] = func(int) string { return items(3) }
		}, `invoke hn.classify.image/1 classifier@v1 with {"top_k": 1}`},
		{"unknown parameter ignored", func(f *fake) { f.lenientParams = true },
			"hn.classify.image/1: rejects an unknown parameter"},
		{"embedding length", func(f *fake) { f.descriptor.Offerings[0].Attributes["embedding.dim"] = "4" },
			"invoke hn.embed.text/1 embedder@v1"},
		{"undefined attribute", func(f *fake) { f.descriptor.Offerings[2].Attributes["ocr.script"] = "Latn" },
			"offering hn.ocr/1 reader@v1"},
		{"missing attribute", func(f *fake) { delete(f.descriptor.Offerings[1].Attributes, "classify.label_set") },
			"offering hn.classify.image/1 classifier@v1"},
		{"unknown contract status", func(f *fake) { f.unknownContract = codes.Unimplemented },
			"node: rejects an unknown contract"},
		{"served model", func(f *fake) { f.servedModel = &pb.ModelRef{Id: "other", Revision: "v1"} },
			"invoke hn.ocr/1 reader@v1"},
		{"protocol version", func(f *fake) { f.descriptor.ProtocolVersion = "3.0" }, "describe"},
	} {
		t.Run(drift.name, func(t *testing.T) {
			node := newFake()
			drift.change(node)
			var failed []string
			for _, result := range run(t, node) {
				if result.Status == Fail {
					failed = append(failed, result.Check)
				}
			}
			if !slices.Contains(failed, drift.check) {
				t.Errorf("%q did not fail; failed: %s", drift.check, fmt.Sprint(failed))
			}
		})
	}
}
