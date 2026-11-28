// Command hn-conformance checks a running Home Native node against the
// protocol and the contract registry.
//
//	hn-conformance -addr 127.0.0.1:50051
//
// It prints one line per check and exits with status 1 when a check fails.
// The node must list its offerings, so start it with its models loaded.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/edwinzhancn/lumen-sdk/pkg/homenative/conformance"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func main() {
	addr := flag.String("addr", "", "node endpoint, host:port (required)")
	timeout := flag.Duration("timeout", time.Minute, "limit for each call")
	text := flag.String("text", "", "text sample instead of the built-in one")
	portrait := flag.String("portrait", "", "JPEG of one upright face instead of the built-in one")
	poster := flag.String("poster", "", "JPEG with printed text instead of the built-in one")
	verbose := flag.Bool("v", false, "print passing checks too")
	flag.Parse()
	if *addr == "" {
		flag.Usage()
		os.Exit(2)
	}
	samples := conformance.DefaultSamples()
	if *text != "" {
		samples.Text = *text
	}
	for path, sample := range map[string]*[]byte{*portrait: &samples.Portrait, *poster: &samples.Poster} {
		if path == "" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		*sample = data
	}
	conn, err := grpc.NewClient(*addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<20)))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	defer conn.Close()

	results := conformance.Run(context.Background(), conn, conformance.Options{Samples: samples, Timeout: *timeout})
	counts := map[conformance.Status]int{}
	for _, result := range results {
		counts[result.Status]++
		if result.Status == conformance.Pass && !*verbose {
			continue
		}
		line := fmt.Sprintf("%s %s", result.Status, result.Check)
		if result.Detail != "" {
			line += ": " + result.Detail
		}
		fmt.Println(line)
	}
	fmt.Printf("%d passed, %d failed, %d skipped\n",
		counts[conformance.Pass], counts[conformance.Fail], counts[conformance.Skip])
	if conformance.Failed(results) {
		os.Exit(1)
	}
}
