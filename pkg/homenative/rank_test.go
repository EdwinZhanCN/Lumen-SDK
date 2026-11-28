package homenative

import (
	"context"
	"testing"
	"time"

	pb "github.com/edwinzhancn/lumen-sdk/proto/home_native/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func embedOfferingOn(device string) *pb.Offering {
	offering := embedOffering("base", "base/v1", true)
	if device != "" {
		offering.Attributes[AttrExecDevice] = device
	}
	return offering
}

func waitTargets(t *testing.T, client *Client, want int) {
	t.Helper()
	eventually(t, "every node", func() bool {
		targets, err := client.targets(ContractEmbedText, Selector{}, 0)
		return err == nil && len(targets) == want
	})
}

func TestGPUOfferingsServeFirst(t *testing.T) {
	spaces := map[string]string{"base": "base/v1"}
	cpu := startNode(t, descriptor("a", 1, embedOfferingOn(ExecDeviceCPU)), embedder(spaces))
	unmarked := startNode(t, descriptor("b", 1, embedOfferingOn("")), embedder(spaces))
	gpu := startNode(t, descriptor("c", 1, embedOfferingOn(ExecDeviceGPU)), embedder(spaces))
	client := startClient(t, cpu, unmarked, gpu)
	waitTargets(t, client, 3)

	for range 6 {
		if _, err := client.EmbedText(context.Background(), "x", Selector{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(gpu.invocations()) != 6 || len(cpu.invocations()) != 0 || len(unmarked.invocations()) != 0 {
		t.Fatalf("calls: gpu %d, cpu %d, unmarked %d; want all on gpu",
			len(gpu.invocations()), len(cpu.invocations()), len(unmarked.invocations()))
	}
}

func TestANodePrefersItsGPUOffering(t *testing.T) {
	spaces := map[string]string{"base": "base/v1", "base-gpu": "base/v1"}
	cpuOffering := embedOfferingOn(ExecDeviceCPU)
	gpuOffering := embedOfferingOn(ExecDeviceGPU)
	gpuOffering.Model.Id = "base-gpu"
	both := startNode(t, descriptor("a", 1, cpuOffering, gpuOffering), embedder(spaces))
	client := startClient(t, both)
	waitTargets(t, client, 1)

	result, err := client.EmbedText(context.Background(), "x", Selector{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Model.GetId() != "base-gpu" {
		t.Fatalf("served by %q, want the GPU offering", result.Model.GetId())
	}
}

func TestCPUServesWhenTheGPUNodeIsUnavailable(t *testing.T) {
	spaces := map[string]string{"base": "base/v1"}
	gpu := startNode(t, descriptor("a", 1, embedOfferingOn(ExecDeviceGPU)), func(invocation) (string, [][]byte, error) {
		return "", nil, status.Error(codes.Unavailable, "warming up")
	})
	cpu := startNode(t, descriptor("b", 1, embedOfferingOn(ExecDeviceCPU)), embedder(spaces))
	client := startClient(t, gpu, cpu)
	waitTargets(t, client, 2)

	for range 3 {
		if _, err := client.EmbedText(context.Background(), "x", Selector{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(gpu.invocations()) != 3 || len(cpu.invocations()) != 3 {
		t.Fatalf("calls: gpu %d, cpu %d; want each request tried on gpu, then served by cpu",
			len(gpu.invocations()), len(cpu.invocations()))
	}
}

func TestBusyNodesRankBehindIdleOnes(t *testing.T) {
	spaces := map[string]string{"base": "base/v1"}
	release := make(chan struct{})
	slow := startNode(t, descriptor("a", 1, embedOfferingOn(ExecDeviceGPU)), func(call invocation) (string, [][]byte, error) {
		<-release
		return embedder(spaces)(call)
	})
	fast := startNode(t, descriptor("b", 1, embedOfferingOn(ExecDeviceGPU)), embedder(spaces))
	client := startClient(t, slow, fast)
	waitTargets(t, client, 2)
	defer close(release)

	// Send calls until one is held by the slow node.
	held := make(chan error, 8)
	for len(slow.invocations()) == 0 {
		go func() {
			_, err := client.EmbedText(context.Background(), "held", Selector{})
			held <- err
		}()
		time.Sleep(50 * time.Millisecond)
	}
	before := len(fast.invocations())
	// Rotation alone would send half of these to the slow node, and they
	// would block until the deadline.
	for range 4 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := client.EmbedText(ctx, "x", Selector{})
		cancel()
		if err != nil {
			t.Fatalf("a call reached the busy node: %v", err)
		}
	}
	if got := len(fast.invocations()) - before; got != 4 {
		t.Fatalf("idle node served %d of 4 calls", got)
	}
	if got := len(slow.invocations()); got != 1 {
		t.Fatalf("busy node received %d calls, want only the held one", got)
	}
}
