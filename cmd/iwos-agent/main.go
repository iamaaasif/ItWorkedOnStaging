// Command iwos-agent links one server to the ItWorkedOnStaging panel.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/agent"
)

// Both are set when building; see the Makefile.
var version, releaseKey = "dev", ""

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: iwos-agent run | enroll --panel HOST:PORT --pin KEY --token TOKEN | version")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a := agent.New(version)
	a.ReleaseKey = releaseKey
	var err error
	switch os.Args[1] {
	case "version":
		fmt.Println(version)
	case "run":
		err = a.Run(ctx)
	case "enroll":
		fs := flag.NewFlagSet("enroll", flag.ExitOnError)
		panel := fs.String("panel", "", "panel address, host:port")
		pin := fs.String("pin", "", "public key pin of the panel")
		token := fs.String("token", "", "one-time token")
		_ = fs.Parse(os.Args[2:])
		err = a.Enroll(ctx, *panel, *pin, *token)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "iwos-agent:", err)
		os.Exit(1)
	}
}
