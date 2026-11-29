// clientadapter is the shared, digest-pinned Docker adapter for Weaver,
// SABnzbd, NZBGet and nzbfast. The product selection comes solely from
// BENCH_CLIENT.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"github.com/scryer-media/usenet-bench/internal/clientadapter"
)

func main() {
	cfg, err := clientadapter.LoadConfigFromEnvironment()
	if err == nil {
		if cfg.HoldPath != "" {
			// A held client is stopped by its caller closing standard input;
			// an interrupt meant for the caller must not kill the adapter
			// and leave the client running.
			signal.Ignore(os.Interrupt)
		}
		err = clientadapter.Run(context.Background(), cfg)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "clientadapter:", err)
		os.Exit(1)
	}
}
