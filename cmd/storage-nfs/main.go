// Command storage-nfs manages persistent bounded filesystems for Ganesha.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/miciav/unimib-cloudlab/internal/infra/nfs"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	if err := nfs.Run(ctx, "/export"); err != nil {
		log.Print(err)
		stop()
		os.Exit(1)
	}
}
