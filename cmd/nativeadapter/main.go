// nativeadapter launches one native macOS or Windows client process for a
// single benchmark run. It deliberately shares the runner's BENCH_* contract
// with the Docker adapter so results differ only by persisted execution target.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"github.com/scryer-media/usenet-bench/internal/nativeadapter"
)

func main() {
	cfg, err := nativeadapter.LoadConfigFromEnvironment()
	if err == nil {
		if cfg.HoldPath != "" {
			// A held client is stopped by its caller closing standard input;
			// an interrupt meant for the caller must not kill the adapter
			// and leave the client running.
			signal.Ignore(os.Interrupt)
		}
		err = nativeadapter.Run(context.Background(), cfg)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "nativeadapter:", err)
		os.Exit(1)
	}
}
