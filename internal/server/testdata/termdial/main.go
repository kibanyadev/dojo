// Command termdial opens the runner's terminal of one machine over mutual TLS and holds it for a while. The
// activity integration test builds it and runs it in a container on the runner network, so a real connection
// reaches the real runner. Usage: termdial <machine id> <seconds>.
package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/kibanyadev/dojo/internal/runnerapi"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: termdial <machine id> <seconds>")
		os.Exit(2)
	}
	secs, err := strconv.Atoi(os.Args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	cfg, _, err := runnerapi.ClientConfig("/tls/ca.pem", "/tls/api.pem", "/tls/api-key.pem")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	c, err := runnerapi.NewClient("https://runner:8443", cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(secs)*time.Second)
	defer cancel()
	ws, err := c.Terminal(ctx, os.Args[1], 80, 24)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer func() { _ = ws.CloseNow() }()
	fmt.Println("OPEN")
	<-ctx.Done()
}
